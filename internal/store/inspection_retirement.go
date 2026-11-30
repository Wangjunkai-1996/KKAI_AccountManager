package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const inspectionRetirementSchema = `CREATE TABLE IF NOT EXISTS sub2_inspection_retirements (
	event_id INTEGER PRIMARY KEY REFERENCES account_lifecycle_events(id),
	finding_id INTEGER NOT NULL UNIQUE REFERENCES sub2_inspection_findings(id),
	phase TEXT NOT NULL DEFAULT 'pending', dispatch_count INTEGER NOT NULL DEFAULT 0,
	next_at INTEGER NOT NULL DEFAULT 0, reason TEXT NOT NULL DEFAULT ''
);`

type InspectionRetirement struct {
	EventID, FindingID                        int64
	Phase, Reason, Workspace, RemoteOperation string
	DispatchCount                             int
	NextAt                                    int64
}

var ErrInspectionRetirementDeferred = errors.New("awaiting retirement recheck")

const retirementBindingMatch = `e.source='inspection_retirement' AND e.destination_key=i.destination_key
 AND e.remote_id=i.sub2_account_id AND e.binding_id=i.id AND e.account_id=i.account_id AND e.operation_id=i.operation_id
 AND e.binding_version=i.credential_version`
const retirementHasIntent = `EXISTS(SELECT 1 FROM account_lifecycle_events e JOIN sub2_inspection_retirements r ON r.event_id=e.id
 WHERE ` + retirementBindingMatch + ` AND r.phase NOT IN ('completed','canceled'))`

func retirementReason(a Account) string {
	switch {
	case a.IsOfficialUnavailable():
		return "official_unavailable"
	case a.IsTerminalUnavailable():
		return "local_discarded"
	case a.IsFreeLocal() && IsFreePlan(a.PlanType):
		return "personal_free"
	}
	return ""
}

