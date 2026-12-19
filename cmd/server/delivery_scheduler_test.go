package main

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// These fixtures reference a missing local binding. A successful scheduling
// turn ends at that diagnostic, before it can contact even the fake Sub2.
func schedulerTask(t *testing.T, f *recoveryFixture, name string) store.AccountDelivery {
	t.Helper()
	ctx := context.Background()
	accountID := schedulerAccount(t, f, name)
	result, err := f.db.Exec(`INSERT INTO account_deliveries
		(account_id, credential_version, destination_key, state, original_binding_id, created_at, updated_at)
		VALUES(?, 1, 'fixture', 'queued', 1, 1, 1)`, accountID)
	if err != nil {
		t.Fatal(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	task, err := f.store.GetAccountDelivery(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestDeliverySchedulerGateCancellation(t *testing.T) {
	var gate deliveryGate
	if !gate.TryLock() {
		t.Fatal("could not hold the gate")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if gate.LockContext(ctx) || ctx.Err() != context.DeadlineExceeded {
		t.Fatal("a blocked waiter must remain blocked until cancellation")
	}
	if gate.TryLock() {
		t.Fatal("the canceled waiter released another holder's gate")
	}
	gate.Unlock()
	if gate.LockContext(ctx) {
		t.Fatal("a canceled context acquired a free gate")
	}
	if !gate.TryLock() {
		t.Fatal("the gate is no longer usable")
	}
	gate.Unlock()
}

func TestDeliverySchedulerStartupWakeAndFallback(t *testing.T) {
	x := newFirstDeliveryFixture(t)
	f, importer := x.f, x.delivery.importer
	ctx := context.Background()
	startup := schedulerTask(t, f, "startup")
	wake := schedulerTask(t, f, "wake")
	fallback := schedulerTask(t, f, "fallback")
	// The first busy claim lets us observe the initial scan finishing. Busy
	// rows yield the turn, so progress alone cannot wake the next scan.
	for _, task := range []store.AccountDelivery{startup, wake, fallback} {
		lease, err := f.store.AcquireAccountRecovery(ctx, task.AccountID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Release)
	}
	t.Cleanup(importer.Stop)
	setDue := func(id int64, due int64) {
		t.Helper()
		if _, err := f.db.Exec("UPDATE account_deliveries SET next_retry_at=? WHERE id=?", due, id); err != nil {
			t.Fatal(err)
		}
	}
	later := time.Now().Add(time.Hour).UnixMilli()
	setDue(wake.ID, later)
	setDue(fallback.ID, later)
	waitForBusy := func(name string, id int64, deadline time.Time) time.Time {
		t.Helper()
		for time.Now().Before(deadline) {
			task, err := f.store.GetAccountDelivery(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if task.AccountBusyCount > 0 && task.FirstClaimedAt != nil {
				return *task.FirstClaimedAt
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("%s did not claim task %d in time", name, id)
		return time.Time{}
	}
	started := time.Now()
	importer.Start()
	beforeTick := started.Add(1500 * time.Millisecond)
	waitForBusy("startup", startup.ID, beforeTick)
	setDue(wake.ID, 1)
	importer.notifyDelivery()
	waitForBusy("notified", wake.ID, beforeTick)
	// Wait until the notified drain has released its reservations and scanned
	// to the end. Otherwise it can legitimately find the next row even if
	// that row was made due without a notification.
	waitingForTick := false
	for time.Now().Before(beforeTick) {
		if importer.workerMu.TryLock() {
			waitingForTick = len(importer.deliverySlots) == 0 && len(importer.deliveryWake) == 0 && importer.scheduler.ceiling[0] == 0
			if waitingForTick {
				setDue(fallback.ID, 1)
			}
			importer.workerMu.Unlock()
			if waitingForTick {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !waitingForTick {
		t.Fatal("the notified drain did not finish before the fallback tick")
	}
	claimed := waitForBusy("fallback", fallback.ID, started.Add(3800*time.Millisecond))
	if claimed.Sub(started) < 1800*time.Millisecond {
		t.Fatalf("unnotified work ran before the fallback tick: %v", claimed.Sub(started))
	}
}

func TestDeliverySchedulerClaimFailureStopsPage(t *testing.T) {
	x := newFirstDeliveryFixture(t)
	f := x.f
	first := schedulerTask(t, f, "first")
	second := schedulerTask(t, f, "second")
	_, err := f.db.Exec(fmt.Sprintf(`CREATE TRIGGER fail_scheduler_claim BEFORE UPDATE OF first_claimed_at ON account_deliveries
		WHEN OLD.id=%d BEGIN SELECT RAISE(ABORT,'fixture claim rejected'); END`, first.ID))
	if err != nil {
		t.Fatal(err)
	}
	if x.delivery.importer.nextDeliveryWork(context.Background(), x.delivery.process) || !f.service.paused.Load() {
		t.Fatal("a failed claim must pause dispatch without reporting progress")
	}
	current, err := f.store.GetAccountDelivery(context.Background(), second.ID)
	if err != nil || current.FirstClaimedAt != nil || current.State != "queued" {
		t.Fatalf("second task was affected by the failed claim: %+v err=%v", current, err)
	}
}

func TestDeliverySchedulerBusyAccountGetsAnotherTurn(t *testing.T) {
	x := newFirstDeliveryFixture(t)
	f := x.f
	ctx := context.Background()
	old := schedulerTask(t, f, "old-busy")
	for i := 0; i < 3; i++ {
		schedulerTask(t, f, fmt.Sprintf("initial-%d", i))
	}
	lease, err := f.store.AcquireAccountRecovery(ctx, old.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	progress := x.delivery.importer.nextDeliveryWork(ctx, x.delivery.process)
	lease.Release()
	current, err := f.store.GetAccountDelivery(ctx, old.ID)
	if err != nil || !progress || current.State != "queued" || current.AccountBusyCount != 1 {
		t.Fatalf("did not skip the busy head and dispatch the following task: %+v progress=%t err=%v", current, progress, err)
	}
	// Make the recorded busy delay due without sleeping. Keep a newer ID
	// waiting on every turn; the initial ceiling allows only two older peers
	// before the already-released account must be revisited.
	if _, err := f.db.Exec("UPDATE account_deliveries SET next_retry_at=1 WHERE id=?", old.ID); err != nil {
		t.Fatal(err)
	}
	for turn := 1; turn <= 3; turn++ {
		schedulerTask(t, f, fmt.Sprintf("arriving-%d", turn))
		if !x.delivery.importer.nextDeliveryWork(ctx, x.delivery.process) {
			t.Fatalf("no progress on turn %d", turn)
		}
	}
	current, err = f.store.GetAccountDelivery(ctx, old.ID)
	if err != nil || current.State != "requires_action" || current.ErrorCode != "binding_not_found" {
		t.Fatalf("new arrivals starved the old account: %+v err=%v", current, err)
	}
}

func schedulerLegacyRow(t *testing.T, f *recoveryFixture, accountID int64, state string) {
	t.Helper()
	op := fmt.Sprintf("fixture-scheduler-%d", accountID)
	_, err := f.db.Exec(`INSERT INTO sub2_imports
		(destination_key,account_id,credential_version,operation_id,idempotency_key,payload_cipher,state,sub2_account_id,created_at,updated_at)
		VALUES ('fixture',?,1,?,?,X'',?,CASE WHEN ?='cleanup_pending' THEN 901 ELSE NULL END,1,1)`,
		accountID, op, op, state, state)
	if err != nil {
		t.Fatal(err)
	}
}

func schedulerAccount(t *testing.T, f *recoveryFixture, name string) int64 {
	t.Helper()
	a, err := f.store.UpsertCredentials(context.Background(), store.Credentials{Email: name + "@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

func TestDeliverySchedulerRotatesThreeBacklogs(t *testing.T) {
	x := newFirstDeliveryFixture(t)
	f, importer := x.f, x.delivery.importer
	importer.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected remote request during a locally blocked turn: %s %s", r.Method, r.URL.Path)
		return nil, fmt.Errorf("HTTP disabled")
	})
	// Three rows per class keep every queue runnable throughout two rounds.
	// Legacy imports have no current paid-plan evidence. Cleanup has no
	// current retirement evidence. Both workers must persist a local outcome.
	for i := 0; i < 3; i++ {
		schedulerTask(t, f, fmt.Sprintf("delivery-%d", i))
		schedulerLegacyRow(t, f, schedulerAccount(t, f, fmt.Sprintf("legacy-%d", i)), "queued")
		schedulerLegacyRow(t, f, schedulerAccount(t, f, fmt.Sprintf("cleanup-%d", i)), "cleanup_pending")
	}
	for turn, want := range [][3]int{{1, 0, 0}, {1, 1, 0}, {1, 1, 1}, {2, 1, 1}, {2, 2, 1}, {2, 2, 2}} {
		if turn == 3 {
			// A class that returned a local error waits for one fallback tick.
			time.Sleep(2 * time.Second)
		}
		if !importer.nextDeliveryWork(context.Background(), x.delivery.process) {
			t.Fatalf("turn %d did not dispatch any work", turn+1)
		}
		if !importer.workerMu.TryLock() {
			t.Fatalf("turn %d retained the shared gate", turn+1)
		}
		importer.workerMu.Unlock()
		var got [3]int
		if err := f.db.QueryRow(`SELECT
			(SELECT count(*) FROM account_deliveries WHERE first_claimed_at>0),
			(SELECT count(*) FROM sub2_imports WHERE state='failed' AND updated_at>1),
			(SELECT count(*) FROM sub2_imports WHERE state='cleanup_pending' AND updated_at>1)`).Scan(&got[0], &got[1], &got[2]); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("turn %d: durable work counts %v, want %v", turn+1, got, want)
		}
	}
}

func TestDeliverySchedulerSkipsFullBusyPage(t *testing.T) {
	x := newFirstDeliveryFixture(t)
	f, importer := x.f, x.delivery.importer
	ctx := context.Background()
	for i := 0; i < 33; i++ {
		task := schedulerTask(t, f, fmt.Sprintf("busy-page-%d", i))
		lease, err := f.store.AcquireAccountRecovery(ctx, task.AccountID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Release)
	}
	last := schedulerTask(t, f, "page-two-ready")
	if importer.nextDeliveryWork(ctx, x.delivery.process) {
		t.Fatal("a full page of busy rows was reported as a completed turn")
	}
	if !importer.nextDeliveryWork(ctx, x.delivery.process) {
		t.Fatal("the second scan did not reach the ready row on the next page")
	}
	var busy int
	if err := f.db.QueryRow("SELECT count(*) FROM account_deliveries WHERE account_busy_count=1 AND state='queued'").Scan(&busy); err != nil {
		t.Fatal(err)
	}
	current, err := f.store.GetAccountDelivery(ctx, last.ID)
	if err != nil || current.FirstClaimedAt == nil || current.ErrorCode != "binding_not_found" || busy != 33 {
		t.Fatalf("skipped busy rows=%d, ready task=%+v err=%v", busy, current, err)
	}
}

func TestDeliverySchedulerPauseAndLegacyExclusion(t *testing.T) {
	x := newFirstDeliveryFixture(t)
	f, importer := x.f, x.delivery.importer
	ctx := context.Background()
	modern := schedulerTask(t, f, "modern")
	schedulerLegacyRow(t, f, modern.AccountID, "queued")
	standalone := schedulerAccount(t, f, "legacy-only")
	schedulerLegacyRow(t, f, standalone, "queued")
	f.service.paused.Store(true)
	importer.scheduler.next = 1
	if importer.nextDeliveryWork(ctx, x.delivery.process) {
		t.Fatal("a paused scheduler dispatched a delivery or legacy import")
	}
	current, err := f.store.GetAccountDelivery(ctx, modern.ID)
	if err != nil || current.FirstClaimedAt != nil {
		t.Fatalf("paused delivery claimed: %+v %v", current, err)
	}
	f.service.paused.Store(false)
	if !importer.nextDeliveryWork(ctx, x.delivery.process) {
		t.Fatal("standalone legacy work did not resume")
	}
	for id, want := range map[int64]string{modern.AccountID: "queued", standalone: "failed"} {
		row, err := f.store.GetSub2Import(ctx, "fixture", id)
		if err != nil || row.State != want {
			t.Fatalf("legacy row for account %d: state=%s, want %s, err=%v", id, row.State, want, err)
		}
	}
}
