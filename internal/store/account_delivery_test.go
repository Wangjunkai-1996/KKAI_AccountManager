package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func deliveryTestLogin(t *testing.T, s *Store, email string) AccountDelivery {
	t.Helper()
	_, attempt, err := s.BeginAttempt(context.Background(), Credentials{Email: email, Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	delivery, err := s.FinishAttemptAndQueueDelivery(context.Background(), attempt.ID, &Result{PlanType: "plus", AccessToken: "fixture-at", RefreshToken: "fixture-rt", ChatGPTAccountID: "fixture-workspace"}, "fixture-destination")
	if err != nil {
		t.Fatal(err)
	}
	return delivery
}

func TestAccountDeliveryCheckpointReturnsCommittedState(t *testing.T) {
	s, _ := testStore(t)
	delivery := deliveryTestLogin(t, s, "delivery-checkpoint@example.test")
	checkpoint := cancelAfterCheckpointCommit(t, s)
	updated, err := s.UpdateAccountDeliveryForOperation(checkpoint, delivery, "checking", "", "", nil, 0)
	stored, readErr := s.GetAccountDelivery(context.Background(), delivery.ID)
	if checkpoint.Err() != context.Canceled || err != nil || readErr != nil || updated.State != "checking" || stored.State != "checking" {
		t.Fatalf("checkpoint = %v, update = %s (%v), stored = %s (%v)", checkpoint.Err(), updated.State, err, stored.State, readErr)
	}
}

func TestRetireLifecycleDeliveriesBeforeRestart(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	queued := deliveryTestLogin(t, s, "queued@example.test")
	orphan := deliveryTestLogin(t, s, "orphan@example.test")
	done := deliveryTestLogin(t, s, "done@example.test")
	pending := deliveryTestLogin(t, s, "pending@example.test")
	passed := deliveryTestLogin(t, s, "passed@example.test")
	normal := deliveryTestLogin(t, s, "normal@example.test")
	exec(`UPDATE account_deliveries SET original_binding_id=42,allow_create=0 WHERE id!=?`, normal.ID)
	// Restore the old on-disk schema, including its lack of a protocol column.
	exec("ALTER TABLE account_deliveries DROP COLUMN bound_handoff_state")
	newTask := func(d AccountDelivery, purpose, state string, deliveryID int64) int64 {
		t.Helper()
		res, err := s.db.Exec(`INSERT INTO account_recovery_tasks(account_id,sub2_account_id,purpose,delivery_id,destination_key,state,result_credential_attempt_id,created_at,updated_at)
 VALUES(?,42,?,?,?,?,?,100,101)`, d.AccountID, purpose, deliveryID, d.DestinationKey, state, d.CredentialVersion)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	inFlight := newTask(orphan, "delivery", RecoveryApplyingCredentials, orphan.ID)
	exec(`INSERT INTO account_credential_repairs(account_id,recovery_task_id,state,updated_at) VALUES(?,?,'recovery_queued',101)`, orphan.AccountID, inFlight)
	parent := newTask(done, "delivery", RecoveryCompleted, done.ID)
	child := newTask(done, "recovery", RecoveryCompleted, 0)
	grandchild := newTask(done, "recovery", RecoveryQueued, 0)
	standalone := newTask(done, "recovery", RecoveryFailed, 0)
	completed := newTask(pending, "delivery", RecoveryCompleted, pending.ID)
	verified := newTask(passed, "delivery", RecoveryCompleted, passed.ID)
	exec(`UPDATE account_deliveries SET state='verifying',recovery_task_id=? WHERE id=?`, parent, done.ID)
	exec(`INSERT INTO account_recovery_rechecks(task_id,state,recovery_task_id,next_check_at,completed_at,updated_at) VALUES
 (?,'recovery_queued',?,NULL,101,101),(?,'recovery_queued',?,NULL,101,101),(?,'checking',0,101,101,101),(?,'passed',0,NULL,101,101)`,
		parent, child, child, grandchild, completed, verified)

	dbPath, keyPath := filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key")
	exec(`CREATE TRIGGER fail_retirement BEFORE UPDATE OF state ON account_recovery_rechecks
 WHEN NEW.state='canceled' BEGIN SELECT RAISE(ABORT,'retirement interrupted'); END`)
	if unexpectedlyOpened, err := Open(dbPath, keyPath); err == nil {
		unexpectedlyOpened.Close()
		t.Fatal("opened database with partially retired queues")
	}
	if task, err := s.GetAccountRecoveryTaskByID(ctx, inFlight); err != nil || task.State != RecoveryApplyingCredentials {
		t.Fatalf("retirement was not atomic: state=%s err=%v", task.State, err)
	}
	exec("DROP TRIGGER fail_retirement")
	reopen := func() {
		t.Helper()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		var err error
		s, err = Open(dbPath, keyPath)
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen()
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	for _, want := range []struct {
		id, taskID int64
		state      string
	}{
		{queued.ID, 0, "canceled"}, {orphan.ID, inFlight, "canceled"}, {done.ID, parent, "completed"},
		{pending.ID, completed, "completed"}, {passed.ID, verified, "completed"}, {normal.ID, 0, "queued"},
	} {
		d, err := s.GetAccountDelivery(ctx, want.id)
		if err != nil || d.State != want.state || d.RecoveryTaskID != want.taskID || d.NextRetryAt != nil {
			t.Fatalf("delivery %d state=%s task=%d err=%v", want.id, d.State, d.RecoveryTaskID, err)
		}
	}
	for id, state := range map[int64]string{parent: "recovery_queued", child: "canceled", completed: "canceled", verified: "passed"} {
		var got string
		var noDeadline bool
		if err := s.db.QueryRow(`SELECT state,next_check_at IS NULL FROM account_recovery_rechecks WHERE task_id=?`, id).Scan(&got, &noDeadline); err != nil || got != state || !noDeadline {
			t.Fatalf("recheck %d state=%s noDeadline=%v err=%v", id, got, noDeadline, err)
		}
	}
	for id, state := range map[int64]string{inFlight: RecoveryCanceled, parent: RecoveryCompleted, child: RecoveryCompleted, grandchild: RecoveryCanceled, standalone: RecoveryFailed} {
		task, err := s.GetAccountRecoveryTaskByID(ctx, id)
		if err != nil || task.State != state || task.NextRetryAt != nil || id == inFlight && !strings.Contains(task.LastError, "远端写入结果未确认") {
			t.Fatalf("recovery %d state=%s err=%v", id, task.State, err)
		}
	}
	if repair, err := s.GetCredentialRepair(ctx, orphan.AccountID); err != nil || repair.State != "canceled" {
		t.Fatalf("repair state=%s err=%v", repair.State, err)
	}
	if _, err := s.QueueAccountDelivery(ctx, queued.AccountID, queued.DestinationKey, DefaultDeliveryOptions()); !errors.Is(err, ErrAccountDeliverySettled) {
		t.Fatalf("retired update-only intent reopened without a binding: %v", err)
	}
	if _, err := s.RetryAccountRecoveryTask(ctx, inFlight, false); !errors.Is(err, ErrAccountRecoveryNotResumable) {
		t.Fatalf("retired recovery retry: %v", err)
	}
	if resumed, err := s.RetryAccountRecoveryRecheck(ctx, completed, pending.DestinationKey); err != nil || resumed {
		t.Fatalf("retired recheck resumed=%v err=%v", resumed, err)
	}
	// A new explicit delivery uses the same binding snapshot shape. Only the
	// earlier protocol is retired, even after a second real database open.
	if _, err := s.LinkSub2Account(ctx, queued.DestinationKey, queued.AccountID, 42, "linked-fixture"); err != nil {
		t.Fatal(err)
	}
	fresh := deliveryTestLogin(t, s, "queued@example.test")
	reopen()
	if got, err := s.GetAccountDelivery(ctx, fresh.ID); err != nil || got.State != "queued" || got.OriginalBindingID == 0 {
		t.Fatalf("new bound delivery lost after restart: id=%d state=%s err=%v", got.ID, got.State, err)
	}
}

func TestAccountDeliveryRejectsUnknownAndDowngradedFree(t *testing.T) {
	for _, test := range []struct {
		name   string
		plan   string
		policy string
	}{
		{name: "unknown", policy: Sub2PolicyUnknown},
		{name: "downgraded_free", plan: "free", policy: Sub2PolicyFreeLocal},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			email := test.name + "@example.test"
			if _, err := s.UpsertCredentials(ctx, Credentials{Email: email, Password: "fixture-password"}); err != nil {
				t.Fatal(err)
			}
			if test.plan == "free" {
				checkTestLogin(t, s, email)
			}
			account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: email, Password: "fixture-password"})
			if err != nil {
				t.Fatal(err)
			}
			defer attempt.Release()
			result := &Result{PlanType: test.plan, AccessToken: "local-at", RefreshToken: "local-rt"}
			delivery, err := s.FinishAttemptAndQueueDelivery(ctx, attempt.ID, result, "fixture")
			if err != nil || delivery.ID != 0 || delivery.State != "canceled" {
				t.Fatalf("expected local-only login, got delivery %+v, err=%v", delivery, err)
			}
			_, saved, err := s.GetOAuthResultByID(ctx, account.ID)
			if err != nil || saved.PlanType != test.plan || saved.RefreshToken != result.RefreshToken {
				t.Fatalf("local login result was not saved: %v", err)
			}
			current, err := s.GetAccountByID(ctx, account.ID)
			if err != nil || current.Sub2Policy != test.policy {
				t.Fatalf("policy=%q, want %q, err=%v", current.Sub2Policy, test.policy, err)
			}
			attempt.Release()
			if _, err := s.QueueAccountDelivery(ctx, account.ID, "fixture", DefaultDeliveryOptions()); !errors.Is(err, ErrSub2PlanIneligible) {
				t.Fatalf("explicit delivery should reject ineligible plan: %v", err)
			}
			tasks, err := s.ListLatestAccountDeliveries(ctx, "fixture")
			if err != nil || len(tasks) != 0 {
				t.Fatalf("expected no durable delivery, got %d, err=%v", len(tasks), err)
			}
		})
	}
}