func (s *Store) CreateInspectionRetirement(ctx context.Context, f InspectionFinding, workspace, operation string) error {
	if f.Binding == nil || f.ID <= 0 {
		return ErrInspectionStale
	}
	b := *f.Binding
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var a Account
	var allowed bool
	err = tx.QueryRowContext(ctx, `SELECT a.status,a.sub2_policy,COALESCE(a.plan_type,''),a.email,
		(`+inspectionScopeAllows+` AND NOT EXISTS (SELECT 1 FROM recovery_settings WHERE id=1 AND enabled=0))
		FROM sub2_inspection_findings f JOIN sub2_imports i ON i.id=f.binding_id AND i.account_id=f.account_id
		AND i.destination_key=f.destination AND i.sub2_account_id=f.remote_id AND i.operation_id=f.operation
		JOIN accounts a ON a.id=i.account_id WHERE f.id=? AND f.generation=? AND f.current=1 AND f.claim_version=?
		AND f.task_state='running' AND f.category=? AND f.destination=? AND f.remote_id=? AND f.account_id=? AND i.id=?
		AND i.operation_id=? AND i.credential_version=? AND i.linked_remote_operation IS ? AND i.create_acknowledged=1
		AND i.state IN ('imported','cleanup_pending') AND
		(SELECT count(*) FROM sub2_imports WHERE destination_key=i.destination_key AND sub2_account_id=i.sub2_account_id)=1`,
		f.ID, f.Generation, f.ClaimVersion, f.Category, b.DestinationKey, b.Sub2AccountID, b.AccountID, b.ID, b.OperationID, b.CredentialVersion, b.LinkedRemoteOperation).Scan(&a.Status, &a.Sub2Policy, &a.PlanType, &a.Email, &allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInspectionStale
	}
	if err != nil {
		return err
	}
	reason := retirementReason(a)
	if !allowed || reason == "" || (reason == "personal_free") != (f.Category == "free") || (f.Category != "free" && f.Category != "retire") {
		return ErrInspectionStale
	}
	// A replacement has been observed and validated under its own account lease.
	// Retire only the superseded local decision. Its old remote outcome remains
	// unknown; this cancellation is not a deletion receipt.
	if _, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_retirements SET phase='canceled',reason='binding_replaced',next_at=0
		WHERE phase NOT IN ('canceled','completed') AND event_id IN (SELECT e.id FROM account_lifecycle_events e
		WHERE e.source='inspection_retirement' AND e.destination_key=? AND e.remote_id=?
		AND NOT EXISTS(SELECT 1 FROM sub2_imports i WHERE `+retirementBindingMatch+`))`, b.DestinationKey, b.Sub2AccountID); err != nil {
		return err
	}
	var active int64
	err = tx.QueryRowContext(ctx, `SELECT e.id FROM account_lifecycle_events e JOIN sub2_inspection_retirements r ON r.event_id=e.id
	 WHERE e.destination_key=? AND e.remote_id=? AND r.phase NOT IN ('completed','canceled') LIMIT 1`, b.DestinationKey, b.Sub2AccountID).Scan(&active)
	if err == nil {
		var exact bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_lifecycle_events e JOIN sub2_imports i ON `+retirementBindingMatch+`
		  WHERE e.id=? AND i.id=? AND e.workspace_id=? AND e.remote_marker=? AND e.code=?)`, active, b.ID, workspace, operation, reason).Scan(&exact); err != nil {
			return err
		}
		if !exact {
			return ErrInspectionStale
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	now := time.Now()
	var event int64
	err = tx.QueryRowContext(ctx, `INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at,
		destination_key,remote_id,binding_id,operation_id,binding_version,workspace_id,remote_marker)
		VALUES(?,?,'inspection_retirement','authorized',?,?,?,?,?,?,?,?,?,?) RETURNING id`,
		b.AccountID, a.Email, reason, fmt.Sprintf("inspection-retirement:%d", f.ID), now.Unix(),
		b.DestinationKey, b.Sub2AccountID, b.ID, b.OperationID, b.CredentialVersion, workspace, operation).Scan(&event)
	if err != nil {
		return err
	}
	var unknown bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sub2_inspection_findings WHERE destination=? AND remote_id=? AND operation_state IN ('unknown','dispatched'))`, b.DestinationKey, b.Sub2AccountID).Scan(&unknown)
	if err != nil {
		return err
	}
	var due int64
	if unknown {
		// Sub2 requests have a 30-second transport deadline. Creation holds the
		// account lease so this grace period covers the previous process too.
		due = now.Add(time.Minute).UnixMilli()
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO sub2_inspection_retirements(event_id,finding_id,next_at) VALUES(?,?,?)`, event, f.ID, due); err != nil {
		return err
	}
	if reason != "personal_free" {
		policy := Sub2PolicyOfficialUnavailable
		if reason == "local_discarded" {
			policy = Sub2PolicyDiscarded
		}
		if err = finalizeTerminalUnavailableTx(ctx, tx, b.AccountID, "", 0, policy); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sub2_imports SET state='cleanup_pending',updated_at=? WHERE id=?`, now.Unix(), b.ID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE account_recovery_tasks SET state='canceled',retry_action='',next_retry_at=NULL,last_error='原绑定已进入退役清理',updated_at=?
		WHERE destination_key=? AND account_id=? AND sub2_account_id=? AND state NOT IN ('completed','canceled')`, now.UnixMilli(), b.DestinationKey, b.AccountID, b.Sub2AccountID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) InspectionRetirementForBinding(ctx context.Context, b Sub2Import) (*InspectionRetirement, error) {
	var r InspectionRetirement
	err := s.db.QueryRowContext(ctx, `SELECT e.id,r.finding_id,r.phase,e.code,e.workspace_id,e.remote_marker,r.dispatch_count,r.next_at
	 FROM account_lifecycle_events e JOIN sub2_inspection_retirements r ON r.event_id=e.id JOIN sub2_imports i ON `+retirementBindingMatch+`
	 WHERE i.id=? AND i.destination_key=? AND i.sub2_account_id=? AND i.operation_id=? AND i.credential_version=? AND r.phase NOT IN ('canceled','completed')
	 ORDER BY e.id DESC LIMIT 1`, b.ID, b.DestinationKey, b.Sub2AccountID, b.OperationID, b.CredentialVersion).Scan(&r.EventID, &r.FindingID, &r.Phase, &r.Reason, &r.Workspace, &r.RemoteOperation, &r.DispatchCount, &r.NextAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &r, err
}

// Consume one write against the immutable decision only after local policy,
// current scope and the original binding are re-read in a single transaction.
func (s *Store) DispatchInspectionRetirement(ctx context.Context, r *InspectionRetirement, b Sub2Import, phase string) error {
	if phase != "pause_dispatched" && phase != "delete_dispatched" {
		return ErrInspectionStale
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var a Account
	var granted bool
	err = tx.QueryRowContext(ctx, `SELECT a.status,a.sub2_policy,COALESCE(a.plan_type,''),(`+inspectionScopeAllows+`
	AND NOT EXISTS(SELECT 1 FROM recovery_settings WHERE id=1 AND enabled=0))
	FROM sub2_inspection_retirements r JOIN account_lifecycle_events e ON e.id=r.event_id
	JOIN sub2_inspection_findings f ON f.id=r.finding_id JOIN sub2_imports i ON `+retirementBindingMatch+`
	JOIN accounts a ON a.id=i.account_id WHERE i.id=? AND r.event_id=? AND i.state='cleanup_pending' AND i.create_acknowledged=1
	AND i.linked_remote_operation IS ? AND (SELECT COUNT(*) FROM sub2_imports WHERE destination_key=i.destination_key AND sub2_account_id=i.sub2_account_id)=1`,
		b.ID, r.EventID, b.LinkedRemoteOperation).Scan(&a.Status, &a.Sub2Policy, &a.PlanType, &granted)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInspectionStale
	}
	if err != nil {
		return err
	}
	if retirementReason(a) != r.Reason {
		if _, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_retirements SET phase='canceled',reason='policy_changed' WHERE event_id=?`, r.EventID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE sub2_imports SET state='imported',last_error='' WHERE id=? AND operation_id=? AND state='cleanup_pending'`, b.ID, b.OperationID); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		return ErrInspectionStale
	}
	if !granted {
		return ErrInspectionStale
	}
	if r.DispatchCount >= 4 {
		if _, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_retirements SET phase='review_required',reason='dispatch_budget_exhausted',next_at=? WHERE event_id=? AND dispatch_count>=4 AND phase NOT IN ('canceled','completed')`, time.Now().Add(30*time.Minute).UnixMilli(), r.EventID); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		return ErrInspectionStale
	}
	now := time.Now()
	res, err := tx.ExecContext(ctx, `UPDATE sub2_inspection_retirements SET phase=?,dispatch_count=dispatch_count+1,reason='receipt_pending',next_at=?
	 WHERE event_id=? AND dispatch_count=? AND phase=? AND next_at<=?`, phase, now.Add(time.Minute).UnixMilli(), r.EventID, r.DispatchCount, r.Phase, now.UnixMilli())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrInspectionStale
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.Phase = phase
	r.DispatchCount++
	return nil
}

func (s *Store) InspectionPauseConfirmed(ctx context.Context, r *InspectionRetirement) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sub2_inspection_retirements SET next_at=0,reason='pause_confirmed' WHERE event_id=? AND phase='pause_dispatched' AND dispatch_count=?`, r.EventID, r.DispatchCount)
	return err
}

