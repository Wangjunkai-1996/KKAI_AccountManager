package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestFirstFreeLoginBudgetAndDelivery(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		plans                     []string
		existing, deliver         bool
		wantCalls, wantDeliveries int
	}{
		{"paid", []string{"team"}, false, true, 1, 1},
		{"activates", []string{"free", "free", "pro"}, false, true, 3, 1},
		{"local_only", []string{"free", "team"}, false, false, 2, 0},
		{"four_free", []string{"free", "free", "free", "free"}, false, true, 4, 0},
		{"unknown", []string{"free", "unknown"}, false, true, 2, 0},
		{"historical", []string{"free"}, true, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := newTestHistory(t)
			oldImporter, oldDelay := sub2Importer, firstFreeRetryDelay
			sub2Importer = &sub2ImportService{store: history, baseURL: "http://unused.invalid", adminAPIKey: "fixture", destinationKey: "fixture"}
			firstFreeRetryDelay = 0
			t.Cleanup(func() { sub2Importer = oldImporter; firstFreeRetryDelay = oldDelay })
			ctx := context.Background()
			req := LoginRequest{Email: "first@example.test", Password: "fixture-password", AutoDeliver: tc.deliver, DeliveryOptions: &store.DeliveryOptions{FingerprintMode: "session", Concurrency: 3, Merchant: "fixture", Deadline: "2026-12-31"}}
			if tc.existing {
				if _, err := history.UpsertCredentials(ctx, store.Credentials{Email: req.Email, Password: req.Password}); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			var deadline time.Time
			result, err := runWithHistory(ctx, req, func(ctx context.Context) (*login.LoginResult, error) {
				if !tc.existing {
					if !login.IsSingleAttempt(ctx) {
						t.Fatal("nested browser retries enabled")
					}
					d, ok := ctx.Deadline()
					if !ok {
						t.Fatal("missing total deadline")
					}
					if calls > 0 && d != deadline {
						t.Fatal("deadline reset")
					}
					deadline = d
				}
				if _, _, err := history.BeginAttempt(ctx, store.Credentials{Email: req.Email, Password: req.Password}); !errors.Is(err, store.ErrAccountBusy) {
					t.Fatalf("lock released between rounds: %v", err)
				}
				if calls >= len(tc.plans) {
					t.Fatal("retry budget exceeded")
				}
				plan := tc.plans[calls]
				calls++
				return &login.LoginResult{Email: req.Email, AccessToken: fmt.Sprint("at-", calls), RefreshToken: fmt.Sprint("rt-", calls), PlanType: plan}, nil
			})
			if err != nil || result == nil || calls != tc.wantCalls {
				t.Fatalf("calls=%d result=%+v err=%v", calls, result, err)
			}
			rows, err := history.ListAccounts(ctx)
			if err != nil || len(rows) != 1 || rows[0].AttemptCount != tc.wantCalls {
				t.Fatalf("rows=%+v err=%v", rows, err)
			}
			attempts, err := history.ListAttempts(ctx, req.Email, 10)
			if err != nil || len(attempts) != calls {
				t.Fatalf("attempt audit=%+v %v", attempts, err)
			}
			deliveries, err := history.ListLatestAccountDeliveries(ctx, "fixture")
			if err != nil || len(deliveries) != tc.wantDeliveries {
				t.Fatalf("deliveries=%+v err=%v", deliveries, err)
			}
			if len(deliveries) > 0 && (deliveries[0].Options.FingerprintMode != "session" || deliveries[0].CredentialVersion != attempts[0].ID) {
				t.Fatalf("final credential/options lost: %+v", deliveries)
			}
			if tc.name == "four_free" && (result.PlanRetries != 3 || result.PlanRetryMessage == "") {
				t.Fatal("missing limit explanation")
			}
			// Repeating the same request cannot obtain a new first-login budget.
			calls = 0
			_, err = runWithHistory(ctx, req, func(context.Context) (*login.LoginResult, error) {
				calls++
				return &login.LoginResult{AccessToken: "later", RefreshToken: "later", PlanType: "free"}, nil
			})
			if err != nil || calls != 1 {
				t.Fatalf("reclaimed first-login budget: %d %v", calls, err)
			}
		})
	}
}

func TestFirstFreeLoginCancellationAndFailure(t *testing.T) {
	for _, mode := range []string{"cancel_wait", "timeout_wait", "network", "initial_failure", "identity"} {
		t.Run(mode, func(t *testing.T) {
			history := newTestHistory(t)
			oldDelay, oldImporter := firstFreeRetryDelay, sub2Importer
			firstFreeRetryDelay = 0
			sub2Importer = &sub2ImportService{store: history}
			t.Cleanup(func() { firstFreeRetryDelay = oldDelay; sub2Importer = oldImporter })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "timeout_wait" {
				var done context.CancelFunc
				ctx, done = context.WithTimeout(ctx, 40*time.Millisecond)
				defer done()
				firstFreeRetryDelay = time.Second
			}
			req := LoginRequest{Email: "failure@example.test", Password: "fixture-password"}
			calls := 0
			_, err := runWithHistory(ctx, req, func(context.Context) (*login.LoginResult, error) {
				calls++
				if mode == "initial_failure" || calls == 2 && mode == "network" {
					return nil, errors.New("network timeout")
				}
				if calls == 2 && mode == "identity" {
					return nil, &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
				}
				if mode == "cancel_wait" {
					cancel()
				}
				return &login.LoginResult{AccessToken: "saved-free", RefreshToken: "saved-refresh", PlanType: "free"}, nil
			})
			if err == nil {
				t.Fatal("expected failure")
			}
			expected := 2
			if mode == "cancel_wait" || mode == "timeout_wait" || mode == "initial_failure" {
				expected = 1
			}
			if calls != expected {
				t.Fatalf("calls=%d", calls)
			}
			rows, e := history.ListAccounts(context.Background())
			if e != nil || len(rows) != 1 {
				t.Fatalf("rows=%+v %v", rows, e)
			}
			if mode != "initial_failure" {
				_, saved, e := history.GetOAuthResultByID(context.Background(), rows[0].ID)
				if e != nil || saved.AccessToken != "saved-free" || saved.PlanType != "free" {
					t.Fatalf("saved Free lost: %+v %v", saved, e)
				}
			}
		})
	}
}

func TestFirstFreeLoginRejectsSubjectChange(t *testing.T) {
	history := newTestHistory(t)
	old := firstFreeRetryDelay
	firstFreeRetryDelay = 0
	t.Cleanup(func() { firstFreeRetryDelay = old })
	calls := 0
	req := LoginRequest{Email: "subject@example.test", Password: "fixture"}
	_, err := runWithHistory(context.Background(), req, func(context.Context) (*login.LoginResult, error) {
		calls++
		plan, subject := "free", "one"
		if calls == 2 {
			plan, subject = "team", "two"
		}
		token := "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://issuer.example","sub":"`+subject+`"}`)) + ".sig"
		return &login.LoginResult{Email: req.Email, AccessToken: token, RefreshToken: "refresh", PlanType: plan}, nil
	})
	if err == nil || calls != 2 {
		t.Fatalf("subject changed: calls=%d err=%v", calls, err)
	}
	account, err := history.GetAccount(context.Background(), req.Email)
	if err != nil {
		t.Fatal(err)
	}
	_, saved, err := history.GetOAuthResultByID(context.Background(), account.ID)
	if err != nil || saved.PlanType != "free" {
		t.Fatal("identity mismatch replaced original credentials")
	}
}
