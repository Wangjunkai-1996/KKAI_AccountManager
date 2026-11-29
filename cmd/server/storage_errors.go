package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// Only fixed classifications/numeric SQLite codes may reach logs; arbitrary
// database error strings can include credentials or SQL parameter values.
func storageErrorCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline_exceeded"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var sqliteError interface{ Code() int }
	if errors.As(err, &sqliteError) {
		return fmt.Sprintf("sqlite_%d", sqliteError.Code()&255)
	}
	return "storage_error"
}

func temporaryStorageRead(err error) bool {
	switch storageErrorCode(err) {
	case "deadline_exceeded", "canceled", "sqlite_5", "sqlite_6":
		return true
	}
	return false
}

// Only local, read-only queries may be wrapped. The cause is retained for error
// classification and a fixed message is safe to return to a caller.
type recoveryStorageReadError struct{ cause error }

func (e *recoveryStorageReadError) Error() string { return "恢复任务本地状态读取失败" }
func (e *recoveryStorageReadError) Unwrap() error { return e.cause }

func workspaceFenceReadError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
	}
	return &recoveryStorageReadError{err}
}

func recoveryVersionError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrAccountRecoveryVersionChanged):
		return &recoveryOperationError{Code: "version_changed", RequiresAction: true}
	case errors.Is(err, store.ErrAccountRecoveryNotFound):
		return err
	case errors.Is(err, store.ErrAccountNotFound):
		return &recoveryOperationError{Code: "account_missing", RequiresAction: true}
	case errors.Is(err, store.ErrAccountOfficialUnavailable):
		return &recoveryOperationError{Code: "account_unavailable", RequiresAction: true}
	case errors.Is(err, store.ErrSub2PlanIneligible), errors.Is(err, store.ErrAccountDiscarded):
		return classifyRecoveryError(err)
	default:
		return &recoveryStorageReadError{err}
	}
}

// Call only for read operations or a claim that never started a transaction.
// Retrying a failed checkpoint/commit could replay an uncertain remote write.
func retryStorageRead(ctx context.Context, err error) bool {
	if temporaryStorageRead(err) {
		if ctx.Err() == nil {
			log.Printf("任务队列暂时繁忙：稍后自动重试 code=%s", storageErrorCode(err))
		}
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		return true
	}
	return false
}
