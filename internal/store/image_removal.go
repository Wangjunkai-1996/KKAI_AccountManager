package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// A retry receipt never proves that an independent removal was requested.
const operatorRemovalSQL = `EXISTS (SELECT 1 FROM image_tasks r WHERE r.effective_task_id=t.id AND r.binding_id=t.binding_id
 AND r.enrollment_source=t.enrollment_source AND r.state='receipt' AND r.reason='remove'
 AND r.request_key IS NOT NULL AND r.request_hash IS NOT NULL)`

const operatorRetrySQL = `t.sent=0 AND t.automatic=0 AND t.permanent=0 AND t.reason='operator_remove'
 AND t.state IN ('retry_wait','review_required') AND ` + operatorRemovalSQL

func (task ImageTask) requiresRemovalProof() bool {
	return task.DesiredState == "removed" && !task.Permanent &&
		(task.EnrollmentSource == ImageSourceDirect || task.Automatic && task.Reason == "operator_remove")
}

func imagePoolRemovalFailure(source, intent, code, stage string, status int) bool {
	if source == ImageSourceDirect && code == "email_verification_required" && stage == "email" {
		return status == 0 || status == 400 || status == 403
	}
	return intent == "reauthorize" && (status == 0 || status == 400 || status == 401 || status == 403 || status == 422) &&
		(stage == "password" || stage == "mfa" || stage == "email" &&
			(code == "credentials_rejected" || code == "invalid_credentials" || code == "incorrect_credentials" || code == "invalid_username_or_password")) &&
		isDiscardedLoginFailure(code, stage, status)
}

func (cfg imageConfig) recoveryRemovalTaskID() int64 {
	if cfg.PausedReason != "reconcile_conflict" || cfg.RecoveryBlockReason != "pending_write" ||
		cfg.InventoryEpoch == "" || cfg.BreakerOpened != nil || cfg.snapshotStale(time.Now().UTC()) {
		return 0
	}
	return cfg.RecoveryRemovalTaskID
}

func canDispatchImageRecoveryRemoval(ctx context.Context, q imageQuerier, cfg imageConfig, task ImageTask) (bool, error) {
	if task.ID != cfg.recoveryRemovalTaskID() || task.Phase != "apply" || task.Sent {
		return false, nil
	}
	b, err := imageBindingFor(ctx, q, cfg, task.AccountID)
	if err != nil {
		return false, err
	}
	id, err := imageRecoveryRemovalTask(ctx, q, b)
	return id == task.ID, err
}

