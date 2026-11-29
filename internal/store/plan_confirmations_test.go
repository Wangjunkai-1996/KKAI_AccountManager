package store

import (
	"context"
	"errors"
	"testing"
)

func TestPlanConfirmationReceiptOwnershipAndStop(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	makeAccount := func(email string) int64 {
		t.Helper()
		a, err := s.UpsertCredentials(ctx, Credentials{Email: email, Password: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("UPDATE accounts SET plan_type='team' WHERE id=?", a.ID); err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	first := makeAccount("first@example.test")
	second := makeAccount("second@example.test")
	owner, reused, err := s.CreatePlanConfirmation(ctx, "owner", []int64{first, first})
	if err != nil || reused || owner.Counts.Accepted != 1 || owner.Counts.Requested != 1 {
		t.Fatalf("owner=%+v reused=%v err=%v", owner, reused, err)
	}
	overlap, _, err := s.CreatePlanConfirmation(ctx, "overlap", []int64{first, second, 999})
	if err != nil || overlap.Counts.Accepted != 1 || overlap.Counts.AlreadyRunning != 1 || overlap.Counts.Skipped != 1 || overlap.Items[0].OwnerBatchID == nil || *overlap.Items[0].OwnerBatchID != owner.ID {
		t.Fatalf("overlap=%+v err=%v", overlap, err)
	}
	stopped, err := s.StopPlanConfirmation(ctx, overlap.ID)
	if err != nil || stopped.State != "stopped" || stopped.Counts.Canceled != 1 {
		t.Fatalf("stopped=%+v err=%v", stopped, err)
	}
	owned, err := s.GetPlanConfirmation(ctx, owner.ID)
	if err != nil || owned.State != "active" || owned.Items[0].State != "queued" {
		t.Fatalf("owned=%+v err=%v", owned, err)
	}
	replay, reused, err := s.CreatePlanConfirmation(ctx, "overlap", []int64{999, second, first})
	if err != nil || !reused || replay.ID != overlap.ID || replay.State != "stopped" {
		t.Fatalf("replay=%+v reused=%v err=%v", replay, reused, err)
	}
	if _, _, err = s.CreatePlanConfirmation(ctx, "overlap", []int64{first}); !errors.Is(err, ErrPlanConfirmationConflict) {
		t.Fatalf("same-key different-input err=%v", err)
	}
}

func TestPlanConfirmationRestartSupersedesOldSource(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	a, err := s.UpsertCredentials(ctx, Credentials{Email: "stale@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE accounts SET plan_type='plus' WHERE id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	batch, _, err := s.CreatePlanConfirmation(ctx, "restart", []int64{a.ID})
	if err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil || work.SourceVersion != 0 {
		t.Fatalf("work=%v err=%v", work, err)
	}
	if _, err := s.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at,finished_at,plan_type,observation_source) VALUES(?,'success',1,2,'plus','oauth_login')`, a.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.RecoverPlanConfirmations(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetPlanConfirmation(ctx, batch.ID)
	if err != nil || got.Counts.Superseded != 1 || got.State != "completed" {
		t.Fatalf("after restart=%+v err=%v", got, err)
	}
	if err := s.RecoverPlanConfirmations(ctx); err != nil {
		t.Fatal(err)
	}
	replayed, err := s.GetPlanConfirmation(ctx, batch.ID)
	if err != nil || replayed.Counts != got.Counts {
		t.Fatalf("second restart=%+v err=%v", replayed, err)
	}
}

func newStartedPlanFixture(t *testing.T) (*Store, *AccountRecoveryLease, PlanConfirmationWork) {
	t.Helper()
	ctx := context.Background()
	s, _ := testStore(t)
	a, err := s.UpsertCredentials(ctx, Credentials{Email: "review@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE accounts SET plan_type='team' WHERE id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.CreatePlanConfirmation(ctx, "review", []int64{a.ID}); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil {
		t.Fatalf("claim work=%+v err=%v", work, err)
	}
	lease, err := s.AcquireAccountRecovery(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Release)
	attempt, err := s.BeginPlanConfirmation(ctx, lease, *work)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.BeginPlanConfirmation(ctx, lease, *work); !errors.Is(err, ErrPlanConfirmationStale) {
		t.Fatalf("duplicate Begin accepted or wrong error: %v", err)
	}
	work.AttemptID = attempt.ID
	return s, lease, *work
}

func TestPlanConfirmationFinishAtomicityAndStop(t *testing.T) {
	ctx := context.Background()
	s, lease, work := newStartedPlanFixture(t)
	result := &Result{PlanType: "free", AccessToken: "example-at", RefreshToken: "example-rt"}
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER reject_test_settlement BEFORE UPDATE OF state ON plan_confirmation_items
		WHEN NEW.state='completed' BEGIN SELECT RAISE(ABORT,'test settlement rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishPlanConfirmation(ctx, lease, work, result, nil, "", "", nil); err == nil {
		t.Fatal("injected failure did not roll back finish")
	}
	if version, err := s.GetAccountCredentialVersion(ctx, work.AccountID); err != nil || version != work.SourceVersion {
		t.Fatalf("partial successful version=%d err=%v", version, err)
	}
	var attemptStatus string
	if err := s.db.QueryRow("SELECT status FROM login_attempts WHERE id=?", work.AttemptID).Scan(&attemptStatus); err != nil || attemptStatus != "running" {
		t.Fatalf("partial history=%s err=%v", attemptStatus, err)
	}
	if _, err := s.db.Exec("DROP TRIGGER reject_test_settlement"); err != nil {
		t.Fatal(err)
	}
	stopping, err := s.StopPlanConfirmation(ctx, work.BatchID)
	if err != nil || stopping.State != "stopping" {
		t.Fatalf("stop=%+v err=%v", stopping, err)
	}
	if err = s.FinishPlanConfirmation(ctx, lease, work, result, nil, "", "", nil); err != nil {
		t.Fatal(err)
	}
	if err = s.FinishPlanConfirmation(ctx, lease, work, result, nil, "", "", nil); !errors.Is(err, ErrPlanConfirmationStale) {
		t.Fatalf("duplicate result=%v", err)
	}
	batch, err := s.GetPlanConfirmation(ctx, work.BatchID)
	if err != nil || batch.State != "stopped" || batch.Counts.Free != 1 || batch.Counts.Finished != 1 {
		t.Fatalf("after stop=%+v err=%v", batch, err)
	}
	lease.Release()
	if err = s.DeleteAccountByID(ctx, work.AccountID); err != nil {
		t.Fatal(err)
	}
	batch, err = s.GetPlanConfirmation(ctx, work.BatchID)
	if err != nil || batch.Counts.Free != 1 || batch.Items[0].AttemptID != 0 {
		t.Fatalf("deleted account receipt=%+v err=%v", batch, err)
	}
}

func TestPlanConfirmationTerminalAndRestartFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("own official failure", func(t *testing.T) {
		s, lease, work := newStartedPlanFixture(t)
		err := s.FinishPlanConfirmation(ctx, lease, work, nil, &Failure{Code: "account_deleted"}, PlanFailed, "account_terminal", nil)
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.GetAccountByID(ctx, work.AccountID)
		if err != nil || !a.IsOfficialUnavailable() {
			t.Fatalf("account=%+v err=%v", a, err)
		}
		batch, err := s.GetPlanConfirmation(ctx, work.BatchID)
		if err != nil || batch.State != "completed" || batch.Counts.Failed != 1 {
			t.Fatalf("terminal outcome=%+v err=%v", batch, err)
		}
	})
	t.Run("failure already committed", func(t *testing.T) {
		s, _, work := newStartedPlanFixture(t)
		if err := s.FinishAttempt(ctx, work.AttemptID, false, nil, &Failure{Code: "identity_changed", Retryable: false}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecoverPlanConfirmations(ctx); err != nil {
			t.Fatal(err)
		}
		batch, err := s.GetPlanConfirmation(ctx, work.BatchID)
		if err != nil || batch.State != "completed" || batch.Counts.RequiresAction != 1 || batch.Items[0].NextRetryAt != nil || batch.Items[0].ReasonCode == nil || *batch.Items[0].ReasonCode != "identity_changed" {
			t.Fatalf("recovered=%+v err=%v", batch, err)
		}
	})
}
