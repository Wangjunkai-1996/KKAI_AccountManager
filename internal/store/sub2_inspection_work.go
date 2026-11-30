package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type InspectionScope struct {
	Mode     string `json:"mode"`
	Category string `json:"category"`
	RemoteID int64  `json:"remote_id"`
}

func (s *Store) GetInspectionScope(ctx context.Context, destination string) (InspectionScope, error) {
	var scope InspectionScope
	err := s.db.QueryRowContext(ctx, `SELECT mode,category,remote_id FROM sub2_inspection_scope WHERE destination=?`, destination).Scan(&scope.Mode, &scope.Category, &scope.RemoteID)
	if errors.Is(err, sql.ErrNoRows) {
		return InspectionScope{Mode: "observe"}, nil
	}
	return scope, err
}

func (s *Store) SetInspectionScope(ctx context.Context, destination string, scope InspectionScope) error {
	if destination == "" {
		return errors.New("inspection destination is required")
	}
	switch scope.Mode {
	case "observe", "auto":
		if scope.Category != "" || scope.RemoteID != 0 {
			return errors.New("this inspection scope does not take a target")
		}
	case "pilot", "category":
		if scope.Category != "plus" || scope.Mode == "pilot" && scope.RemoteID <= 0 || scope.Mode == "category" && scope.RemoteID != 0 {
			return errors.New("invalid inspection execution scope")
		}
	default:
		return errors.New("invalid inspection scope mode")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if scope.Mode == "category" {
		var certified bool
		err = tx.QueryRowContext(ctx, `WITH verified AS (`+inspectionVerifiedTargets+`)
          SELECT EXISTS(SELECT 1 FROM sub2_inspection_scope g WHERE g.destination=?1 AND g.category=?3
            AND (g.mode='category' OR (g.mode='pilot' AND EXISTS(SELECT 1 FROM verified WHERE remote_id=g.remote_id))))`,
			destination, time.Now().Add(-3*time.Minute).UnixNano(), scope.Category).Scan(&certified)
		if err != nil {
			return err
		}
		if !certified {
			return ErrInspectionStale
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sub2_inspection_scope(destination,mode,category,remote_id) VALUES(?,?,?,?)
 ON CONFLICT(destination) DO UPDATE SET mode=excluded.mode,category=excluded.category,remote_id=excluded.remote_id`,
		destination, scope.Mode, scope.Category, scope.RemoteID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// The latest complete inventory must postdate both delayed probes and still
// contain the healthy, exact binding and credential version that passed.
const inspectionVerifiedTargets = `SELECT DISTINCT f.remote_id FROM sub2_inspection_findings f
 JOIN account_recovery_tasks t ON t.id=f.owner_task_id AND t.destination_key=f.destination AND t.sub2_account_id=f.remote_id AND t.account_id=f.account_id
 JOIN account_recovery_rechecks r ON r.task_id=t.id AND r.round>=2 AND r.state='passed'
 JOIN sub2_inspection_inventory v ON v.destination=f.destination AND v.complete=1 AND v.attempted_at>=?2 AND v.attempted_at/1000000>=r.updated_at
 JOIN sub2_imports i ON i.destination_key=f.destination AND i.sub2_account_id=f.remote_id AND i.account_id=f.account_id
   AND i.id=f.binding_id AND i.operation_id=f.operation AND i.linked_remote_operation IS f.linked_marker AND i.state='imported' AND i.create_acknowledged=1
 JOIN login_attempts a ON a.id=t.result_credential_attempt_id AND a.account_id=f.account_id AND a.status='success' AND a.chatgpt_account_id=f.target_workspace
 WHERE f.destination=?1 AND f.category='plus' AND f.current=0 AND f.operation_state='' AND t.state='completed'
 AND a.id=(SELECT MAX(id) FROM login_attempts WHERE account_id=t.account_id AND status='success')
 AND EXISTS(SELECT 1 FROM json_each(v.remote_ids) WHERE value=f.remote_id)
 AND NOT EXISTS(SELECT 1 FROM json_each(v.error_ids) WHERE value=f.remote_id)
 AND NOT EXISTS(SELECT 1 FROM sub2_inspection_findings newer WHERE newer.destination=f.destination AND newer.remote_id=f.remote_id AND newer.id>f.id)`

func (s *Store) InspectionVerifiedCount(ctx context.Context, destination string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+inspectionVerifiedTargets+`)`, destination, time.Now().Add(-3*time.Minute).UnixNano()).Scan(&n)
	return n, err
}

const inspectionScopeAllows = `EXISTS(SELECT 1 FROM sub2_inspection_scope g WHERE g.destination=f.destination AND (
 (g.mode='auto' AND f.category IN ('plus','free','retire')) OR
 (g.category=f.category AND (g.mode='category' OR (g.mode='pilot' AND g.remote_id=f.remote_id)))))`
const inspectionUnresolvedWrite = `EXISTS(SELECT 1 FROM sub2_inspection_findings prior WHERE prior.destination=f.destination AND prior.remote_id=f.remote_id
 AND prior.operation_state IN ('dispatched','unknown'))`

// ClaimInspectionFinding leases local evidence review. The claim itself grants no
// authority for a network operation; those operations need fresh provider evidence.
func (s *Store) ClaimInspectionFinding(ctx context.Context, destination string, now time.Time, monitorInstance ...string) (*InspectionFinding, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var instance string
	if len(monitorInstance) == 1 {
		instance = monitorInstance[0]
	}
	var id int64
	err = tx.QueryRowContext(ctx, `UPDATE sub2_inspection_findings SET task_state='running',claim_version=claim_version+1 WHERE id=(
 SELECT f.id FROM sub2_inspection_findings f WHERE f.destination=? AND f.current=1 AND NOT EXISTS(SELECT 1 FROM recovery_settings WHERE id=1 AND enabled=0) AND f.state IN ('pending','retry_wait')
 AND f.task_state IN ('pending','retry_wait') AND (f.next_retry_at IS NULL OR f.next_retry_at<=?) AND `+inspectionScopeAllows+`
 AND ((f.category IN ('free','retire') AND EXISTS(SELECT 1 FROM sub2_inspection_inventory v WHERE v.destination=f.destination AND v.complete=1
  AND v.instance=? AND v.attempt_seq=v.complete_seq AND v.attempted_at>=?)) OR (f.category NOT IN ('free','retire') AND NOT `+inspectionUnresolvedWrite+`))
 ORDER BY COALESCE(f.next_retry_at,f.first_seen/1000000),f.id LIMIT 1)
 RETURNING id`, destination, now.UnixMilli(), instance, now.Add(-3*time.Minute).UnixNano()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f, err := scanInspectionFinding(tx.QueryRowContext(ctx, `SELECT `+inspectionFindColumns+` FROM sub2_inspection_findings WHERE id=?`, id), destination)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &f, nil
}

// A normal check completion can enqueue and finish recovery before the inspection
// worker next runs. Persist the association with creation or claim of the exact
// scoped recovery. This only records ownership and never grants write permission.
func attachInspectionRecoveryTx(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE sub2_inspection_findings AS f SET owner_task_id=?1, task_state='queued',
 task_reason='normal_recovery_queued',next_retry_at=NULL WHERE f.current=1 AND f.category='plus'
 AND f.owner_task_id IN (0,?1) AND f.operation_state='' AND f.task_state IN ('pending','running','retry_wait','queued')
 AND EXISTS(SELECT 1 FROM account_recovery_tasks t WHERE t.id=?1 AND t.purpose='recovery'
 AND t.destination_key=f.destination AND t.sub2_account_id=f.remote_id AND t.account_id=f.account_id
 AND t.source_credential_attempt_id=f.source_version AND t.state IN ('queued','validating','disabling_schedule','logging_in','login_succeeded','identity_verified','refreshing_credentials','applying_credentials','credentials_applied','enabling_schedule')
 AND json_extract(t.binding_snapshot,'$.expected_workspace')=f.target_workspace AND f.target_workspace<>''
 AND json_extract(t.binding_snapshot,'$.binding_id')=f.binding_id AND json_extract(t.binding_snapshot,'$.operation_id')=f.operation
 AND json_extract(t.binding_snapshot,'$.binding_version')=f.binding_version
 AND json_extract(t.binding_snapshot,'$.linked_remote_operation') IS f.linked_marker)`, id)
	return err
}

// AttachInspectionRecovery records reuse of an existing active task using the
// same SQL and binding coordinates used at creation.
func (s *Store) AttachInspectionRecovery(ctx context.Context, taskID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = attachInspectionRecoveryTx(ctx, tx, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SettleInspectionFinding(ctx context.Context, claimed InspectionFinding, state, reason string, next *time.Time, ownerTaskID int64) error {
	if state == "running" || !inspectionCode.MatchString(state) || !inspectionCode.MatchString(reason) || ownerTaskID < 0 || (state == "retry_wait") != (next != nil) {
		return errors.New("invalid inspection settlement")
	}
	var due any
	if next != nil {
		due = next.UnixMilli()
	}
	res, err := s.db.ExecContext(ctx, `UPDATE sub2_inspection_findings SET task_state=?,task_reason=?,next_retry_at=?,retries=retries+?,owner_task_id=?,
 operation_state=CASE WHEN ?='write_unknown' THEN 'unknown' ELSE operation_state END
 WHERE destination=? AND id=? AND current=1 AND generation=? AND claim_version=? AND task_state='running' AND owner_task_id IN (0,?)`, state, reason, due, boolInt(state == "retry_wait"), ownerTaskID, state, claimed.Destination, claimed.ID, claimed.Generation, claimed.ClaimVersion, ownerTaskID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrInspectionStale
	}
	return err
}

func (s *Store) InspectionBindingActionAllowed(ctx context.Context, b Sub2Import) (bool, bool, error) {
	return inspectionBindingActionAllowed(ctx, s.db, b)
}

func inspectionBindingActionAllowed(ctx context.Context, q recoveryBindingReader, b Sub2Import) (bool, bool, error) {
	var allowed, managed bool
	err := q.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM sub2_inspection_findings f
 WHERE f.destination=?1 AND f.remote_id=?2 AND (f.operation_state IN ('dispatched','unknown')
 OR (f.account_id=?3 AND f.binding_id=?4 AND f.operation=?5 AND (f.independent=1 OR f.category IN ('team','free','retire')
 OR (f.category='plus' AND NOT `+inspectionScopeAllows+`))))),
 EXISTS(SELECT 1 FROM sub2_inspection_findings f WHERE f.destination=?1 AND f.remote_id=?2 AND
 (f.operation_state IN ('dispatched','unknown') OR (f.account_id=?3 AND f.binding_id=?4 AND f.operation=?5 AND (f.independent=1 OR f.category IN ('team','plus','free','retire')))))`, b.DestinationKey, b.Sub2AccountID, b.AccountID, b.ID, b.OperationID).Scan(&allowed, &managed)
	return allowed, managed, err
}

// ApproveInspectionEligibility corrects metadata using the exact account, binding
// and scoped observation. It does not mint credentials or change remote state.
func (s *Store) ApproveInspectionEligibility(ctx context.Context, claimed InspectionFinding) error {
	if claimed.Category != "plus" || claimed.Binding == nil || claimed.TargetWorkspace == "" || claimed.SourceVersion <= 0 {
		return ErrInspectionStale
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	f, err := scanInspectionFinding(tx.QueryRowContext(ctx, `SELECT `+inspectionFindColumns+` FROM sub2_inspection_findings f
 WHERE id=? AND current=1 AND NOT EXISTS(SELECT 1 FROM recovery_settings WHERE id=1 AND enabled=0) AND generation=? AND claim_version=? AND destination=? AND task_state='running' AND state='pending' AND category='plus'
 AND `+inspectionScopeAllows+` AND NOT `+inspectionUnresolvedWrite, claimed.ID, claimed.Generation, claimed.ClaimVersion, claimed.Destination), claimed.Destination)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInspectionStale
	}
	if err != nil {
		return err
	}
	if f.Binding == nil || f.SourceVersion != claimed.SourceVersion || !sameInspectionBinding(f.Binding, claimed.Binding) || f.AccountID != claimed.AccountID || f.TargetWorkspace != claimed.TargetWorkspace {
		return ErrInspectionStale
	}
	plan, err := observedCredentialPlan(ctx, tx, f.AccountID, f.SourceVersion)
	if err != nil {
		return err
	}
	if !IsSub2PaidPlan(plan) {
		return ErrInspectionStale
	}
	b := f.Binding
	res, err := tx.ExecContext(ctx, `UPDATE accounts SET sub2_policy='eligible' WHERE id=?1 AND sub2_policy IN ('unknown','eligible') AND status NOT IN ('deleted','deactivated','deleted_or_deactivated','discarded')
 AND lower(trim(plan_type))=lower(trim(?2)) AND chatgpt_account_id=?3
 AND ?4=(SELECT MAX(id) FROM login_attempts WHERE account_id=?1 AND status='success')
 AND EXISTS(SELECT 1 FROM login_attempts WHERE id=?4 AND account_id=?1 AND chatgpt_account_id=?3)
 AND NOT EXISTS(SELECT 1 FROM account_lifecycle_events e WHERE e.account_id=?1 AND e.source='workspace_issue' AND e.source_credential_version=?4)
 AND (SELECT COUNT(*) FROM sub2_imports WHERE destination_key=?5 AND sub2_account_id=?6 AND state='imported')=1
 AND EXISTS(SELECT 1 FROM sub2_imports i WHERE i.destination_key=?5 AND i.sub2_account_id=?6 AND i.id=?7 AND i.operation_id=?8 AND i.credential_version=?9
 AND i.account_id=?1 AND i.state='imported' AND i.create_acknowledged=1 AND i.linked_remote_operation IS ?10 AND NOT (`+inspectionIndependentBindingSQL+`))`,
		f.AccountID, plan, f.TargetWorkspace, f.SourceVersion, f.Destination, f.RemoteID, b.ID, b.OperationID, b.CredentialVersion, b.LinkedRemoteOperation)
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
	return tx.Commit()
}
