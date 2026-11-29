package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func planWorkerFixture(t *testing.T) (*planConfirmationService, store.Account, store.PlanConfirmationWork) {
	t.Helper()
	dir := t.TempDir()
	history, err := store.Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = history.Close() })
	ctx := context.Background()
	account, err := history.UpsertCredentials(ctx, store.Credentials{Email: "owned@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := history.StartAttempt(ctx, account.Email)
	if err != nil {
		t.Fatal(err)
	}
	if err = history.FinishAttempt(ctx, attempt.ID, true, &store.Result{PlanType: "team", AccessToken: "fixture-old", RefreshToken: "fixture-rt", ChatGPTAccountID: "old-workspace"}, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	batch, _, err := history.CreatePlanConfirmation(ctx, "worker-fixture", []int64{account.ID})
	if err != nil {
		t.Fatal(err)
	}
	work, err := history.ClaimPlanConfirmation(ctx, false)
	if err != nil || work == nil || work.BatchID != batch.ID {
		t.Fatalf("claim=%+v err=%v", work, err)
	}
	recovery := newSub2RecoveryService(history, nil, nil)
	s := newPlanConfirmationService(history, recovery)
	t.Cleanup(s.Stop)
	t.Cleanup(recovery.Stop)
	return s, account, *work
}

func TestPlanConfirmationWorkerLocalOutcomes(t *testing.T) {
	for _, plan := range []string{"free", "plus", ""} {
		t.Run(plan, func(t *testing.T) {
			s, account, work := planWorkerFixture(t)
			calls := 0
			expiry := time.Now().Add(time.Hour).Unix()
			s.recovery.loginWithProxies = func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.LoginResult, error) {
				calls++
				if !login.IsSingleAttempt(ctx) || email != account.Email || password != "fixture" {
					t.Fatal("wrong saved identity or attempt mode")
				}
				return &login.LoginResult{Email: email, PlanType: plan, AccessToken: "fixture-new", RefreshToken: "fixture-new-rt", ChatGPTAccountID: "personal-workspace", AccessTokenExpiresAt: &expiry}, nil
			}
			s.execute(work)
			batch, err := s.store.GetPlanConfirmation(context.Background(), work.BatchID)
			expected := "plan_unconfirmed"
			if plan == "free" {
				expected = "free"
			}
			if plan == "plus" {
				expected = "paid"
			}
			if err != nil || batch.State != "completed" || batch.Counts.Finished != 1 || batch.Items[0].Outcome == nil || *batch.Items[0].Outcome != expected || calls != 1 || s.paused.Load() {
				t.Fatalf("batch=%+v calls=%d paused=%v err=%v", batch, calls, s.paused.Load(), err)
			}
			rows, err := s.store.ListFreeAccounts(context.Background(), store.FreeAccountFilter{})
			if err != nil {
				t.Fatal(err)
			}
			if (rows.Counts.Available == 1) != (plan == "free") {
				t.Fatalf("available=%d plan=%q", rows.Counts.Available, plan)
			}
			imports, err := s.store.ListSub2ImportsForRemoteID(context.Background(), "", 901)
			if err != nil || len(imports) != 0 {
				t.Fatalf("local result created remote intent: %+v %v", imports, err)
			}
			if len(loginSlots) != 0 {
				t.Fatal("global login slot leaked")
			}
		})
	}
}

func TestPlanConfirmationWorkerStopKeepsInflightSuccess(t *testing.T) {
	s, account, work := planWorkerFixture(t)
	s.recovery.loginWithProxies = func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.LoginResult, error) {
		stopped, err := s.store.StopPlanConfirmation(ctx, work.BatchID)
		if err != nil || stopped.State != "stopping" {
			t.Fatalf("stop=%+v %v", stopped, err)
		}
		s.cancel() // A successful response racing shutdown must still be committed.
		return &login.LoginResult{Email: account.Email, PlanType: "free", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil
	}
	s.execute(work)
	batch, err := s.store.GetPlanConfirmation(context.Background(), work.BatchID)
	if err != nil || batch.State != "stopped" || batch.Counts.Free != 1 || batch.Counts.Canceled != 0 || s.paused.Load() {
		t.Fatalf("batch=%+v paused=%v err=%v", batch, s.paused.Load(), err)
	}
}

func TestPlanConfirmationWorkerFailureBoundaries(t *testing.T) {
	for _, scenario := range []string{"retry", "identity", "workspace", "busy", "superseded", "stopped"} {
		t.Run(scenario, func(t *testing.T) {
			s, account, work := planWorkerFixture(t)
			s.recovery.loginWithProxies = func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.LoginResult, error) {
				switch scenario {
				case "retry":
					return nil, &recoveryOperationError{Code: "network_error"}
				case "workspace":
					return nil, &recoveryOperationError{Code: "payment_required", RequiresAction: true}
				case "identity":
					return &login.LoginResult{Email: "different@example.test", PlanType: "free", AccessToken: "a", RefreshToken: "r"}, nil
				default:
					t.Fatal("OAuth must not run")
					return nil, nil
				}
			}
			if scenario == "busy" {
				lease, err := s.store.AcquireAccountRecovery(context.Background(), account.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
			}
			if scenario == "superseded" {
				attempt, err := s.store.StartAttempt(context.Background(), account.Email)
				if err != nil {
					t.Fatal(err)
				}
				if err = s.store.FinishAttempt(context.Background(), attempt.ID, true, &store.Result{PlanType: "plus", AccessToken: "new", RefreshToken: "new"}, nil); err != nil {
					t.Fatal(err)
				}
				attempt.Release()
			}
			if scenario == "stopped" {
				if _, err := s.store.StopPlanConfirmation(context.Background(), work.BatchID); err != nil {
					t.Fatal(err)
				}
			}
			s.execute(work)
			batch, err := s.store.GetPlanConfirmation(context.Background(), work.BatchID)
			if err != nil {
				t.Fatal(err)
			}
			expected := store.PlanRequiresAction
			switch scenario {
			case "retry", "busy":
				expected = store.PlanRetryWait
			case "superseded":
				expected = store.PlanSuperseded
			case "stopped":
				expected = store.PlanCanceled
			}
			if batch.Items[0].State != expected || s.paused.Load() {
				t.Fatalf("item=%+v paused=%v", batch.Items[0], s.paused.Load())
			}
			if scenario == "identity" {
				latest, err := s.store.GetAccountByID(context.Background(), account.ID)
				if err != nil || latest.CredentialVersion != work.SourceVersion {
					t.Fatal("identity mismatch overwrote stored credentials")
				}
			}
		})
	}
}

func TestPlanConfirmationWorkerAutomaticPause(t *testing.T) {
	s, _, work := planWorkerFixture(t)
	// A claimed automatic task must reread the persisted switch before OAuth.
	work.Trigger = "workspace"
	if err := s.store.SetAutoRecoveryEnabled(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	s.recovery.loginWithProxies = func(context.Context, string, string, string, string, string) (*login.LoginResult, error) {
		t.Fatal("paused automatic task logged in")
		return nil, nil
	}
	s.execute(work)
	batch, err := s.store.GetPlanConfirmation(context.Background(), work.BatchID)
	if err != nil || batch.State != "active" || batch.Items[0].State != store.PlanRetryWait || batch.Items[0].RetryCount != 0 {
		t.Fatalf("batch=%+v err=%v", batch, err)
	}
}

// A 401 remains owned by the existing recovery task; the new Free read model
// consumes its committed result without queuing a second confirmation login.
func TestWorkspaceAvailabilityExisting401RecoveryArchivesFree(t *testing.T) {
	f := newRecoveryFixture(t, true)
	expiry := time.Now().Add(time.Hour).Unix()
	f.service.loginWithProxies = func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.LoginResult, error) {
		f.loginCalls++
		return &login.LoginResult{Email: email, PlanType: "free", ChatGPTAccountID: "personal", AccessToken: "fixture-free", RefreshToken: "fixture-free-rt", AccessTokenExpiresAt: &expiry}, nil
	}
	f.service.process(f.task)
	list, err := f.store.ListFreeAccounts(context.Background(), store.FreeAccountFilter{})
	if err != nil || list.Counts.Available != 1 || len(list.Rows) != 1 || list.Rows[0].AccountID != f.account.ID {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	if f.loginCalls != 1 || f.applyCalls != 0 || f.schedule {
		t.Fatalf("login=%d apply=%d scheduled=%v", f.loginCalls, f.applyCalls, f.schedule)
	}
	if err = f.store.EnqueueWorkspaceConfirmations(context.Background()); err != nil {
		t.Fatal(err)
	}
	batches, err := f.store.ListActivePlanConfirmations(context.Background())
	if err != nil || len(batches) != 0 {
		t.Fatalf("401 duplicated local confirmation: %+v %v", batches, err)
	}
}

func TestPlanConfirmationWorkerRetryBudgetAndPausedReceipts(t *testing.T) {
	for retry := 0; retry < 3; retry++ {
		state, reason, next := confirmationFailure(&recoveryOperationError{Code: "auth_page_timeout"}, retry)
		if retry < 2 && (state != store.PlanRetryWait || next == nil || next.Before(time.Now().Add(4*time.Minute))) {
			t.Fatalf("retry %d state=%s reason=%s next=%v", retry, state, reason, next)
		}
		if retry == 2 && (state != store.PlanRequiresAction || reason != "auth_page_timeout_exhausted" || next != nil) {
			t.Fatalf("budget not bounded: %s %s %v", state, reason, next)
		}
	}
	s, account, work := planWorkerFixture(t)
	s.paused.Store(true)
	for _, tc := range []struct {
		key    string
		status int
	}{{"worker-fixture", 200}, {"new-while-paused", 503}} {
		request := httptest.NewRequest(http.MethodPost, "/api/plan-confirmations", strings.NewReader(fmt.Sprintf(`{"request_key":%q,"account_ids":[%d]}`, tc.key, account.ID)))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		s.handleCollection(response, request)
		if response.Code != tc.status {
			t.Fatalf("request=%s status=%d body=%s", tc.key, response.Code, response.Body.String())
		}
	}
	if _, err := s.store.StopPlanConfirmation(context.Background(), work.BatchID); err != nil {
		t.Fatal(err)
	}
	s.workError(work, store.ErrPlanConfirmationStale)
	// A stale callback must not change the independently recorded queue pause.
	if !s.paused.Load() {
		t.Fatal("stale callback unexpectedly resumed storage")
	}
}
