package main

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
	"modernc.org/sqlite"
)

// Register before opening SQLite, then hold the Store's real single connection.
// The fixture and all 44 queued accounts live in t.TempDir; HTTP is forbidden.
func recoveryStorageBlocker(t *testing.T) func(*recoveryFixture) func() {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	name := fmt.Sprintf("queue_timeout_%d", time.Now().UnixNano())
	if err := sqlite.RegisterScalarFunction(name, 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		enteredOnce.Do(func() { close(entered) })
		<-release
		return int64(0), nil
	}); err != nil {
		t.Fatal(err)
	}
	return func(f *recoveryFixture) func() {
		t.Helper()
		binding, err := f.store.GetSub2Import(context.Background(), "fixture", f.account.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.Exec(`CREATE TRIGGER block_storage BEFORE UPDATE ON sub2_imports BEGIN SELECT ` + name + `(); END`); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- f.store.UpdateSub2Import(context.Background(), binding.ID, "imported", true, 901, "") }()
		unblock := func() {
			releaseOnce.Do(func() {
				close(release)
				if err := <-done; err != nil {
					t.Error(err)
				}
			})
		}
		t.Cleanup(unblock)
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("fixture did not acquire the database connection")
		}
		return unblock
	}
}

func TestQueueStorageTimeoutResumesBacklog(t *testing.T) {
	for _, boundary := range []string{"failure_read", "checkpoint"} {
		t.Run(boundary, func(t *testing.T) {
			block := recoveryStorageBlocker(t)
			f := newRecoveryFixture(t, false)
			f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(*http.Request) (*http.Response, error) {
				t.Error("synthetic backlog must not issue HTTP")
				return nil, fmt.Errorf("HTTP disabled")
			})
			if _, err := f.db.Exec(`
WITH RECURSIVE n(v) AS (SELECT 1 UNION ALL SELECT v+1 FROM n WHERE v<44)
INSERT INTO accounts(email,password_cipher,status,sub2_policy,created_at,updated_at)
 SELECT 'timeout-backlog-'||v||'@example.test',X'','deactivated','official_unavailable',1,1 FROM n;
INSERT INTO account_recovery_tasks(account_id,sub2_account_id,destination_key,state,created_at,updated_at)
 SELECT id,id,'fixture','queued',1,1 FROM accounts WHERE email LIKE 'timeout-backlog-%';`); err != nil {
				t.Fatal(err)
			}
			// Model a fresh preflight, without an inherited remote-write stage.
			if _, err := f.db.Exec(`UPDATE account_recovery_tasks SET failure_stage='' WHERE id=?`, f.task.ID); err != nil {
				t.Fatal(err)
			}
			task, err := f.store.ClaimAccountRecoveryTask(context.Background(), f.task.ID)
			if err != nil {
				t.Fatal(err)
			}
			unblock := block(f)
			done := make(chan bool, 1)
			go func() {
				if boundary == "checkpoint" {
					done <- f.service.setState(task.ID, store.RecoveryFailed, "synthetic checkpoint")
				} else {
					f.service.recordRecoveryFailure(task, task.State, &recoveryStorageReadError{recoveryTestSQLiteError(9)})
					done <- true
				}
			}()
			// Exceed the real five-second persistence/read deadline, then release.
			time.Sleep(6 * time.Second)
			unblock()
			select {
			case ok := <-done:
				if !ok || f.service.paused.Load() {
					t.Fatalf("temporary %s timeout latched global pause", boundary)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("checkpoint did not recover when the connection returned")
			}
			current, err := f.store.GetAccountRecoveryTaskByID(context.Background(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if boundary == "failure_read" && (current.ErrorCode != "storage_read_deferred" || current.NextRetryAt == nil || current.RequiresAction || current.RetryCount != task.RetryCount+1) {
				t.Fatalf("read failure lost its retry checkpoint: %+v", current)
			}
			if boundary == "checkpoint" && current.State != store.RecoveryFailed {
				t.Fatalf("state checkpoint was not saved: %s", current.State)
			}
			next := 0
			for i := 0; i < 44; i++ {
				if !f.service.processNextWork(&next) {
					t.Fatalf("backlog stopped at synthetic task %d", i+1)
				}
			}
			var remaining int
			if err := f.db.QueryRow(`SELECT COUNT(*) FROM account_recovery_tasks WHERE state='queued'`).Scan(&remaining); err != nil || remaining != 0 {
				t.Fatalf("backlog still queued=%d err=%v", remaining, err)
			}
			t.Logf("%s: exceeded 5s deadline; resumed without restart; 44/44 synthetic tasks processed", boundary)
		})
	}
}

func TestQueueStorageTimeoutDeliveryRead(t *testing.T) {
	block := recoveryStorageBlocker(t)
	f, delivery, _ := newDeliveryFixture(t)
	task := schedulerTask(t, f, "timeout-read")
	// Only the synthetic missing-binding task is due.
	if _, err := f.db.Exec(`UPDATE account_deliveries SET next_retry_at=? WHERE id<>?`, time.Now().Add(time.Hour).UnixMilli(), task.ID); err != nil {
		t.Fatal(err)
	}
	unblock := block(f)
	parent := delivery.ctx
	ctx, cancel := context.WithTimeout(parent, 20*time.Millisecond)
	delivery.ctx = ctx
	delivery.runOnce()
	cancel()
	delivery.ctx = parent
	unblock()
	if f.service.paused.Load() {
		t.Fatal("delivery read timeout permanently paused the shared worker")
	}
	delivery.runOnce()
	current, err := f.store.GetAccountDelivery(context.Background(), task.ID)
	if err != nil || current.ErrorCode != "binding_not_found" || len(f.methods) != 0 {
		t.Fatalf("next turn did not reach local diagnostic: %+v err=%v calls=%v", current, err, f.methods)
	}
}

func TestQueueStorageTimeoutKeepsUncertainWriteFence(t *testing.T) {
	f := newRecoveryFixture(t, false)
	for _, cause := range []error{context.DeadlineExceeded, recoveryTestSQLiteError(9), recoveryTestSQLiteError(11)} {
		calls := 0
		err := f.service.persistRecoveryState(func(context.Context) error { calls++; return cause })
		if !errors.Is(err, cause) || calls != 1 {
			t.Fatalf("uncertain write was retried: calls=%d err=%v", calls, err)
		}
		f.service.paused.Store(false)
		f.service.pauseRecovery(f.task.ID, err)
		if !f.service.paused.Load() {
			t.Fatal("uncertain write lost the storage fence")
		}
	}
	// Shutdown cancels retry backoff immediately and never latches a new pause
	// for a checkpoint that did not acquire a connection.
	f.service.cancel()
	err := f.service.persistRecoveryState(func(context.Context) error {
		return errors.Join(store.ErrStorageNotStarted, context.DeadlineExceeded)
	})
	f.service.paused.Store(false)
	f.service.pauseRecovery(f.task.ID, err)
	if f.service.paused.Load() {
		t.Fatal("unstarted checkpoint on shutdown latched a pause")
	}
}
