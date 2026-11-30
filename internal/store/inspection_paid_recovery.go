package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// This handoff is authorized by one inspection's completed OAuth confirmation,
// not by a local probe of the newly issued token. The current finding may have
// advanced to that confirmation's own credential version while it was running.
type InspectionPaidRecovery struct {
	Finding                   InspectionFinding
	OriginID, ItemID, Version int64
}

const inspectionPaidRecoverySource = `FROM sub2_inspection_findings f
 JOIN sub2_inspection_findings origin ON origin.destination=f.destination AND origin.remote_id=f.remote_id
 AND origin.account_id=f.account_id AND origin.binding_id=f.binding_id AND origin.operation=f.operation
 AND origin.binding_version=f.binding_version AND origin.linked_marker IS f.linked_marker
 AND origin.target_workspace=f.target_workspace AND origin.category='plus' AND origin.independent=0
 JOIN plan_confirmation_batches batch ON batch.request_key=printf('inspection-%d-%d',origin.id,origin.source_version)
 JOIN plan_confirmation_items receipt ON receipt.batch_id=batch.id AND receipt.account_id=origin.account_id
 AND receipt.source_version=origin.source_version
 JOIN plan_confirmation_items item ON item.id=CASE WHEN receipt.disposition='already_running' THEN receipt.owner_item_id ELSE receipt.id END
 AND item.account_id=origin.account_id AND item.source_version=origin.source_version AND item.state='completed' AND item.outcome='paid'
 JOIN login_attempts attempt ON attempt.id=item.attempt_id AND attempt.plan_confirmation_item_id=item.id
 AND attempt.account_id=f.account_id AND attempt.status='success' AND attempt.observation_source='oauth_login'
 AND attempt.chatgpt_account_id=f.target_workspace
 JOIN accounts a ON a.id=f.account_id AND a.sub2_policy='eligible'
 AND a.status NOT IN ('discarded','deleted','deactivated','deleted_or_deactivated') AND a.chatgpt_account_id=f.target_workspace
 JOIN sub2_imports binding ON binding.id=f.binding_id AND binding.account_id=f.account_id
 AND binding.destination_key=f.destination AND binding.sub2_account_id=f.remote_id AND binding.operation_id=f.operation
 AND binding.credential_version=f.binding_version AND binding.linked_remote_operation IS f.linked_marker
 AND binding.state='imported' AND binding.create_acknowledged=1
 WHERE f.current=1 AND f.category='plus' AND f.independent=0 AND f.target_workspace<>''
 AND f.generation IN (origin.generation,origin.generation+1)
 AND f.state IN ('pending','retry_wait','observed') AND f.source_version IN (origin.source_version,attempt.id)
 AND attempt.id=(SELECT MAX(id) FROM login_attempts WHERE account_id=f.account_id AND status='success')
 AND EXISTS(SELECT 1 FROM sub2_inspection_scope scope WHERE scope.destination=f.destination AND scope.mode='auto')
 AND NOT EXISTS(SELECT 1 FROM recovery_settings WHERE id=1 AND enabled=0)
 AND (SELECT COUNT(*) FROM sub2_imports WHERE destination_key=f.destination AND sub2_account_id=f.remote_id)=1
 AND NOT ` + inspectionUnresolvedWrite

// Claim the existing finding so polling, concurrent workers and restarts retain
// the same retry timer and cannot launch another OAuth or duplicate a handoff.
func (s *Store) ClaimInspectionPaidRecovery(ctx context.Context, destination string, now time.Time) (*InspectionPaidRecovery, error) {
	tx, err := s.beginQueueTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var work InspectionPaidRecovery
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT f.id,origin.id,item.id,attempt.id `+inspectionPaidRecoverySource+`
 AND f.destination=? AND f.owner_task_id=0 AND f.task_state IN ('pending','retry_wait','observed')
 AND (f.next_retry_at IS NULL OR f.next_retry_at<=?)
 AND NOT EXISTS(SELECT 1 FROM account_recovery_tasks prior
 WHERE json_extract(prior.binding_snapshot,'$.inspection_plan_item_id')=item.id)
 AND NOT EXISTS(SELECT 1 FROM account_recovery_tasks active WHERE active.account_id=f.account_id
 AND active.state IN ('queued','validating','disabling_schedule','logging_in','login_succeeded','identity_verified','refreshing_credentials','applying_credentials','credentials_applied','enabling_schedule'))
 ORDER BY COALESCE(f.next_retry_at,f.first_seen/1000000),f.id,origin.id LIMIT 1`, destination, now.UnixMilli()).
		Scan(&id, &work.OriginID, &work.ItemID, &work.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET task_state='running',claim_version=claim_version+1 WHERE id=?`, id); err != nil {
		return nil, err
	}
	work.Finding, err = scanInspectionFinding(tx.QueryRowContext(ctx, `SELECT `+inspectionFindColumns+` FROM sub2_inspection_findings WHERE id=?`, id), destination)
	if err != nil {
		return nil, err
	}
	return &work, tx.Commit()
}