// Bind recovery to the current explicit remove and its immediately preceding
// automatic write. Recheck the original login failure before dispatch.
func imageRecoveryRemovalTask(ctx context.Context, q imageQuerier, b imageBinding) (int64, error) {
	if b.ID == 0 || b.EnrollmentSource != ImageSourceDirect || b.DesiredState != "removed" || b.IntentReason != "operator_remove" ||
		b.Permanent || b.TerminalBlocked || b.AcceptedRevision != 0 || b.ActiveRevision != 0 {
		return 0, nil
	}
	var id int64
	old := ImageTask{BindingID: b.ID, AccountID: b.AccountID, SourceVersion: b.SourceVersion, ManagedRevision: b.ManagedRevision - 1}
	err := q.QueryRowContext(ctx, `SELECT t.id,p.id,p.operation_id FROM image_tasks t JOIN image_tasks p
 ON p.binding_id=t.binding_id AND p.managed_revision=t.managed_revision-1 AND p.enrollment_source=t.enrollment_source
 WHERE t.binding_id=? AND t.managed_revision=? AND t.enrollment_source=? AND t.source_auth_version=?
 AND t.state IN `+imageWorkStates+` AND t.phase='apply' AND t.sent=0 AND t.payload_cipher IS NULL
 AND t.desired_state='removed' AND t.reason='operator_remove' AND t.automatic=0 AND t.permanent=0 AND `+operatorRemovalSQL+`
 AND p.state='superseded_pending' AND p.phase='verify' AND p.sent=1 AND p.result_json='{}'
 AND p.desired_state='removed' AND p.reason='operator_remove' AND p.automatic=1 AND p.permanent=0
 AND p.source_auth_version=t.source_auth_version`, b.ID, b.ManagedRevision, b.EnrollmentSource, b.SourceVersion).Scan(&id, &old.ID, &old.OperationID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	a, err := imageSourceFor(ctx, q, b.AccountID)
	if err != nil || (Account{Status: a.Status, Sub2Policy: a.Policy}).IsTerminalUnavailable() {
		return 0, err
	}
	proven, err := provenAutomaticImageRemoval(ctx, q, old)
	if err != nil || !proven {
		return 0, err
	}
	return id, nil
}

// An explicit remove action may replace a proven pending removal with a new
// revision on the same binding. The earlier request is never sent again.
func canReplaceImageRemoval(ctx context.Context, q imageQuerier, cfg imageConfig, a imageSource, b imageBinding) (bool, error) {
	if b.ID == 0 || !cfg.Configured || cfg.InventoryEpochPending || b.EnrollmentSource != ImageSourceDirect ||
		b.DesiredState != "removed" || b.IntentReason != "operator_remove" || b.State == "removed" ||
		b.Permanent || b.TerminalBlocked || (Account{Status: a.Status, Sub2Policy: a.Policy}).IsTerminalUnavailable() ||
		b.ManagedRevision >= maxImageSafeInteger ||
		b.AcceptedRevision != 0 || b.ActiveRevision != 0 {
		return false, nil
	}
	var task ImageTask
	var operator bool
	err := q.QueryRowContext(ctx, `SELECT t.id,t.operation_id,t.source_auth_version,t.automatic,`+operatorRemovalSQL+`
 FROM image_tasks t
 WHERE t.binding_id=? AND t.managed_revision=? AND t.enrollment_source=? AND t.state='retry_wait'
 AND t.phase='verify' AND t.sent=1 AND t.desired_state='removed' AND t.reason='operator_remove'
 AND t.permanent=0 AND t.result_json='{}'`,
		b.ID, b.ManagedRevision, b.EnrollmentSource).Scan(&task.ID, &task.OperationID, &task.SourceVersion, &task.Automatic, &operator)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !task.Automatic {
		return operator && !task.Automatic, err
	}
	if task.SourceVersion != b.SourceVersion || task.SourceVersion != a.Version {
		return false, nil
	}
	task.BindingID, task.AccountID, task.ManagedRevision = b.ID, b.AccountID, b.ManagedRevision
	return provenAutomaticImageRemoval(ctx, q, task)
}

// A later, confirmed removal fences out older revisions without establishing
// whether any of the older removals ever took effect.
func archiveReplacedImageRemovalsTx(ctx context.Context, tx *sql.Tx, bindingID int64, row ImageRemoteAccount, now time.Time) error {
	result := imageResult(row, "superseded_unconfirmed", nil, now)
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_tasks SET state='superseded',result_json=?,next_retry_at=NULL,updated_at=?
 WHERE binding_id=? AND managed_revision<? AND enrollment_source='direct_image'
 AND sent=1 AND phase IN ('apply','verify') AND state='superseded_pending' AND result_json='{}'
 AND desired_state='removed' AND reason='operator_remove' AND permanent=0`,
		string(raw), now.UnixMilli(), bindingID, row.AcceptedRevision)
	return err
}

// A failure may revoke this pool binding only. Do not change the account or
// treat a request to revoke as evidence of its completion.
func requestImageRemovalTx(ctx context.Context, tx *sql.Tx, task ImageTask, evidence *imageLoginEvidence, code string, at time.Time) (bool, error) {
	a, err := imageSourceFor(ctx, tx, task.AccountID)
	if err != nil || a.Version != task.SourceVersion || a.CredentialsRevision != task.InputCredentialRevision {
		return false, err
	}
	b, err := imageBindingFor(ctx, tx, imageConfig{Source: task.SourceInstance, Target: task.TargetInstance}, task.AccountID)
	if err != nil || b.ID != task.BindingID || b.Permanent || b.TerminalBlocked || b.DesiredState != "active" || b.SourceVersion != a.Version ||
		b.ManagedRevision != task.ManagedRevision || b.AcceptedRevision >= task.ManagedRevision {
		return false, err
	}
	id, op, err := enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "removed", Reason: "operator_remove", Automatic: true, Version: a.Version})
	if err != nil {
		return false, err
	}
	link := &imageLoginRemoval{TaskID: id, OperationID: op}
	if err = tx.QueryRowContext(ctx, "SELECT managed_revision FROM image_tasks WHERE id=?", id).Scan(&link.Revision); err != nil {
		return false, err
	}
	evidence.Outcome, evidence.PoolRemoval = "failed", link
	if _, err = tx.ExecContext(ctx, "UPDATE image_tasks SET last_reason=? WHERE id=?", code, task.ID); err != nil {
		return false, err
	}
	if err = stopImageRepairTx(ctx, tx, task.ID, at.UnixMilli()); err != nil {
		return false, err
	}
	err = recordLifecycleEventTx(ctx, tx, LifecycleEvent{AccountID: task.AccountID, Email: a.Email, Source: "image_pool_removal",
		Status: "pending", Code: code, Reason: "已申请移出生图供应", DedupeKey: "image-pool-removal:" + task.OperationID, ObservedAt: at})
	return err == nil, err
}

// Check the persisted instruction again just before dispatch. Direct bindings
// may have acquired a new successful observation after the original failure.
func provenImageRemoval(ctx context.Context, q imageQuerier, task ImageTask) (bool, error) {
	var automatic, operator bool
	err := q.QueryRowContext(ctx, `SELECT t.automatic,`+operatorRemovalSQL+` FROM image_tasks t
 JOIN image_bindings b ON b.id=t.binding_id AND b.managed_revision=t.managed_revision
 WHERE t.id=? AND t.operation_id=? AND t.managed_revision=? AND t.binding_id=? AND b.auth_account_id=?
 AND b.intent_reason=t.reason AND t.reason='operator_remove' AND t.desired_state=b.desired_state AND t.desired_state='removed'
 AND t.enrollment_source=b.enrollment_source AND t.permanent=0 AND b.permanent=0 AND b.terminal_blocked=0
 AND t.source_auth_version=b.source_auth_version AND t.phase='apply' AND t.sent=0`,
		task.ID, task.OperationID, task.ManagedRevision, task.BindingID, task.AccountID).Scan(&automatic, &operator)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || operator || !automatic {
		return operator && !automatic, err
	}
	return provenAutomaticImageRemoval(ctx, q, task)
}

func provenAutomaticImageRemoval(ctx context.Context, q imageQuerier, task ImageTask) (bool, error) {
	op, err := readImageLoginOperation(q.QueryRowContext(ctx, `SELECT `+qualifiedImageColumns("t", imageLoginOperationColumns)+","+imageLoginRemovalResultSQL+`
 FROM image_tasks t JOIN accounts a ON a.id=? WHERE t.binding_id=? AND t.managed_revision=? AND t.phase='login'
 AND t.source_auth_version=? AND t.source_auth_version=COALESCE((SELECT MAX(id) FROM login_attempts WHERE account_id=a.id AND status='success'),0)
 AND t.input_credential_revision=a.login_credentials_revision AND t.input_credential_revision>0 AND t.attempts>0
 AND EXISTS(SELECT 1 FROM account_lifecycle_events e WHERE e.account_id=a.id AND e.source='image_pool_removal'
 AND e.status='pending' AND e.dedupe_key='image-pool-removal:'||t.operation_id)`,
		task.AccountID, task.BindingID, task.ManagedRevision-1, task.SourceVersion))
	if err != nil || op.ID == 0 {
		return false, err
	}
	e := decodeImageLoginEvidence(op.Progress, op.SourceVersion, op.InputRevision, op.Sent)
	if e == nil || e.PoolRemoval == nil || e.PoolRemoval.TaskID != task.ID || e.PoolRemoval.OperationID != task.OperationID || e.PoolRemoval.Revision != task.ManagedRevision {
		return false, nil
	}
	var source, intent, code, stage string
	var status int
	err = q.QueryRowContext(ctx, `SELECT t.enrollment_source,t.reason,e.code,e.status,e.http_status FROM image_tasks t
 JOIN account_lifecycle_events e ON e.account_id=? AND e.source='image_login_failure'
 AND e.dedupe_key='image-login-failure:'||t.operation_id||':'||t.attempts
 JOIN account_lifecycle_events r ON r.account_id=e.account_id AND r.source='image_pool_removal' AND r.status='pending'
 AND r.dedupe_key='image-pool-removal:'||t.operation_id AND r.code=e.code
 WHERE t.id=?`, task.AccountID, op.ID).Scan(&source, &intent, &code, &stage, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || e.Reason == nil || *e.Reason != code || !imagePoolRemovalFailure(source, intent, code, stage, status) {
		return false, err
	}
	return imageLoginPoolRemovalReceipt(e, op).State == "pending", nil
}
