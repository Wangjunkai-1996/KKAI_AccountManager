package store

import (
	"context"
	"database/sql"
	"errors"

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
	var storedEmail string
	err = tx.QueryRowContext(ctx, `SELECT a.email FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id
 JOIN accounts a ON a.id=b.auth_account_id WHERE t.id=? AND b.auth_account_id=? AND t.source_auth_version=?
 AND b.source_auth_version=t.source_auth_version AND t.desired_state='active' AND t.attempts>0`,
		task.ID, task.AccountID, task.SourceVersion).Scan(&storedEmail)
	if errors.Is(err, sql.ErrNoRows) || err == nil && normalizeEmail(storedEmail) != normalizeEmail(email) {
		return ErrImageStale
	}
	if err != nil {
		return err
	}
	event := LifecycleEvent{Source: "official", Status: status, Code: code, HTTPStatus: httpStatus,
		Reason: "生图网页登录确认个人账号已删除或停用", DedupeKey: "image-login-terminal:" + task.OperationID}
	if err = markOfficialUnavailableTx(ctx, tx, task.AccountID, task.SourceVersion, Sub2Import{}, event); err != nil {
		if errors.Is(err, ErrAccountRecoveryVersionChanged) {
			return ErrImageStale
		}
		return err
	}
	return tx.Commit()
}