func TestAccountDeliveryLoginAndIntentCommitAtomically(t *testing.T) {
	s, _ := testStore(t)
	if err := s.migrateAccountDeliveries(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "delivery-atomic@example.test", Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	if _, err := s.db.Exec(`CREATE TRIGGER reject_delivery BEFORE INSERT ON account_deliveries BEGIN SELECT RAISE(ABORT,'delivery storage unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	result := &Result{PlanType: "plus", AccessToken: "atomic-at", RefreshToken: "atomic-rt"}
	if _, err := s.FinishAttemptAndQueueDelivery(ctx, attempt.ID, result, "test-destination"); err == nil {
		t.Fatal("delivery insertion error ignored")
	}
	if version, err := s.GetAccountCredentialVersion(ctx, account.ID); err != nil || version != 0 {
		t.Fatalf("OAuth success partially committed: version=%d err=%v", version, err)
	}
	if _, _, err := s.GetOAuthResultByID(ctx, account.ID); !errors.Is(err, ErrOAuthCredentialsMissing) {
		t.Fatalf("OAuth tokens partially committed: %v", err)
	}
	if _, err := s.db.Exec(`DROP TRIGGER reject_delivery`); err != nil {
		t.Fatal(err)
	}
	delivery, err := s.FinishAttemptAndQueueDelivery(ctx, attempt.ID, result, "test-destination")
	if err != nil || delivery.State != "queued" || delivery.CredentialVersion != attempt.ID || delivery.AccountID != account.ID {
		t.Fatalf("delivery=%+v err=%v", delivery, err)
	}
	if _, err := s.FinishAttemptAndQueueDelivery(ctx, attempt.ID, &Result{AccessToken: "replayed-at", RefreshToken: "replayed-rt"}, "test-destination"); err == nil {
		t.Fatal("successful attempt replay accepted")
	}
	_, saved, err := s.GetOAuthResultByID(ctx, account.ID)
	if err != nil || saved.AccessToken != "atomic-at" {
		t.Fatalf("attempt replay changed credentials: %v", err)
	}
	payload, err := json.Marshal(delivery)
	if err != nil || strings.Contains(string(payload), "test-destination") || strings.Contains(string(payload), "credential_version") || strings.Contains(string(payload), "atomic-at") {
		t.Fatalf("delivery JSON leaked private data: %s err=%v", payload, err)
	}
}

func TestAccountDeliveryQueriesStayWithinDestination(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "delivery-destinations@example.test", Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "plus", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	a, err := s.QueueAccountDelivery(ctx, account.ID, "destination-a", DefaultDeliveryOptions())
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.QueueAccountDelivery(ctx, account.ID, "destination-b", DefaultDeliveryOptions())
	if err != nil {
		t.Fatal(err)
	}
	if a.ID >= b.ID {
		t.Fatalf("fixture destinations were not ordered: a=%d b=%d", a.ID, b.ID)
	}
	due := time.Now().Add(time.Minute).Truncate(time.Millisecond)
	if _, err := s.UpdateAccountDelivery(ctx, a.ID, "retry_wait", "暂时失败", "", &due, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAccountDelivery(ctx, b.ID, "requires_action", "需要核对", "核对目标", nil, 0); err != nil {
		t.Fatal(err)
	}
	latest, err := s.ListLatestAccountDeliveries(ctx, "destination-a")
	if err != nil || len(latest) != 1 || latest[0].ID != a.ID {
		t.Fatalf("destination-a latest=%+v err=%v", latest, err)
	}
	latest, err = s.ListLatestAccountDeliveries(ctx, "destination-b")
	if err != nil || len(latest) != 1 || latest[0].ID != b.ID {
		t.Fatalf("destination-b latest=%+v err=%v", latest, err)
	}
	latest, err = s.ListLatestAccountDeliveries(ctx)
	if err != nil || len(latest) != 1 || latest[0].ID != b.ID {
		t.Fatalf("unfiltered latest compatibility=%+v err=%v", latest, err)
	}
	dueA, err := s.ListDueAccountDeliveries(ctx, due, 10, "destination-a")
	if err != nil || len(dueA) != 1 || dueA[0].ID != a.ID {
		t.Fatalf("destination-a due=%+v err=%v", dueA, err)
	}
	dueB, err := s.ListDueAccountDeliveries(ctx, due, 10, "destination-b")
	if err != nil || len(dueB) != 0 {
		t.Fatalf("destination-b manual task selected=%+v err=%v", dueB, err)
	}
	window, err := s.ListDueAccountDeliveriesAfter(ctx, due, "destination-a", 0, b.ID, 10)
	if err != nil || len(window) != 1 || window[0].ID != a.ID {
		t.Fatalf("a newer task in destination-b hid destination-a from the cursor: %+v, %v", window, err)
	}
	if err := s.WakeAccountDeliveryForIntent(ctx, a); err != nil {
		t.Fatal(err)
	}
	a, err = s.GetAccountDelivery(ctx, a.ID)
	if err != nil || a.State != "queued" || a.NextRetryAt != nil {
		t.Fatalf("destination-a was not woken: %+v err=%v", a, err)
	}
	b, err = s.GetAccountDelivery(ctx, b.ID)
	if err != nil || b.State != "requires_action" {
		t.Fatalf("destination-b was changed by destination-a wake: %+v err=%v", b, err)
	}
}

func TestDeliveryCursorDoesNotClaimIntentSupersededAboveCeiling(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	older := deliveryTestLogin(t, s, "delivery-ceiling@example.test")
	attempt, err := s.StartAttempt(ctx, "delivery-ceiling@example.test")
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	newer, err := s.FinishAttemptAndQueueDelivery(ctx, attempt.ID, &Result{
		PlanType: "plus", AccessToken: "fixture-at-new", RefreshToken: "fixture-rt-new",
	}, older.DestinationKey, older.Options)
	if err != nil || newer.ID <= older.ID {
		t.Fatalf("could not queue replacement: id=%d err=%v", newer.ID, err)
	}
	// Legacy rows can still appear queued despite a newer intent.
	if _, err := s.db.ExecContext(ctx, "UPDATE account_deliveries SET state='queued',manual_action='' WHERE id=?", older.ID); err != nil {
		t.Fatal(err)
	}
	window, err := s.ListDueAccountDeliveriesAfter(ctx, time.Now(), older.DestinationKey, 0, older.ID, 10)
	if err != nil || len(window) != 0 {
		t.Fatalf("superseded intent escaped the cursor guard: %+v, %v", window, err)
	}
}

func TestNewLoginDoesNotCancelAnotherDestinationDelivery(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "delivery-login-destinations@example.test", Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	if _, err := s.FinishAttemptAndQueueDelivery(ctx, attempt.ID, &Result{PlanType: "plus", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, "destination-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueueAccountDelivery(ctx, account.ID, "destination-b", DefaultDeliveryOptions()); err != nil {
		t.Fatal(err)
	}
	_, nextAttempt, err := s.BeginAttempt(ctx, Credentials{Email: "delivery-login-destinations@example.test", Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	defer nextAttempt.Release()
	if _, err := s.FinishAttemptAndQueueDelivery(ctx, nextAttempt.ID, &Result{PlanType: "plus", AccessToken: "next-at", RefreshToken: "next-rt"}, "destination-a"); err != nil {
		t.Fatal(err)
	}
	deliveries, err := s.ListLatestAccountDeliveries(ctx, "destination-b")
	if err != nil || len(deliveries) != 1 || deliveries[0].State != "queued" {
		t.Fatalf("destination-b delivery was canceled by destination-a login: %+v err=%v", deliveries, err)
	}
}

func TestAccountDeliveryLatestRetryAndRestart(t *testing.T) {
	s, dir := testStore(t)
	if err := s.migrateAccountDeliveries(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first := deliveryTestLogin(t, s, "delivery-latest@example.test")
	latest := deliveryTestLogin(t, s, "delivery-latest@example.test")
	prior, err := s.GetAccountDelivery(ctx, first.ID)
	if err != nil || prior.State != "canceled" || prior.NextRetryAt != nil || prior.RequiresAction {
		t.Fatalf("old delivery not superseded=%+v err=%v", prior, err)
	}
	if _, err := s.UpdateAccountDelivery(ctx, first.ID, "checking", "", "", nil, 0); !errors.Is(err, ErrAccountDeliverySettled) {
		t.Fatalf("canceled delivery revived: %v", err)
	}
	due := time.Now().Add(time.Minute).Truncate(time.Millisecond)
	latest, err = s.UpdateAccountDelivery(ctx, latest.ID, "retry_wait", "网络暂不可用", "", &due, 0)
	if err != nil || latest.RetryCount != 1 || latest.NextRetryAt == nil || !latest.NextRetryAt.Equal(due) {
		t.Fatalf("retry deadline=%+v err=%v", latest, err)
	}
	if deliveries, err := s.ListDueAccountDeliveries(ctx, due.Add(-time.Millisecond), 10); err != nil || len(deliveries) != 0 {
		t.Fatalf("early due deliveries=%+v err=%v", deliveries, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if deliveries, err := s.ListDueAccountDeliveries(ctx, due, 10); err != nil || len(deliveries) != 1 || deliveries[0].ID != latest.ID || deliveries[0].RetryCount != 1 {
		t.Fatalf("restart lost queued delivery=%+v err=%v", deliveries, err)
	}
	latest, err = s.UpdateAccountDelivery(ctx, latest.ID, "requires_action", "绑定需核对", "核对 Sub2 账号", nil, 0)
	if err != nil || !latest.RequiresAction || latest.NextRetryAt != nil || latest.RetryCount != 1 {
		t.Fatalf("manual delivery=%+v err=%v", latest, err)
	}
	if deliveries, err := s.ListDueAccountDeliveries(ctx, due.Add(time.Hour), 10); err != nil || len(deliveries) != 0 {
		t.Fatalf("manual delivery selected=%+v err=%v", deliveries, err)
	}
	if deliveries, err := s.ListLatestAccountDeliveries(ctx); err != nil || len(deliveries) != 1 || deliveries[0].ID != latest.ID || !deliveries[0].RequiresAction {
		t.Fatalf("latest reminder not aggregated=%+v err=%v", deliveries, err)
	}
	if err := s.DeleteAccountByID(ctx, latest.AccountID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetAccountDelivery(ctx, latest.ID); !errors.Is(err, ErrAccountDeliveryNotFound) {
		t.Fatalf("delivery not deleted with account: %v", err)
	}
}

func TestAccountDeliveryHandoffSurvivesNewLoginAndRejectsWrongTask(t *testing.T) {
	s, _ := testStore(t)
	if err := s.migrateAccountDeliveries(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	delivery := deliveryTestLogin(t, s, "delivery-seeded@example.test")
	other := deliveryTestLogin(t, s, "delivery-other@example.test")
	task, _, err := s.CreateAccountDeliveryRecoveryTask(ctx, delivery.ID, delivery.AccountID, 42, delivery.CredentialVersion, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAccountDelivery(ctx, other.ID, "verifying", "", "", nil, task.ID); err == nil {
		t.Fatal("another account's delivery task accepted")
	}
	delivery, err = s.UpdateAccountDelivery(ctx, delivery.ID, "verifying", "正在验证", "", nil, task.ID)
	if err != nil || delivery.RecoveryTaskID != task.ID {
		t.Fatalf("handoff=%+v err=%v", delivery, err)
	}
	if deliveries, err := s.ListDueAccountDeliveries(ctx, time.Now(), 10); err != nil || len(deliveries) != 1 || deliveries[0].ID != other.ID {
		t.Fatalf("handed off delivery queued again=%+v err=%v", deliveries, err)
	}
	_ = deliveryTestLogin(t, s, "delivery-seeded@example.test")
	delivery, err = s.GetAccountDelivery(ctx, delivery.ID)
	if err != nil || delivery.State != "verifying" || delivery.RecoveryTaskID != task.ID {
		t.Fatalf("new login rewrote handoff=%+v err=%v", delivery, err)
	}
	if err := s.ValidateAccountRecoveryVersion(ctx, task.ID); !errors.Is(err, ErrAccountRecoveryVersionChanged) {
		t.Fatalf("handoff can overwrite newer login: %v", err)
	}
	delivery, err = s.UpdateAccountDelivery(ctx, delivery.ID, "canceled", "凭据已更新", "", nil, 0)
	if err != nil || delivery.RecoveryTaskID != task.ID || delivery.RequiresAction {
		t.Fatalf("handoff reference lost=%+v err=%v", delivery, err)
	}
}