// The caller holds the account lease and supplies a freshly verified import
// marker. The normal recovery worker still performs every remote write gate.
func (s *Store) CreateInspectionPaidRecovery(ctx context.Context, work InspectionPaidRecovery, seen Sub2Import) (AccountRecoveryTask, error) {
	f := work.Finding
	if f.Binding == nil || seen.ObservedRemoteOperation == nil || !sameInspectionBinding(f.Binding, &seen) || work.ItemID <= 0 || work.Version <= 0 {
		return AccountRecoveryTask{}, ErrInspectionStale
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AccountRecoveryTask{}, err
	}
	defer tx.Rollback()
	prior, err := scanAccountRecoveryTask(tx.QueryRowContext(ctx, accountRecoverySelect+`
 WHERE json_extract(t.binding_snapshot,'$.inspection_plan_item_id')=?`, work.ItemID))
	if err == nil {
		if prior.AccountID != f.AccountID || prior.DestinationKey != f.Destination || prior.Sub2AccountID != f.RemoteID || prior.BindingSnapshot == nil || !prior.BindingSnapshot.matches(seen) {
			return AccountRecoveryTask{}, ErrInspectionStale
		}
		return prior, nil
	}
	if !errors.Is(err, ErrAccountRecoveryNotFound) {
		return AccountRecoveryTask{}, err
	}
	var allowed bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 `+inspectionPaidRecoverySource+`
 AND f.id=? AND f.generation=? AND f.claim_version=? AND f.task_state='running' AND f.owner_task_id=0
 AND origin.id=? AND item.id=? AND attempt.id=?)`, f.ID, f.Generation, f.ClaimVersion, work.OriginID, work.ItemID, work.Version).Scan(&allowed); err != nil {
		return AccountRecoveryTask{}, err
	}
	if !allowed {
		return AccountRecoveryTask{}, ErrInspectionStale
	}
	plan, err := observedCredentialPlan(ctx, tx, f.AccountID, work.Version)
	if err != nil {
		return AccountRecoveryTask{}, err
	}
	if !IsSub2PaidPlan(plan) {
		return AccountRecoveryTask{}, ErrInspectionStale
	}
	snapshot, err := freezeRecoveryBinding(ctx, tx, f.AccountID, f.RemoteID, f.Destination, &seen)
	if err != nil {
		return AccountRecoveryTask{}, err
	}
	var frozen RecoveryBindingSnapshot
	if snapshot == nil {
		return AccountRecoveryTask{}, ErrInspectionStale
	}
	if err = json.Unmarshal([]byte(*snapshot), &frozen); err != nil {
		return AccountRecoveryTask{}, err
	}
	frozen.ExpectedWorkspace, frozen.InspectionPlanItemID = f.TargetWorkspace, work.ItemID
	raw, err := json.Marshal(frozen)
	if err != nil {
		return AccountRecoveryTask{}, err
	}
	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `INSERT INTO account_recovery_tasks(account_id,source_credential_attempt_id,result_credential_attempt_id,
 sub2_account_id,original_schedulable,destination_key,state,created_at,updated_at,binding_snapshot)
 VALUES(?,?,?,?,1,?,'queued',?,?,?) ON CONFLICT DO NOTHING`, f.AccountID, f.SourceVersion, work.Version, f.RemoteID, f.Destination, now, now, string(raw))
	if err != nil {
		return AccountRecoveryTask{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return AccountRecoveryTask{}, err
		}
		return AccountRecoveryTask{}, ErrAccountBusy
	}
	id, err := res.LastInsertId()
	if err != nil {
		return AccountRecoveryTask{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET owner_task_id=?,task_state='queued',task_reason='confirmed_paid_recovery',next_retry_at=NULL WHERE id=?`, id, f.ID); err != nil {
		return AccountRecoveryTask{}, err
	}
	task, err := scanAccountRecoveryTask(tx.QueryRowContext(ctx, accountRecoverySelect+` WHERE t.id=?`, id))
	if err != nil {
		return AccountRecoveryTask{}, err
	}
	return task, tx.Commit()
}

// The observer may have advanced the finding to the confirmation's result.
// Its preceding remote recovery marker still names the confirmation's source.
func (s *Store) InspectionPaidRecoverySourceVersion(ctx context.Context, task AccountRecoveryTask) (int64, error) {
	if task.BindingSnapshot == nil || task.BindingSnapshot.InspectionPlanItemID == 0 {
		return task.SourceCredentialAttemptID, nil
	}
	var source int64
	err := s.db.QueryRowContext(ctx, `SELECT item.source_version FROM plan_confirmation_items item
 JOIN login_attempts attempt ON attempt.id=item.attempt_id AND attempt.plan_confirmation_item_id=item.id
 WHERE item.id=? AND item.account_id=? AND item.state='completed' AND item.outcome='paid'
 AND attempt.id=? AND attempt.account_id=item.account_id AND attempt.status='success'`,
		task.BindingSnapshot.InspectionPlanItemID, task.AccountID, task.ResultCredentialAttemptID).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrInspectionStale
	}
	return source, err
}
