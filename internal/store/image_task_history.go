package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

var imageOperationID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func migrateImageOperationHistory(tx *sql.Tx) error {
	for _, column := range []struct{ name, definition string }{
		{"last_reason", "TEXT"},
		{"result_json", "TEXT NOT NULL DEFAULT '{}'"},
		{"verification_closed_at", "INTEGER"},
		{"verification_close_reason", "TEXT"},
		{"unreported_active_observed_at", "INTEGER"},
	} {
		var present bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('image_tasks') WHERE name=?)`, column.name).Scan(&present); err != nil {
			return err
		}
		if !present {
			if _, err := tx.Exec("ALTER TABLE image_tasks ADD COLUMN " + column.name + " " + column.definition); err != nil {
				return err
			}
		}
	}
	return nil
}

// ImageVerificationClosure ends the local investigation. The operation's
// remote outcome and its sent checkpoint are independent of this decision.
type ImageVerificationClosure struct {
	State    string    `json:"state"`
	Reason   string    `json:"reason"`
	ClosedAt time.Time `json:"closed_at"`
}

// The exact operation was observed active, independently of local quota checks.
// A stop reason alone is never evidence that a write took effect.
func (op imageLoginOperation) remoteActivation() (string, *time.Time, error) {
	if !op.unreportedActiveAt.Valid {
		return "", nil, nil
	}
	if !op.Sent || op.unreportedActiveAt.Int64 <= 0 {
		return "", nil, ErrImageInvalid
	}
	at := time.UnixMilli(op.unreportedActiveAt.Int64).UTC()
	return "applied", &at, nil
}

func (op imageLoginOperation) verificationClosure() (*ImageVerificationClosure, error) {
	if !op.closedAt.Valid && !op.closeReason.Valid {
		return nil, nil
	}
	if !op.Sent || op.closedAt.Int64 <= 0 || (op.closeReason.String != "removal_unconfirmed" && op.closeReason.String != "quota_unreported") {
		return nil, ErrImageInvalid
	}
	return &ImageVerificationClosure{State: "closed_unknown", Reason: op.closeReason.String, ClosedAt: time.UnixMilli(op.closedAt.Int64).UTC()}, nil
}

// Record the closure once, under the same transaction as the stop decision.
// On upgrade, close only matching legacy stops, dated at upgrade time.
func closeImageVerification(ctx context.Context, tx *sql.Tx, taskID, now int64) error {
	query := `UPDATE image_tasks SET verification_closed_at=?,
 verification_close_reason=CASE last_reason WHEN ? THEN 'removal_unconfirmed' ELSE 'quota_unreported' END
 WHERE state='retry_wait' AND sent=1 AND phase='verify' AND next_retry_at IS NULL
 AND verification_closed_at IS NULL AND verification_close_reason IS NULL AND result_json='{}'
 AND enrollment_source='direct_image' AND permanent=0 AND operation_id IS NOT NULL
 AND ((last_reason=? AND desired_state='removed' AND reason='operator_remove' AND automatic=0)
   OR (last_reason=? AND desired_state='active' AND reason='enroll'))
 AND EXISTS (SELECT 1 FROM image_bindings b WHERE b.id=image_tasks.binding_id
 AND b.managed_revision=image_tasks.managed_revision AND b.desired_state=image_tasks.desired_state
 AND b.enrollment_source=image_tasks.enrollment_source AND b.permanent=0 AND b.terminal_blocked=0
 AND (b.desired_state='active' OR (b.accepted_revision=0 AND b.active_revision=0)))`
	args := []any{now, imageRemovalStopped, imageRemovalStopped, imageQuotaStopped}
	if taskID != 0 {
		query += " AND id=?"
		args = append(args, taskID)
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil || taskID == 0 {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrImageConflict
	}
	return err
}

// ImageOperationHistory describes the requested operation without disclosing
// login material or mixing in status from the current binding.
type ImageOperationHistory struct {
	// Recorded separately from local verification and current availability.
	RemoteEffect               string                    `json:"remote_effect,omitempty"`
	UnreportedActiveObservedAt *time.Time                `json:"unreported_active_observed_at,omitempty"`
	VerificationClosure        *ImageVerificationClosure `json:"verification_closure,omitempty"`

	Stopped             bool       `json:"stopped,omitempty"`
	OperationID         string     `json:"operation_id"`
	AccountID           int64      `json:"account_id"`
	ManagedRevision     int64      `json:"managed_revision"`
	TaskState           string     `json:"task_state"`
	TaskPhase           string     `json:"task_phase"`
	TaskReason          *string    `json:"task_reason"`
	OperationOutcome    string     `json:"operation_outcome"`
	OperationReason     *string    `json:"operation_reason"`
	OperationObservedAt *time.Time `json:"operation_observed_at"`
	Superseded          bool       `json:"superseded"`
}

type imageOperationResult struct {
	Stopped            bool       `json:"stopped,omitempty"`
	LoginTaskID        int64      `json:"login_task_id,omitempty"`
	LoginOperationID   string     `json:"login_operation_id,omitempty"`
	Outcome            string     `json:"outcome"`
	Reason             *string    `json:"reason"`
	ObservedAt         *time.Time `json:"observed_at"`
	AcceptedRevision   int64      `json:"accepted_revision"`
	ActiveRevision     int64      `json:"active_revision"`
	CredentialRevision int64      `json:"credential_revision"`
}

func (s *Store) GetImageOperationHistory(ctx context.Context, operationID string) (*ImageOperationHistory, error) {
	if !imageOperationID.MatchString(operationID) {
		return nil, ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return nil, err
	}
	return imageOperationHistory(ctx, tx, cfg, operationID)
}

func imageOperationHistory(ctx context.Context, q imageQuerier, cfg imageConfig, operationID string) (*ImageOperationHistory, error) {
	h := ImageOperationHistory{OperationID: operationID, OperationOutcome: "unknown"}
	var raw string
	var op imageLoginOperation
	err := q.QueryRowContext(ctx, `SELECT b.auth_account_id,t.managed_revision,t.state,t.phase,t.last_reason,t.result_json,
 t.login_progress_json,t.source_auth_version,t.input_credential_revision,t.sent,t.verification_closed_at,t.verification_close_reason,t.unreported_active_observed_at,
 b.managed_revision>t.managed_revision OR t.state IN ('superseded_pending','superseded')
 FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id
 WHERE t.operation_id=? AND b.source_instance=? AND b.target_instance=?`, operationID, cfg.Source, cfg.Target).
		Scan(&h.AccountID, &h.ManagedRevision, &h.TaskState, &h.TaskPhase, &h.TaskReason, &raw,
			&op.Progress, &op.SourceVersion, &op.InputRevision, &op.Sent, &op.closedAt, &op.closeReason, &op.unreportedActiveAt, &h.Superseded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var result imageOperationResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return nil, err
	}
	h.RemoteEffect, h.UnreportedActiveObservedAt, err = op.remoteActivation()
	if err != nil {
		return nil, err
	}
	op.Phase, op.Result, op.State, op.Reason = h.TaskPhase, raw, h.TaskState, h.TaskReason
	h.Stopped, _ = op.stopStatus()
	if h.VerificationClosure, err = op.verificationClosure(); err != nil {
		return nil, err
	}
	switch result.Outcome {
	case "":
	case "applied", "installed", "removed", "paused", "validation_failed", "superseded_unconfirmed":
		h.OperationOutcome, h.OperationReason, h.OperationObservedAt = result.Outcome, result.Reason, result.ObservedAt
	default:
		return nil, ErrImageInvalid
	}
	if h.TaskReason != nil {
		h.TaskReason = imageTaskReason(*h.TaskReason)
	}
	if h.OperationReason != nil {
		h.OperationReason = imageTaskReason(*h.OperationReason)
	}
	return &h, nil
}

const (
	imageRemovalStopped = "removal_unconfirmed_stopped"
	imageQuotaStopped   = "quota_unreported_stopped"
)

func imageTaskReason(reason string) *string {
	switch reason {
	case "":
		return nil
	case imageRemovalStopped, imageQuotaStopped, "removal_unconfirmed",
		"account_busy", "account_missing", "account_unavailable", "account_deleted", "account_deactivated", "deleted_or_deactivated", "auth_page_timeout", "auth_page_timeout_exhausted",
		"binding_conflict", "browser_runtime_permission", "challenge", "cloudflare", "cloudflare_challenge", "credentials_missing", "credentials_changed", "credentials_incomplete", "credentials_rejected",
		"egress_unavailable", "email_verification_required", "identity_mismatch", "incorrect_password", "integration_auth",
		"interrupted", "invalid_client", "invalid_grant", "invalid_mfa", "invalid_otp", "invalid_password", "invalid_payload", "invalid_totp",
		"login_failed", "login_required", "network_error", "official_terminal_unconfirmed", "operation_conflict", "unknown_error", "paid_plan",
		"password_rejected", "payment_required", "pending_validation", "phone_verification_required", "plan_conflict", "plan_missing", "plan_review_completed", "plan_unconfirmed",
		"quota_exhausted", "quota_unknown", "quota_unreported", "reconcile_conflict", "region", "region_blocked", "region_unsupported",
		"source_changed", "stale_revision", "subscription_expired", "supply_paused", "target_instance_mismatch",
		"target_state_regressed", "target_unavailable", "terminal_binding", "timeout", "token_revoked", "unsupported_region",
		"totp_rejected", "verification_code_rejected", "upstream_401", "upstream_403", "upstream_429", "upstream_5xx", "upstream_timeout", "username_already_exists", "workspace_issue", "deactivated_workspace":
		return &reason
	default:
		safeReason := "unknown_error"
		return &safeReason
	}
}

func supersedeImageTasks(ctx context.Context, tx *sql.Tx, bindingID, now int64, includeFailed bool) error {
	_, err := tx.ExecContext(ctx, `UPDATE image_tasks SET
 state=CASE WHEN sent=1 THEN 'superseded_pending' ELSE 'canceled' END,
 payload_cipher=NULL,next_retry_at=CASE WHEN sent=1 THEN ? END,updated_at=?
 WHERE binding_id=? AND (state IN `+imageWorkStates+` OR (? AND state='review_required'))`, now, now, bindingID, includeFailed)
	return err
}

// NextSupersededImageTask returns the oldest due operation for a point read only.
func (s *Store) NextSupersededImageTask(ctx context.Context) (*ImageTask, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil || !cfg.Configured || cfg.InventoryEpochPending {
		return nil, err
	}
	t := ImageTask{InventoryEpoch: cfg.InventoryEpoch}
	err = tx.QueryRowContext(ctx, `SELECT t.id,t.binding_id,b.auth_account_id,t.managed_revision,b.source_instance,
 b.target_instance,t.operation_id,t.desired_state,t.permanent FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id
 WHERE t.state='superseded_pending' AND t.sent=1 AND t.phase IN ('apply','verify')
 AND b.source_instance=? AND b.target_instance=? AND t.next_retry_at<=?
 ORDER BY t.next_retry_at,t.id LIMIT 1`, cfg.Source, cfg.Target, time.Now().UnixMilli()).
		Scan(&t.ID, &t.BindingID, &t.AccountID, &t.ManagedRevision, &t.SourceInstance, &t.TargetInstance, &t.OperationID, &t.DesiredState, &t.Permanent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &t, err
}

func (s *Store) ReconcileSupersededImageTask(ctx context.Context, task ImageTask, row *ImageRemoteAccount, next time.Time, epoch ...string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	if !cfg.Configured || task.SourceInstance != cfg.Source || task.TargetInstance != cfg.Target {
		return ErrImageStale
	}
	actualEpoch := responseEpoch(epoch)
	if row != nil {
		if len(epoch) > 0 && actualEpoch != row.InventoryEpoch {
			return ErrImageInventoryProtocol
		}
		actualEpoch = row.InventoryEpoch
	}
	if err = cfg.checkInventoryResponse(actualEpoch, &task); err != nil {
		return err
	}
	b, err := imageBindingFor(ctx, tx, cfg, task.AccountID)
	if err != nil {
		return err
	}
	if b.ID != task.BindingID {
		return ErrImageStale
	}
	created, err := imageSupersededTaskCreated(ctx, tx, task)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	result := imageOperationResult{}
	if row != nil {
		if row.SourceInstance != cfg.Source || row.AccountID != task.AccountID || row.ActiveRevision < 0 ||
			row.ActiveRevision > row.AcceptedRevision || row.CredentialRevision < 0 {
			return ErrImageInvalid
		}
		checked := *row
		if err = checked.mergeInventoryRow(b.Remote); err != nil {
			return err
		}
		row = &checked
		if row.AcceptedRevision >= task.ManagedRevision {
			// Require a known local sent operation, even when a higher revision
			// only serves as evidence that an earlier write can no longer land.
			var known bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM image_tasks WHERE binding_id=? AND operation_id=?
 AND managed_revision=? AND desired_state=? AND permanent=? AND sent=1 AND phase IN ('apply','verify'))`,
				b.ID, row.OperationID, row.AcceptedRevision, row.DesiredState, row.Permanent).Scan(&known); err != nil {
				return err
			}
			// Require the newer removal's terminal receipt before archiving the old removal.
			awaitingRemoval := task.DesiredState == "removed" && row.DesiredState == "removed" &&
				imageReceiptResult(b, *row, created, now).Outcome != "removed"
			if known && row.AcceptedRevision > task.ManagedRevision && !awaitingRemoval {
				outcome := "superseded_unconfirmed"
				// An accepted replacement can coexist with the previously
				// installed credentials while its own validation is pending.
				if b.EnrollmentSource != ImageSourceDirect && task.DesiredState == "active" && row.ActiveRevision == task.ManagedRevision &&
					row.DesiredState == "active" && (row.State == "draining" || row.State == "pending_validation" || row.State == "review_required") &&
					row.WorkspaceID != nil && row.PlanType != nil && imageInstalledIdentity(b, *row) {
					outcome = "installed"
				}
				result = imageResult(*row, outcome, nil, now)
			} else if known && row.OperationID == task.OperationID {
				// Exact acceptance can arrive after this task was superseded,
				// before the target has a validation result to archive.
				if task.DesiredState == "active" && (row.WebUserID == nil || strings.TrimSpace(*row.WebUserID) != "" &&
					(b.WebUserID == "" || strings.TrimSpace(*row.WebUserID) == strings.TrimSpace(b.WebUserID))) {
					if err = recordImageLoginAcceptanceTx(ctx, tx, task.ID, now); err != nil {
						return err
					}
				}
				result = imageReceiptResult(b, *row, created, now)
			}
		}
	}
	if result.Outcome != "" {
		if err = archiveSupersededImageResult(ctx, tx, task.ID, task.OperationID, result); err != nil {
			return err
		}
	} else if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET next_retry_at=? WHERE id=? AND operation_id=? AND state='superseded_pending'`,
		next.UnixMilli(), task.ID, task.OperationID); err != nil {
		return err
	}
	return tx.Commit()
}

func imageSupersededTaskCreated(ctx context.Context, tx *sql.Tx, task ImageTask) (int64, error) {
	var created int64
	err := tx.QueryRowContext(ctx, `SELECT created_at FROM image_tasks
 WHERE id=? AND binding_id=? AND operation_id=? AND managed_revision=? AND desired_state=? AND permanent=?
 AND sent=1 AND phase IN ('apply','verify') AND state='superseded_pending'`,
		task.ID, task.BindingID, task.OperationID, task.ManagedRevision, task.DesiredState, task.Permanent).Scan(&created)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrImageStale
	}
	return created, err
}

func imageResult(row ImageRemoteAccount, outcome string, reason *string, observedAt time.Time) imageOperationResult {
	return imageOperationResult{Outcome: outcome, Reason: reason, ObservedAt: &observedAt,
		AcceptedRevision: row.AcceptedRevision, ActiveRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision}
}

func imageReceiptResult(binding imageBinding, row ImageRemoteAccount, created int64, now time.Time) imageOperationResult {
	observedAt := now
	if row.DesiredState == "active" && !row.TerminalBlocked && row.State == "review_required" && row.ActiveRevision < row.AcceptedRevision {
		reason := "plan_unconfirmed"
		if ob := row.Observation; ob != nil && ob.ManagedRevision == row.AcceptedRevision && ob.CredentialRevision == row.CredentialRevision {
			reason = ob.Code
			observedAt = imageObservationTime(ob.CheckedAt, created, now)
		}
		return imageResult(row, "validation_failed", imageTaskReason(reason), observedAt)
	}
	if row.ActiveRevision != row.AcceptedRevision {
		return imageOperationResult{}
	}
	invalid := row.State == "reauth_required" && row.WebUserID != nil && row.Observation != nil &&
		row.Observation.ID != "" && row.Observation.ManagedRevision == row.ActiveRevision &&
		row.Observation.CredentialRevision == row.CredentialRevision && imageAuthInvalid(row.Observation, *row.WebUserID)
	switch {
	case row.DesiredState == "active" &&
		(row.State == "ready" || row.State == "quota_wait" || invalid) &&
		imageInstalledIdentity(binding, row):
		if row.CheckedAt != nil {
			observedAt = imageObservationTime(*row.CheckedAt, created, now)
		}
		return imageResult(row, "installed", nil, observedAt)
	case row.DesiredState == "paused" && row.State == "paused":
		return imageResult(row, "paused", nil, now)
	case row.DesiredState == "removed" && row.State == "removed" && (!row.Permanent || row.TerminalBlocked):
		return imageResult(row, "removed", nil, now)
	}
	return imageOperationResult{}
}

func imageInstalledIdentity(binding imageBinding, row ImageRemoteAccount) bool {
	if !imageInstalledProfile(binding, row) {
		return false
	}
	if binding.EnrollmentSource == ImageSourceDirect && (row.QuotaRemaining == nil || row.quotaUnverified()) {
		return false
	}
	return row.QuotaRemaining == nil || *row.QuotaRemaining >= 0 && (row.State != "ready" || *row.QuotaRemaining > 0)
}

func imageInstalledProfile(binding imageBinding, row ImageRemoteAccount) bool {
	if row.TerminalBlocked || row.CredentialRevision <= 0 || row.WebUserID == nil {
		return false
	}
	user := strings.TrimSpace(*row.WebUserID)
	if user == "" || binding.WebUserID != "" && user != strings.TrimSpace(binding.WebUserID) {
		return false
	}
	if row.WorkspaceID != nil {
		workspace := strings.TrimSpace(*row.WorkspaceID)
		if workspace == "" || binding.Remote.WorkspaceID != nil && workspace != strings.TrimSpace(*binding.Remote.WorkspaceID) {
			return false
		}
	}
	if row.PlanType != nil && strings.ToLower(strings.TrimSpace(*row.PlanType)) != "free" {
		return false
	}
	return binding.EnrollmentSource != ImageSourceDirect || row.PlanType != nil && row.WorkspaceID != nil
}

func imageObservationTime(observedAt time.Time, created int64, now time.Time) time.Time {
	if observedAt.Before(time.UnixMilli(created)) || observedAt.After(now) {
		return now
	}
	return observedAt.UTC()
}

func archiveSupersededImageResult(ctx context.Context, tx *sql.Tx, taskID int64, operationID string, result imageOperationResult) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_tasks SET state='superseded',next_retry_at=NULL,updated_at=?,
 result_json=CASE WHEN result_json='{}' THEN ? ELSE result_json END
 WHERE id=? AND operation_id=? AND state='superseded_pending'`, time.Now().UnixMilli(), string(raw), taskID, operationID)
	return err
}

// Finish the write and persist its evidence together. Earlier verification
// closure fields remain part of the original operation's audit history.
func finishUnreportedImageEnrollmentTx(ctx context.Context, tx *sql.Tx, taskID int64, result imageOperationResult, now int64) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE image_tasks SET state='done',phase='verify',result_json=?,
 unreported_active_observed_at=COALESCE(unreported_active_observed_at,?),
 last_reason=NULL,next_retry_at=NULL,payload_cipher=NULL,updated_at=?
 WHERE id=? AND sent=1 AND desired_state='active' AND reason='enroll' AND state IN `+imageWorkStates+` AND result_json='{}'`,
		string(raw), result.ObservedAt.UnixMilli(), now, taskID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrImageStale
	}
	return nil
}

func recordImageReceiptResult(ctx context.Context, tx *sql.Tx, taskID int64, result imageOperationResult) error {
	if result.Outcome == "" {
		return nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_tasks SET result_json=?
 WHERE id=? AND state IN `+imageWorkStates+` AND result_json='{}'`, string(raw), taskID)
	return err
}
