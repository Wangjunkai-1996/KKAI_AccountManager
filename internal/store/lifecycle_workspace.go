package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/accountstate"
)

const Sub2CleanupQuarantined = "cleanup_quarantined"

var ErrSub2CleanupQuarantined = errors.New("原绑定已隔离，需要核实归属")

func (s *Store) migrateWorkspaceEvidence(ctx context.Context) error {
	if err := s.initRecoverySettings(ctx); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for table, columns := range map[string][]string{
		"account_lifecycle_events": {"source_credential_version INTEGER", "workspace_id TEXT", "parent_event_id INTEGER REFERENCES account_lifecycle_events(id) ON DELETE RESTRICT", "destination_key TEXT", "binding_id INTEGER", "remote_id INTEGER", "operation_id TEXT", "binding_version INTEGER", "source_recovery_task_id INTEGER", "recovery_source_version INTEGER", "recovery_result_version INTEGER", "recovery_stage TEXT", "original_schedulable INTEGER", "pause_receipt TEXT", "remote_marker TEXT", "remote_updated_at TEXT"},
		"account_recovery_tasks":   {"workspace_event_id INTEGER REFERENCES account_lifecycle_events(id) ON DELETE RESTRICT"},
	} {
		for _, col := range columns {
			var exists bool
			name, _, _ := strings.Cut(col, " ")
			if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", table, name).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				if _, err = tx.ExecContext(ctx, "ALTER TABLE "+table+" ADD COLUMN "+col); err != nil {
					return err
				}
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS account_workspace_episode ON account_lifecycle_events(account_id,source_credential_version,workspace_id)
        WHERE source='workspace_issue' AND parent_event_id IS NULL AND source_credential_version IS NOT NULL AND workspace_id IS NOT NULL`); err != nil {
		return err
	}
	// A pending row with no personal terminal grant cannot authorize deletion.
	// Free and discarded accounts use their own independent cleanup grants.
	_, err = tx.ExecContext(ctx, `UPDATE sub2_imports AS i SET state='cleanup_quarantined',last_error='旧工作区清理授权已隔离'
        WHERE i.state='cleanup_pending' AND COALESCE((`+officialCleanupGrant+`),0)=0 AND NOT (`+retirementHasIntent+`)
        AND EXISTS(SELECT 1 FROM accounts a WHERE a.id=i.account_id AND a.sub2_policy NOT IN ('free_local','discarded'))`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func recordWorkspaceLoginFailureTx(ctx context.Context, tx *sql.Tx, accountID, attemptID int64, code string) error {
	identity := code == "identity_changed" || code == "identity_error"
	if !accountstate.IsWorkspaceIssueCode(code) && !identity {
		return nil
	}
	var version int64
	err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(id),0) FROM login_attempts WHERE account_id=? AND status='success' AND id<?", accountID, attemptID).Scan(&version)
	if err != nil {
		return err
	}
	if identity {
		_, err = tx.ExecContext(ctx, `INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,source_credential_version,observed_at)
          SELECT id,email,'login_identity','requires_action','identity_changed',?,?,? FROM accounts WHERE id=? ON CONFLICT(dedupe_key) DO NOTHING`, fmt.Sprintf("identity:login:%d", attemptID), version, time.Now().Unix(), accountID)
		return err
	}
	return recordWorkspaceEvidenceTx(ctx, tx, accountID, version, code, fmt.Sprintf("workspace:login:%d", attemptID), fmt.Sprintf("login_attempt:%d", attemptID), nil)
}

func recordWorkspaceCheckTx(ctx context.Context, tx *sql.Tx, item AccountCheck, result AccountCheckResult) error {
	if item.AccountID == nil || item.CredentialAttemptID == nil {
		return nil
	}
	if terminal, _ := lifecycleStatusForAccountCheck(result); terminal != "" {
		return nil
	}
	for _, code := range []string{result.ErrorCode, result.StreamErrorCode} {
		if accountstate.IsWorkspaceIssueCode(code) {
			var attempted bool
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(request_attempted,0) FROM account_checks WHERE id=? AND state='finished'`, item.ID).Scan(&attempted); err != nil {
				return err
			}
			if !attempted {
				return nil
			}
			return recordWorkspaceEvidenceTx(ctx, tx, *item.AccountID, *item.CredentialAttemptID, code, fmt.Sprintf("workspace:check:%d", item.ID), fmt.Sprintf("account_check:%d", item.ID), nil)
		}
	}
	return nil
}

