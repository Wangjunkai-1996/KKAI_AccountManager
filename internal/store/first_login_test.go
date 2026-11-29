package store

import (
	"context"
	"errors"
	"sync"
	"testing"
)

func TestFirstLoginContinuationOwnsBudgetAndLock(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	credentials := Credentials{Email: "first@example.test", Password: "fixture"}
	account, first, err := s.BeginAttempt(ctx, credentials)
	if err != nil || !first.NewAccount || first.ContinueFirstLogin == nil {
		t.Fatalf("initial: %+v %v", first, err)
	}
	defer first.Release()
	if _, err := first.ContinueFirstLogin(ctx); err == nil {
		t.Fatal("continued before first successful Free")
	}
	attempt := first
	for round := 0; round < 3; round++ {
		if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{AccessToken: "at", RefreshToken: "rt", PlanType: "free"}, nil); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		var next Attempt
		successes := 0
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a, e := first.ContinueFirstLogin(ctx)
				mu.Lock()
				defer mu.Unlock()
				if e == nil {
					successes++
					next = a
				}
			}()
		}
		wg.Wait()
		if successes != 1 || next.AccountID != account.ID {
			t.Fatalf("parallel continuation success=%d attempt=%+v", successes, next)
		}
		if _, _, err := s.BeginAttempt(ctx, credentials); !errors.Is(err, ErrAccountBusy) {
			t.Fatalf("lost lock: %v", err)
		}
		attempt = next
	}
	if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{AccessToken: "at", RefreshToken: "rt", PlanType: "free"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := first.ContinueFirstLogin(ctx); err == nil {
		t.Fatal("more than three additional attempts")
	}
	first.Release()
	if _, err := first.ContinueFirstLogin(ctx); err == nil {
		t.Fatal("released owner can continue")
	}
	_, later, err := s.BeginAttempt(ctx, credentials)
	if err != nil {
		t.Fatal(err)
	}
	defer later.Release()
	if later.NewAccount || later.ContinueFirstLogin != nil {
		t.Fatal("historical request regained budget")
	}
}

func TestFirstLoginContinuationStopsOnTerminal(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	account, first, err := s.BeginAttempt(ctx, Credentials{Email: "terminal@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	if err := s.FinishAttempt(ctx, first.ID, true, &Result{AccessToken: "at", RefreshToken: "rt", PlanType: "free"}, nil); err != nil {
		t.Fatal(err)
	}
	next, err := first.ContinueFirstLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, next.ID, false, nil, &Failure{Code: "account_deactivated", AccountStatus: "deactivated", Message: "official rejection"}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.ContinueFirstLogin(ctx); err == nil {
		t.Fatal("continued terminal account")
	}
	next.Release()
	lease, err := s.AcquireAccountRecovery(ctx, account.ID)
	if err != nil {
		t.Fatalf("terminal cleanup cannot acquire lock: %v", err)
	}
	lease.Release()
	if _, _, err := s.GetOAuthResultByID(ctx, account.ID); err == nil {
		t.Fatal("terminal credentials retained")
	}
}
