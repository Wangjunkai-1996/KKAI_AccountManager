package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// Called only by the persisted delayed-probe transaction after exact parent
// identity and current-version validation. A new rejected credential gets its
// own observation; its child task must still acquire fresh OAuth credentials.
func recordInspectionRecheckTx(ctx context.Context, tx *sql.Tx, parent AccountRecoveryTask, b Sub2Import) error {
	allowed, managed, err := inspectionBindingActionAllowed(ctx, tx, b)
	if err != nil || !managed {
		return err
	}
	if !allowed || parent.BindingSnapshot == nil || parent.BindingSnapshot.ExpectedWorkspace == "" {
		return ErrInspectionStale
	}
	var stopped bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM recovery_settings WHERE id=1 AND enabled=0)").Scan(&stopped); err != nil {
		return err
	}
	if stopped {
		return ErrInspectionStale
	}
	// This observation comes from a new probe, rather than from an inventory
	// refreshing the parent's own successful login while it is in flight.
	if _, err := tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET current=0,task_state=CASE WHEN task_state='running' AND operation_state='' THEN 'superseded' ELSE task_state END WHERE destination=? AND remote_id=? AND current=1 AND source_version<>?`,
		b.DestinationKey, b.Sub2AccountID, parent.ResultCredentialAttemptID); err != nil {
		return err
	}
	stamp := time.Now().UTC().UnixNano()
	if err := recordInspectionFinding(ctx, tx, b.DestinationKey, stamp, InspectionFinding{RemoteID: b.Sub2AccountID, AccountID: b.AccountID,
		Binding: &b, SourceVersion: parent.ResultCredentialAttemptID, TargetWorkspace: parent.BindingSnapshot.ExpectedWorkspace,
		Category: "plus", State: "pending", Reason: "recheck_credential_invalid"}); err != nil {
		return err
	}
	// The new probe invalidates the old healthy manifest until a new inventory
	// establishes its complete ID sets. Preserve the last complete snapshot.
	_, err = tx.ExecContext(ctx, `INSERT INTO sub2_inspection_inventory(destination,instance,attempted_at,complete,failure_code,remote_ids,error_ids,attempt_seq,complete_seq)
 VALUES(?1,'',?2,0,'recheck_observed_error','[]','[]',1,0)
 ON CONFLICT(destination) DO UPDATE SET complete=0,failure_code='recheck_observed_error',
 attempt_seq=attempt_seq+1,attempted_at=MAX(attempted_at+1,excluded.attempted_at)`, b.DestinationKey, stamp)
	return err
}

// PendingInspectionApplies limits readback to IDs present on this inventory page.
func (s *Store) PendingInspectionApplies(ctx context.Context, destination string, pageIDs []int64) ([]int64, error) {
	raw, err := json.Marshal(pageIDs)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT remote_id FROM sub2_inspection_findings
		WHERE destination=? AND remote_id IN (SELECT value FROM json_each(?))
		AND operation_state IN ('dispatched','unknown') ORDER BY remote_id`, destination, string(raw))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		pending = append(pending, id)
	}
	return pending, rows.Err()
}

// A fresh detail has authenticated the old task, credential and import marker.
// Match its frozen generation again here even if a replacement now owns this remote ID.
func (s *Store) ConfirmInspectionRecoveryApply(ctx context.Context, task AccountRecoveryTask, workspace, operation string) error {
	if task.BindingSnapshot == nil || task.BindingSnapshot.ApplyFindingID <= 0 || workspace == "" || task.ResultCredentialAttemptID <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE sub2_inspection_findings AS f SET operation_state=''
		WHERE id=? AND destination=? AND remote_id=? AND owner_task_id=? AND account_id=?
		AND operation_state IN ('dispatched','unknown') AND target_workspace=?
		AND EXISTS(SELECT 1 FROM account_recovery_tasks t WHERE t.id=f.owner_task_id AND t.account_id=f.account_id
		AND t.destination_key=f.destination AND t.sub2_account_id=f.remote_id AND t.source_credential_attempt_id=f.source_version
		AND t.result_credential_attempt_id=? AND t.apply_dispatched_version=t.result_credential_attempt_id
		AND json_extract(t.binding_snapshot,'$.inspection_apply_finding_id')=f.id
		AND json_extract(t.binding_snapshot,'$.binding_id')=f.binding_id AND json_extract(t.binding_snapshot,'$.operation_id')=f.operation
		AND json_extract(t.binding_snapshot,'$.linked_remote_operation') IS f.linked_marker
		AND json_extract(t.binding_snapshot,'$.binding_version')=f.binding_version
		AND json_extract(t.binding_snapshot,'$.expected_workspace')=f.target_workspace
		AND json_extract(t.binding_snapshot,'$.remote_operation')=?)`,
		task.BindingSnapshot.ApplyFindingID, task.DestinationKey, task.Sub2AccountID, task.ID, task.AccountID,
		workspace, task.ResultCredentialAttemptID, operation)
	return err
}