func (s *Store) RecordWorkspaceProbe(ctx context.Context, task AccountRecoveryTask, binding Sub2Import, code, key string) error {
	accountID, version := task.AccountID, task.ResultCredentialAttemptID
	if !accountstate.IsWorkspaceIssueCode(code) || !strings.HasPrefix(key, fmt.Sprintf("workspace:sub2:%d:%d:", task.ID, version)) {
		return errors.New("invalid workspace observation")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var present bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sub2_imports b JOIN account_recovery_tasks t ON t.account_id=b.account_id AND t.sub2_account_id=b.sub2_account_id
      WHERE t.id=? AND t.result_credential_attempt_id=? AND (t.destination_key='' OR t.destination_key=b.destination_key)
      AND b.id=? AND b.account_id=? AND b.destination_key=? AND b.sub2_account_id=? AND b.operation_id=? AND b.credential_version=? AND b.state='imported' AND b.create_acknowledged=1)`, task.ID, version, binding.ID, accountID, binding.DestinationKey, binding.Sub2AccountID, binding.OperationID, binding.CredentialVersion).Scan(&present)
	if err != nil {
		return err
	}
	if !present {
		return ErrAccountRecoveryStale
	}
	if err = recordWorkspaceEvidenceTx(ctx, tx, accountID, version, code, key, fmt.Sprintf("recovery_task:%d", task.ID), &binding); err != nil {
		return err
	}
	return tx.Commit()
}

func recordWorkspaceEvidenceTx(ctx context.Context, tx *sql.Tx, accountID, version int64, code, key, request string, binding *Sub2Import) error {
	var email, workspace string
	var current int64
	var acct Account
	err := tx.QueryRowContext(ctx, `SELECT email,status,sub2_policy,COALESCE((SELECT MAX(id) FROM login_attempts WHERE account_id=a.id AND status='success'),0),
        COALESCE((SELECT chatgpt_account_id FROM login_attempts WHERE id=? AND account_id=a.id AND status='success'),'')
        FROM accounts a WHERE id=?`, version, accountID).Scan(&email, &acct.Status, &acct.Sub2Policy, &current, &workspace)
	if err != nil {
		return err
	}
	if current != version || acct.IsTerminalUnavailable() {
		return nil
	}
	var parent sql.NullInt64
	if strings.HasPrefix(request, "login_attempt:") {
		err = tx.QueryRowContext(ctx, `SELECT i.workspace_event_id FROM login_attempts a JOIN plan_confirmation_items i ON i.id=a.plan_confirmation_item_id
           JOIN account_lifecycle_events e ON e.id=i.workspace_event_id
           WHERE a.account_id=? AND i.account_id=a.account_id AND e.account_id=i.account_id AND e.source='workspace_issue' AND 'login_attempt:'||a.id=?
           AND (e.workspace_id IS NULL OR ?='' OR e.workspace_id=?)`, accountID, request, workspace, workspace).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	} else if binding != nil && strings.HasPrefix(request, "recovery_task:") {
		err = tx.QueryRowContext(ctx, `SELECT e.id FROM account_recovery_tasks t JOIN account_lifecycle_events e ON e.id=t.workspace_event_id
          WHERE 'recovery_task:'||t.id=? AND t.account_id=? AND t.result_credential_attempt_id=?
          AND e.account_id=t.account_id AND e.source='workspace_issue' AND e.parent_event_id IS NULL AND e.workspace_id=?
          AND e.binding_id=? AND e.destination_key=? AND e.remote_id=? AND e.operation_id=? AND e.binding_version=?`,
			request, accountID, version, workspace, binding.ID, binding.DestinationKey, binding.Sub2AccountID, binding.OperationID, binding.CredentialVersion).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if !parent.Valid && workspace != "" {
		err = tx.QueryRowContext(ctx, `SELECT id FROM account_lifecycle_events WHERE account_id=? AND source='workspace_issue' AND source_credential_version=? AND workspace_id=? AND parent_event_id IS NULL`, accountID, version, workspace).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	var frozen Sub2Import
	if binding != nil {
		frozen = *binding
	} else if request != "" {
		// A login can have several destinations. Only save a binding when its
		// frozen tuple is unambiguous; the event still applies to the account.
		err = tx.QueryRowContext(ctx, `SELECT b.binding_id,b.destination,b.sub2_id,b.operation,b.binding_version FROM lifecycle_request_bindings b
            WHERE b.request_key=? AND b.account_id=? AND b.source_version=?
            AND (SELECT COUNT(*) FROM lifecycle_request_bindings WHERE request_key=?)=1`, request, accountID, version, request).Scan(&frozen.ID, &frozen.DestinationKey, &frozen.Sub2AccountID, &frozen.OperationID, &frozen.CredentialVersion)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	insert, err := tx.ExecContext(ctx, `INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at,source_credential_version,workspace_id,parent_event_id,binding_id,destination_key,remote_id,operation_id,binding_version)
      VALUES(?,?,'workspace_issue','requires_action',?,?,?,?,NULLIF(?,''),?,NULLIF(?,0),NULLIF(?,''),NULLIF(?,0),NULLIF(?,''),NULLIF(?,0)) ON CONFLICT(dedupe_key) DO NOTHING`, accountID, email, strings.ToLower(strings.TrimSpace(code)), key, time.Now().Unix(), version, workspace, parent, frozen.ID, frozen.DestinationKey, frozen.Sub2AccountID, frozen.OperationID, frozen.CredentialVersion)
	if err != nil {
		return err
	}
	if n, err := insert.RowsAffected(); err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE accounts SET sub2_policy=CASE WHEN sub2_policy='free_local' THEN sub2_policy ELSE 'unknown' END WHERE id=?`, accountID)
	return err
}

