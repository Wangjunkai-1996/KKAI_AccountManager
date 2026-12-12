package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/accountstate"
)

// RetireImageLoginAccount settles the exact live login that observed this
// account's terminal state. Its permanent removal supersedes the login task.
func (s *Store) RetireImageLoginAccount(ctx context.Context, task ImageTask, email, code string, httpStatus int) error {
	status := accountstate.OfficialStatus(code)
	if code == "deleted_or_deactivated" {
		status = code
	}
	if status == "" || task.Phase != "login" || task.DesiredState != "active" || normalizeEmail(email) == "" {
		return ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.checkImageTaskTx(ctx, tx, task, false); err != nil {
		return err
	}
	var storedEmail, source string
	err = tx.QueryRowContext(ctx, `SELECT a.email,t.enrollment_source FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id
 JOIN accounts a ON a.id=b.auth_account_id WHERE t.id=? AND b.auth_account_id=? AND t.source_auth_version=?
 AND b.source_auth_version=t.source_auth_version AND t.enrollment_source=b.enrollment_source
 AND t.desired_state='active' AND t.attempts>0`, task.ID, task.AccountID, task.SourceVersion).Scan(&storedEmail, &source)
	if errors.Is(err, sql.ErrNoRows) || err == nil && normalizeEmail(storedEmail) != normalizeEmail(email) {
		return ErrImageStale
	}
	if err != nil {
		return err
	}
	diagnostic := "deleted_or_deactivated"
	switch status {
	case "deleted":
		diagnostic = "account_deleted"
	case "deactivated":
		diagnostic = "account_deactivated"
	}
	if _, err = tx.ExecContext(ctx, `UPDATE image_tasks SET last_reason=? WHERE id=?`, diagnostic, task.ID); err != nil {
		return err
	}
	event := LifecycleEvent{Source: "official", Status: status, Code: code, HTTPStatus: httpStatus,
		Reason: "生图网页登录确认个人账号已删除或停用", DedupeKey: "image-login-terminal:" + task.OperationID}
	if source == ImageSourceDirect {
		err = markDirectImageLoginUnavailableTx(ctx, tx, task, storedEmail, event)
	} else {
		err = markOfficialUnavailableTx(ctx, tx, task.AccountID, task.SourceVersion, Sub2Import{}, event)
	}
	if err != nil {
		if errors.Is(err, ErrAccountRecoveryVersionChanged) {
			return ErrImageStale
		}
		return err
	}
	evidence, err := imageLoginEvidenceTx(ctx, tx, task)
	if err != nil {
		return err
	}
	evidence.Reason = imageTaskReason(diagnostic)
	if err = recordImageLoginRetirementTx(ctx, tx, task, evidence, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// markDirectImageLoginUnavailableTx is used after the trusted browser path
// verifies terminal evidence on the currently claimed personal login.
func markDirectImageLoginUnavailableTx(ctx context.Context, tx *sql.Tx, task ImageTask, email string, event LifecycleEvent) error {
	var current bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id
 JOIN accounts a ON a.id=b.auth_account_id WHERE t.id=? AND t.enrollment_source='direct_image'
 AND t.input_credential_revision>0 AND t.input_credential_revision=? AND t.input_credential_revision=a.login_credentials_revision
 AND t.source_auth_version=COALESCE((SELECT MAX(id) FROM login_attempts WHERE account_id=a.id AND status='success'),0))`,
		task.ID, task.InputCredentialRevision).Scan(&current)
	if err != nil {
		return err
	}
	if !current {
		return ErrImageStale
	}
	event.AccountID, event.Email = task.AccountID, email
	if err := recordLifecycleEventTx(ctx, tx, event); err != nil {
		return err
	}
	return finalizeOfficialUnavailableTx(ctx, tx, task.AccountID, event.Reason, 0)
}
