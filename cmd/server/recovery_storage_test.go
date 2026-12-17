package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type recoveryTestSQLiteError int

func (e recoveryTestSQLiteError) Error() string { return "test SQLite error" }
func (e recoveryTestSQLiteError) Code() int     { return int(e) }

func TestRecoveryVersionReadErrors(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, recoveryTestSQLiteError(5), recoveryTestSQLiteError(262), recoveryTestSQLiteError(9)} {
		err := recoveryVersionError(cause)
		var read *recoveryStorageReadError
		if !errors.As(err, &read) || !errors.Is(err, cause) || !temporaryStorageRead(err) {
			t.Fatalf("temporary read lost its cause: %v", err)
		}
	}
	for _, tc := range []struct {
		cause error
		code  string
	}{
		{store.ErrAccountRecoveryVersionChanged, "version_changed"},
		{store.ErrSub2PlanIneligible, store.RecoveryPlanUnconfirmed},
		{store.ErrAccountOfficialUnavailable, "account_unavailable"},
		{store.ErrAccountNotFound, "account_missing"},
	} {
		var failure *recoveryOperationError
		if !errors.As(recoveryVersionError(tc.cause), &failure) || failure.Code != tc.code || !failure.RequiresAction {
			t.Fatalf("wrong disposition for %v: %+v", tc.cause, failure)
		}
	}
	if temporaryStorageRead(recoveryVersionError(recoveryTestSQLiteError(11))) {
		t.Fatal("database corruption must stop dispatch")
	}
}

func TestRecoveryReadFailurePreservesUnclaimedRound(t *testing.T) {
	f := newRecoveryFixture(t, false)
	ctx := context.Background()
	next := time.Now().UTC().Truncate(time.Millisecond).Add(10 * time.Minute)
	task, err := f.store.RecordAccountRecoveryFailure(ctx, f.task.ID, store.RecoveryFailure{
		State: store.RecoveryUnknown, Stage: store.RecoveryValidating, Code: "interrupted", RetryAction: "relogin", NextRetryAt: &next,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.service.recordRecoveryFailure(task, task.FailureStage, recoveryVersionError(context.DeadlineExceeded))
	got, err := f.store.GetAccountRecoveryTaskByID(ctx, task.ID)
	if err != nil || got.ErrorCode != task.ErrorCode || got.RetryCount != task.RetryCount || got.NextRetryAt == nil || !got.NextRetryAt.Equal(next) || f.service.paused.Load() {
		t.Fatalf("unclaimed task changed: %+v err=%v", got, err)
	}
	f.service.recordRecoveryFailure(task, task.FailureStage, recoveryVersionError(recoveryTestSQLiteError(11)))
	if !f.service.paused.Load() {
		t.Fatal("persistent storage failure did not stop dispatch")
	}
}

func TestRecoveryReadFailureFencesClaimedRound(t *testing.T) {
	f := newRecoveryFixture(t, false)
	ctx := context.Background()
	task, err := f.store.ClaimAccountRecoveryTask(ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, err = f.store.UpdateAccountRecoveryTask(ctx, task.ID, store.RecoveryApplyingCredentials, "")
	if err != nil {
		t.Fatal(err)
	}
	f.service.recordRecoveryFailure(task, task.State, recoveryVersionError(context.DeadlineExceeded))
	got, err := f.store.GetAccountRecoveryTaskByID(ctx, task.ID)
	if err != nil || got.ErrorCode != "storage_read_deferred" || got.FailureStage != task.State || got.NextRetryAt != nil || !got.RequiresAction || f.service.paused.Load() {
		t.Fatalf("claimed checkpoint not preserved: %+v err=%v", got, err)
	}
}