// WorkspaceRecoveryCheckpoint describes a completed write whose remote identity
// and disabled schedule have both been verified by the recovery worker.
type WorkspaceRecoveryCheckpoint struct {
	TaskID          int64
	RemoteUpdatedAt string
}

// HoldWorkspaceRecovery preserves the original recovery grant. It cannot create
// a task, revive a completed task or grant delivery to a new binding.
func (s *Store) HoldWorkspaceRecovery(ctx context.Context, accountID, version int64, binding Sub2Import, key string, proof WorkspaceRecoveryCheckpoint) (bool, error) {
	if _, err := time.Parse(time.RFC3339Nano, proof.RemoteUpdatedAt); err != nil {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var eventID, source, previousResult int64
	var stage string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(e.parent_event_id,e.id),t.source_credential_attempt_id,t.result_credential_attempt_id,t.state
       FROM account_lifecycle_events e JOIN account_recovery_tasks t ON t.id=? AND t.account_id=e.account_id
       JOIN sub2_imports i ON i.id=e.binding_id AND i.operation_id=e.operation_id AND i.account_id=t.account_id AND i.state='imported'
       AND i.destination_key=e.destination_key AND i.credential_version=e.binding_version AND i.sub2_account_id=e.remote_id
       WHERE e.dedupe_key=? AND e.account_id=? AND e.source='workspace_issue' AND e.source_credential_version=?
       AND e.binding_id=? AND e.workspace_id IS NOT NULL AND i.create_acknowledged=1
       AND t.purpose='recovery' AND t.original_schedulable=1 AND t.workspace_event_id IS NULL
       AND ((t.state='credentials_applied' AND t.result_credential_attempt_id=e.source_credential_version AND e.dedupe_key LIKE 'workspace:sub2:%')
            OR (t.state='logging_in' AND t.result_credential_attempt_id=0 AND t.source_credential_attempt_id=e.source_credential_version AND e.dedupe_key LIKE 'workspace:login:%'))
       AND t.sub2_account_id=i.sub2_account_id AND t.destination_key=i.destination_key
       AND (SELECT count(*) FROM sub2_imports same WHERE same.destination_key=i.destination_key AND same.sub2_account_id=i.sub2_account_id)=1
       AND e.source_credential_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=t.account_id AND status='success')`,
		proof.TaskID, key, accountID, version, binding.ID).Scan(&eventID, &source, &previousResult, &stage)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	marker := []byte("{}")
	if previousResult > 0 {
		marker, _ = json.Marshal(map[string]int64{"task_id": proof.TaskID, "credential_attempt_id": previousResult})
	}
	receipt, _ := json.Marshal(struct {
		Task      int64  `json:"task_id"`
		Remote    int64  `json:"remote_id"`
		Scheduled bool   `json:"schedulable"`
		Stamp     string `json:"updated_at"`
	}{proof.TaskID, binding.Sub2AccountID, false, proof.RemoteUpdatedAt})
	result, err := tx.ExecContext(ctx, `UPDATE account_lifecycle_events SET source_recovery_task_id=?,recovery_source_version=?,recovery_result_version=?,recovery_stage=?,original_schedulable=1,
        destination_key=?,operation_id=?,binding_id=?,binding_version=?,remote_id=?,remote_marker=?,remote_updated_at=?,pause_receipt=?
        WHERE id=? AND source='workspace_issue' AND parent_event_id IS NULL AND source_recovery_task_id IS NULL AND (binding_id IS NULL OR
          (binding_id=? AND destination_key=? AND operation_id=? AND remote_id=? AND binding_version=?))`, proof.TaskID, source, previousResult, stage, binding.DestinationKey, binding.OperationID, binding.ID, binding.CredentialVersion, binding.Sub2AccountID, string(marker), proof.RemoteUpdatedAt, string(receipt), eventID, binding.ID, binding.DestinationKey, binding.OperationID, binding.Sub2AccountID, binding.CredentialVersion)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	result, err = tx.ExecContext(ctx, `UPDATE account_recovery_tasks SET state='unknown',workspace_event_id=?,error_code='workspace_review_pending',failure_stage=state,last_error='工作区订阅需要核实',
      retry_action='',manual_action='',next_retry_at=NULL,updated_at=? WHERE id=? AND state=? AND result_credential_attempt_id=? AND workspace_event_id IS NULL`,
		eventID, time.Now().UnixMilli(), proof.TaskID, stage, previousResult)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	return true, tx.Commit()
}

// Workspace recovery uses the same explicit setting and startup default as
// the server. A persisted operator choice always wins.
func workspaceAutoEnabled(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (bool, error) {
	var enabled bool
	err := q.QueryRowContext(ctx, "SELECT enabled FROM recovery_settings WHERE id=1").Scan(&enabled)
	if !errors.Is(err, sql.ErrNoRows) {
		return enabled, err
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AUTH_AUTO_RECOVERY"))) {
	case "1", "yes", "true", "on":
		return true, nil
	}
	return false, nil
}

func (s *Store) ResumePendingWorkspaceRecoveries(ctx context.Context, positions ...*int64) error {
	var after int64
	if len(positions) > 0 && positions[0] != nil {
		after = *positions[0]
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	enabled, err := workspaceAutoEnabled(ctx, tx)
	if err != nil || !enabled {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT owner.id,owner.account_id,owner.attempt_id FROM account_recovery_tasks t
       JOIN plan_confirmation_items item ON item.workspace_event_id=t.workspace_event_id
       JOIN plan_confirmation_items owner ON owner.id=COALESCE(item.owner_item_id,item.id)
       JOIN accounts a ON a.id=owner.account_id AND a.sub2_policy='eligible'
       WHERE t.error_code='workspace_review_pending' AND t.state='unknown' AND owner.outcome='paid'
         AND owner.account_id=t.account_id AND owner.attempt_id=(SELECT MAX(id) FROM login_attempts WHERE account_id=a.id AND status='success') ORDER BY (owner.id<=?),owner.id LIMIT 100`, after)
	if err != nil {
		return err
	}
	var candidates [][3]int64
	for rows.Next() {
		var v [3]int64
		if err = rows.Scan(&v[0], &v[1], &v[2]); err != nil {
			rows.Close()
			return err
		}
		candidates = append(candidates, v)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, c := range candidates {
		if err = resumeWorkspaceRecoveryTx(ctx, tx, c[0], c[1], c[2]); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(candidates) > 0 && len(positions) > 0 && positions[0] != nil {
		*positions[0] = candidates[len(candidates)-1][0]
	}
	return nil
}

// PauseWorkspaceRecoveryIfDisabled preserves the verified version so the normal
// retry worker can revisit it after the operator enables automatic recovery.
func (s *Store) PauseWorkspaceRecoveryIfDisabled(ctx context.Context, taskID int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var linked bool
	if err = tx.QueryRowContext(ctx, "SELECT workspace_event_id IS NOT NULL FROM account_recovery_tasks WHERE id=?", taskID).Scan(&linked); err != nil || !linked {
		return false, err
	}
	if enabled, err := workspaceAutoEnabled(ctx, tx); err != nil || enabled {
		return false, err
	}
	now := time.Now().UnixMilli()
	_, err = tx.ExecContext(ctx, `UPDATE account_recovery_tasks SET failure_stage=state,state='unknown',retry_action='resume',
        next_retry_at=?,error_code='workspace_automation_paused',last_error='自动恢复已暂停',updated_at=?
        WHERE id=? AND workspace_event_id IS NOT NULL AND result_credential_attempt_id>0 AND state IN
        ('validating','identity_verified','applying_credentials','credentials_applied','enabling_schedule')`, now, now, taskID)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func resumeWorkspaceRecoveryTx(ctx context.Context, tx *sql.Tx, itemID, accountID, attemptID int64) error {
	enabled, err := workspaceAutoEnabled(ctx, tx)
	if err != nil || !enabled {
		return err
	}
	plan, err := observedCredentialPlan(ctx, tx, accountID, attemptID)
	if err != nil || !IsSub2PaidPlan(plan) {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE account_recovery_tasks AS t SET result_credential_attempt_id=?,state='queued',error_code='',last_error='',retry_action='resume',manual_action='',next_retry_at=NULL,updated_at=?
      WHERE t.account_id=? AND t.purpose='recovery' AND t.state='unknown' AND t.error_code='workspace_review_pending'
      AND t.original_schedulable=1 AND t.workspace_event_id IS NOT NULL
      AND NOT EXISTS(SELECT 1 FROM account_recovery_tasks other WHERE other.account_id=t.account_id AND other.id>t.id)
      AND EXISTS(SELECT 1 FROM plan_confirmation_items owner JOIN login_attempts la ON la.id=owner.attempt_id AND la.plan_confirmation_item_id=owner.id
        JOIN account_lifecycle_events e ON e.id=t.workspace_event_id AND e.source_recovery_task_id=t.id AND e.account_id=owner.account_id AND e.parent_event_id IS NULL
        JOIN sub2_imports b ON b.id=e.binding_id AND b.account_id=t.account_id AND b.create_acknowledged=1 AND b.state='imported' AND b.credential_version=e.binding_version
          AND b.destination_key=e.destination_key AND b.sub2_account_id=e.remote_id AND b.operation_id=e.operation_id
        JOIN accounts a ON a.id=owner.account_id AND a.status='active' AND a.sub2_policy='eligible'
        WHERE owner.id=? AND owner.account_id=t.account_id AND owner.disposition='accepted' AND owner.source_version=e.source_credential_version
        AND (owner.workspace_event_id=e.id OR EXISTS(SELECT 1 FROM plan_confirmation_items child WHERE child.owner_item_id=owner.id AND child.source_version=owner.source_version AND child.workspace_event_id=e.id))
        AND e.source_credential_version=COALESCE(NULLIF(t.result_credential_attempt_id,0),t.source_credential_attempt_id)
        AND e.recovery_result_version=t.result_credential_attempt_id AND e.recovery_source_version=t.source_credential_attempt_id
        AND e.original_schedulable=1 AND e.remote_marker IS NOT NULL AND e.remote_updated_at IS NOT NULL AND e.pause_receipt IS NOT NULL
        AND t.destination_key=b.destination_key AND t.sub2_account_id=b.sub2_account_id
        AND la.id=? AND la.account_id=t.account_id AND la.status='success' AND la.id=(SELECT MAX(id) FROM login_attempts WHERE account_id=t.account_id AND status='success'))`,
		attemptID, time.Now().UnixMilli(), accountID, itemID, attemptID)
	return err
}

func (s *Store) WorkspaceRecoveryFence(ctx context.Context, task AccountRecoveryTask, binding Sub2Import) (bool, int64, string, error) {
	var event sql.NullInt64
	if err := s.db.QueryRowContext(ctx, "SELECT workspace_event_id FROM account_recovery_tasks WHERE id=?", task.ID).Scan(&event); err != nil || !event.Valid {
		return false, 0, "", err
	}
	var previous int64
	var stamp string
	err := s.db.QueryRowContext(ctx, `SELECT e.recovery_result_version,e.remote_updated_at FROM account_lifecycle_events e
       JOIN account_recovery_tasks t ON t.workspace_event_id=e.id AND t.id=e.source_recovery_task_id
       JOIN sub2_imports b ON b.id=e.binding_id AND b.account_id=t.account_id AND b.operation_id=e.operation_id
       WHERE e.id=? AND e.account_id=? AND t.id=? AND t.result_credential_attempt_id=?
        AND b.id=? AND b.operation_id=? AND b.credential_version=? AND e.binding_version=b.credential_version AND b.state='imported'
        AND e.remote_id=b.sub2_account_id AND e.destination_key=b.destination_key AND e.original_schedulable=1 AND e.pause_receipt IS NOT NULL
        AND e.source='workspace_issue' AND e.parent_event_id IS NULL
        AND NOT EXISTS(SELECT 1 FROM account_lifecycle_events correction WHERE correction.source='workspace_correction' AND correction.parent_event_id=e.id)`,
		event.Int64, task.AccountID, task.ID, task.ResultCredentialAttemptID, binding.ID, binding.OperationID, binding.CredentialVersion).Scan(&previous, &stamp)
	return true, previous, stamp, err
}

// CurrentWorkspaceIssue fences already queued paid work after a concurrent
// local check reports a workspace failure for its exact successful version.
func (s *Store) CurrentWorkspaceIssue(ctx context.Context, accountID int64) (bool, error) {
	var blocked bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_lifecycle_events e WHERE e.account_id=? AND e.source='workspace_issue'
 AND e.source_credential_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=e.account_id AND status='success'))`, accountID).Scan(&blocked)
	return blocked, err
}
