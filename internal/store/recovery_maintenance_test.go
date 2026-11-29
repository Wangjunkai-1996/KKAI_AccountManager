package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestRecoveryMaintenanceRotatesEligibleLatestTasks(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_, err := s.db.ExecContext(ctx, `
		WITH RECURSIVE ids(id) AS (VALUES (1) UNION ALL SELECT id+1 FROM ids WHERE id<106)
		INSERT INTO accounts(id,email,password_cipher,created_at,updated_at)
		SELECT id,printf('maintenance-%d@example.test',id),X'',1,1 FROM ids;
		INSERT INTO account_recovery_tasks(id,account_id,sub2_account_id,destination_key,state,purpose,error_code,created_at,updated_at)
		SELECT id,id,id,'fixture','failed',
			CASE WHEN id IN (1,105,106) THEN 'delivery' ELSE 'recovery' END,
			CASE WHEN id=2 THEN 'workspace_review_pending' ELSE '' END,1,1 FROM accounts;
		INSERT INTO account_recovery_tasks(id,account_id,sub2_account_id,destination_key,state,purpose,created_at,updated_at)
		VALUES (107,1,1,'fixture','completed','recovery',2,2),(108,105,105,'fixture','failed','recovery',2,2);`)
	if err != nil {
		t.Fatal(err)
	}
	read := func(after int64, automatic bool) []int64 {
		t.Helper()
		tasks, err := s.ListRecoveryMaintenanceTasks(ctx, "fixture", after, automatic)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, task := range tasks {
			ids = append(ids, task.ID)
		}
		return ids
	}
	var want []int64
	for id := int64(3); id <= 104; id++ {
		want = append(want, id)
	}
	want = append(want, 106, 108)
	first := read(0, true)
	if !slices.Equal(first, want[:100]) {
		t.Fatalf("first page = %v, want %v", first, want[:100])
	}
	wantNext := slices.Concat(want[100:], want[:96])
	if second := read(first[len(first)-1], true); !slices.Equal(second, wantNext) {
		t.Fatalf("rotated page = %v, want %v", second, wantNext)
	}
	if onlyDelivery := read(0, false); !slices.Equal(onlyDelivery, []int64{106}) {
		t.Fatalf("automatic disabled: got %v, want only latest delivery 106", onlyDelivery)
	}
}

func TestRecoveryDueWindowRotatesUnchangedDeadlines(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_, err := s.db.ExecContext(ctx, `
		WITH RECURSIVE ids(id) AS (VALUES (1) UNION ALL SELECT id+1 FROM ids WHERE id<104)
		INSERT INTO accounts(id,email,password_cipher,created_at,updated_at)
		SELECT id,printf('window-%d@example.test',id),X'',1,1 FROM ids;
		INSERT INTO account_recovery_tasks(id,account_id,sub2_account_id,destination_key,state,retry_action,next_retry_at,created_at,updated_at)
		SELECT id,id,id,'fixture','failed','resume',CASE WHEN id%2=0 THEN 10 ELSE 20 END,1,1 FROM accounts;`)
	if err != nil {
		t.Fatal(err)
	}
	var want []int64
	for id := int64(2); id <= 104; id += 2 {
		want = append(want, id)
	}
	for id := int64(1); id <= 103; id += 2 {
		want = append(want, id)
	}
	now := time.UnixMilli(30)
	read := func(afterTime, afterID int64, expected []int64) AccountRecoveryTask {
		t.Helper()
		page, err := s.ListDueRecoveryWindow(ctx, now, 100, "fixture", true, afterTime, afterID)
		if err != nil || len(page) != len(expected) {
			t.Fatalf("window after (%d,%d): rows=%d err=%v", afterTime, afterID, len(page), err)
		}
		for i, task := range page {
			wantTime := int64(20)
			if expected[i]%2 == 0 {
				wantTime = 10
			}
			if task.ID != expected[i] || task.NextRetryAt == nil || task.NextRetryAt.UnixMilli() != wantTime {
				t.Fatalf("row %d: got ID %d deadline %v, want ID %d deadline %d", i, task.ID, task.NextRetryAt, expected[i], wantTime)
			}
		}
		return page[len(page)-1]
	}
	last := read(0, 0, want[:100])
	read(last.NextRetryAt.UnixMilli(), last.ID, slices.Concat(want[100:], want[:96]))
}

func TestRecoveryRetryDeferredBeforeTransaction(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	id := checkTestAccount(t, s, "deferred-before-begin")
	task, _, err := s.CreateOrGetAccountRecoveryTask(ctx, id, 0, 42, true)
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(-time.Minute)
	before, err := s.RecordAccountRecoveryFailure(ctx, task.ID, RecoveryFailure{
		State: RecoveryFailed, Stage: RecoveryValidating, Code: "timeout", RetryAction: "relogin", NextRetryAt: &due,
	})
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.RetryDueAccountRecoveryTask(canceled, before, true); !errors.Is(err, ErrQueueDeferred) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation before transaction, got %v", err)
	}
	after, err := s.GetAccountRecoveryTaskByID(ctx, task.ID)
	if err != nil || before.State != after.State || before.RetryAction != after.RetryAction ||
		before.RetryCount != after.RetryCount || !before.UpdatedAt.Equal(after.UpdatedAt) ||
		after.NextRetryAt == nil || !before.NextRetryAt.Equal(*after.NextRetryAt) {
		t.Fatalf("canceled retry changed task: %+v, %v", after, err)
	}
}