func (s *Store) DeferInspectionRetirement(ctx context.Context, b Sub2Import, reason string, next time.Time) error {
	if !inspectionCode.MatchString(reason) {
		return ErrInspectionStale
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sub2_inspection_retirements SET reason=?,next_at=MAX(next_at,?)
	 WHERE event_id IN (SELECT e.id FROM account_lifecycle_events e JOIN sub2_imports i ON `+retirementBindingMatch+`
	 WHERE i.id=? AND i.destination_key=? AND i.operation_id=? AND i.credential_version=?)
	 AND phase NOT IN ('completed','canceled','review_required')`, reason, next.UnixMilli(), b.ID, b.DestinationKey, b.OperationID, b.CredentialVersion)
	return err
}

func finishInspectionRetirementTx(ctx context.Context, tx *sql.Tx, b Sub2Import) error {
	res, err := tx.ExecContext(ctx, `UPDATE sub2_inspection_retirements SET phase='completed',reason='remote_not_found',next_at=0
	  WHERE phase NOT IN ('completed','canceled') AND event_id IN (SELECT e.id FROM account_lifecycle_events e
	  JOIN sub2_imports i ON `+retirementBindingMatch+` WHERE i.id=? AND i.state='remote_missing')`, b.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET operation_state='target_removed'
	  WHERE destination=? AND remote_id=? AND binding_id=? AND operation=? AND account_id=?
	  AND operation_state IN ('dispatched','unknown')`, b.DestinationKey, b.Sub2AccountID, b.ID, b.OperationID, b.AccountID)
	return err
}
