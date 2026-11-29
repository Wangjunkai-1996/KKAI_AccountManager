package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestSub2MonitorProgressTracksEffectiveObservation(t *testing.T) {
	f := newMonitorFixture(t)
	f.detailStatus = "active"
	f.service.autoRecovery.Store(true)
	f.service.scanSub2Accounts()
	first := f.service.monitorState
	if first.MonitorInstance == "" || first.LastScan == nil || first.LastScan.Outcome != "complete" || *first.LastScan.Fresh != 1 || first.ScanSeq != 1 || first.LastEffectiveSeq != 1 {
		t.Fatalf("first scan: %+v", first)
	}
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("fixture unavailable")
	})
	f.service.scanSub2Accounts()
	next := f.service.monitorState
	if next.LastScan.Outcome != "partial" || *next.LastScan.Unknown != 1 || next.ScanSeq != 2 || next.LastEffectiveSeq != 1 || !next.LastEffectiveAt.Equal(*first.LastEffectiveAt) || first.LastScan.Outcome != "complete" {
		t.Fatalf("unknown scan: %+v", next)
	}
	if _, err := f.db.Exec("DROP TABLE account_checks"); err != nil {
		t.Fatal(err)
	}
	f.service.scanSub2Accounts()
	failed := f.service.monitorState
	if failed.LastScan.Outcome != "failed" || failed.ScanSeq != 3 || failed.LastEffectiveSeq != 1 {
		t.Fatalf("decision read failed: %+v", failed)
	}
}

func TestSub2MonitorProgressEmptyAndBusy(t *testing.T) {
	f := newMonitorFixture(t)
	f.service.autoRecovery.Store(true)
	f.service.scanSub2Accounts()
	if r := f.service.monitorState.LastScan; r.ChecksSubmitted != 1 || r.ChecksDeferredBusy != 0 {
		t.Fatalf("submit %+v", r)
	}
	// Simulate a competing check batch for another account. The observed
	// account is now eligible, while the global submission slot stays occupied.
	if _, err := f.db.Exec("UPDATE account_checks SET account_id=NULL"); err != nil {
		t.Fatal(err)
	}
	f.service.scanSub2Accounts()
	r := f.service.monitorState.LastScan
	if r.Outcome != "complete" || r.ChecksSubmitted != 0 || r.ChecksDeferredBusy != 1 {
		t.Fatalf("busy %+v", r)
	}
	if _, err := f.db.Exec("UPDATE accounts SET sub2_policy='free_local',plan_type='free'"); err != nil {
		t.Fatal(err)
	}
	f.service.scanSub2Accounts()
	r = f.service.monitorState.LastScan
	if r.Outcome != "empty" || *r.Targets != 0 {
		t.Fatalf("empty %+v", r)
	}
}

func TestSub2MonitorCycleSkipsChangedBinding(t *testing.T) {
	f := newMonitorFixture(t)
	f.service.autoRecovery.Store(true)
	b, err := f.store.GetSub2Import(context.Background(), "fixture", f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.scanCursor = monitorScanCursor{pending: []store.Sub2Import{b}, cycle: monitorScanCycle{Targets: 1}}
	if _, err = f.db.Exec("UPDATE sub2_imports SET operation_id='replacement' WHERE id=?", b.ID); err != nil {
		t.Fatal(err)
	}
	f.service.scanSub2Accounts()
	if r := f.service.monitorState.LastScan; *r.Changed != 1 || r.ChecksSubmitted != 0 {
		t.Fatalf("changed target dispatched: %+v", r)
	}
	f.detailOperation = "replacement"
	f.service.scanSub2Accounts()
	if r := f.service.monitorState.LastScan; *r.Fresh != 1 || r.ChecksSubmitted != 1 {
		t.Fatalf("next cycle omitted current binding: %+v", r)
	}
}

func TestSub2MonitorDiscoveryFailureKeepsBindingObservation(t *testing.T) {
	f := newMonitorFixture(t)
	if _, err := f.store.UpsertCredentials(context.Background(), store.Credentials{Email: "pending@example.test", Password: "fixture"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec("UPDATE accounts SET plan_type='plus',sub2_policy='eligible' WHERE email='pending@example.test'"); err != nil {
		t.Fatal(err)
	}
	f.detailStatus = "active"
	f.service.autoRecovery.Store(true)
	transport := f.service.sub2.client.Transport
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/admin/accounts" {
			return nil, errors.New("fixture discovery failed")
		}
		return transport.RoundTrip(r)
	})
	f.service.scanSub2Accounts()
	state := f.service.monitorState
	if state.LastScan.Outcome != "failed" || state.LastEffectiveSeq != 0 || state.ScanCycle == nil || state.ScanCycle.Fresh != 1 || *state.LastScan.Targets != 1 {
		t.Fatalf("discovery error erased binding observation: %+v %+v", state, state.LastScan)
	}
}

func TestSub2MonitorInterruptedScanDoesNotPublishProgress(t *testing.T) {
	f := newMonitorFixture(t)
	f.service.autoRecovery.Store(true)
	base := f.service.sub2.client.Transport
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(req *http.Request) (*http.Response, error) {
		if err := f.service.saveRecoverySetting(context.Background(), false); err != nil {
			t.Error(err)
		}
		if err := f.service.saveRecoverySetting(context.Background(), true); err != nil {
			t.Error(err)
		}
		return base.RoundTrip(req)
	})
	f.detailStatus = "error"
	f.service.scanSub2Accounts()
	state := f.service.monitorState
	if state.LastScan.Outcome != "interrupted" || state.LastEffectiveSeq != 0 || state.ScanSeq != 1 || state.LastScan.ChecksSubmitted != 0 || state.LastScan.RecoveriesCreated != 0 {
		t.Fatalf("toggle accepted unfinished scan %+v", state)
	}
}

func TestSub2MonitorTrustedMissingRequiresOriginalVersion(t *testing.T) {
	for _, change := range []string{"unchanged", "binding_version", "auth_version", "duplicate_owner"} {
		t.Run(change, func(t *testing.T) {
			changed := change != "unchanged"
			f := newMonitorFixture(t)
			f.service.autoRecovery.Store(true)
			f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(req *http.Request) (*http.Response, error) {
				if change == "binding_version" {
					if _, err := f.db.Exec("UPDATE sub2_imports SET credential_version=credential_version+1 WHERE account_id=?", f.account.ID); err != nil {
						t.Error(err)
					}
				}
				if change == "auth_version" {
					attempt, err := f.store.StartAttempt(context.Background(), f.account.Email)
					if err != nil {
						t.Fatal(err)
					}
					err = f.store.FinishAttempt(context.Background(), attempt.ID, true, &store.Result{AccessToken: "new-fixture", PlanType: "plus"}, nil)
					attempt.Release()
					if err != nil {
						t.Fatal(err)
					}
				}
				if change == "duplicate_owner" {
					other, err := f.store.UpsertCredentials(context.Background(), store.Credentials{Email: "other@example.test", Password: "fixture"})
					if err != nil {
						t.Fatal(err)
					}
					if _, err = f.store.LinkSub2Account(context.Background(), "fixture", other.ID, 901, "linked-other"); err != nil {
						t.Fatal(err)
					}
				}
				return &http.Response{StatusCode: 404, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"code":404,"message":"account not found"}`)), Request: req}, nil
			})
			f.service.scanSub2Accounts()
			state := f.service.monitorState
			binding, err := f.store.GetSub2Import(context.Background(), "fixture", f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			if changed {
				if state.LastScan.Outcome != "partial" || *state.LastScan.Changed != 1 || state.LastEffectiveSeq != 0 || binding.State != "imported" {
					t.Fatalf("late 404 changed binding: %+v state=%v", state.LastScan, binding.State)
				}
			} else if state.LastScan.Outcome != "complete" || *state.LastScan.Fresh != 1 || binding.State != store.Sub2RemoteMissing {
				t.Fatalf("trusted missing: %+v state=%v", state.LastScan, binding.State)
			}
		})
	}
}

// Hold one full wave of detail reads until its budget expires. The remaining
// bindings must join the ordinary check/recovery path on the next round.
func TestSub2MonitorSlowPrefixProcessesTail(t *testing.T) {
	f := newMonitorFixture(t)
	f.service.autoRecovery.Store(true)
	ctx := context.Background()
	type remote struct {
		id, source       int64
		email, operation string
	}
	byPath := map[string]remote{"/admin/accounts/901": {901, f.account.ID, f.account.Email, "operation"}}
	for i := 0; i < 10; i++ {
		email := fmt.Sprintf("tail-%d@example.test", i)
		account, err := f.store.UpsertCredentials(ctx, store.Credentials{Email: email, Password: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		attempt, err := f.store.StartAttempt(ctx, email)
		if err != nil {
			t.Fatal(err)
		}
		err = f.store.FinishAttempt(ctx, attempt.ID, true, &store.Result{PlanType: "plus", ChatGPTAccountID: "workspace", AccessToken: "fixture"}, nil)
		attempt.Release()
		if err != nil {
			t.Fatal(err)
		}
		op := fmt.Sprintf("fixture-%d", i)
		binding, _, err := f.store.CreateOrGetSub2Import(ctx, "fixture", account.ID, op, op, []byte("{}"))
		if err != nil {
			t.Fatal(err)
		}
		id := int64(1200 + i)
		if err = f.store.UpdateSub2Import(ctx, binding.ID, "imported", true, id, ""); err != nil {
			t.Fatal(err)
		}
		byPath[fmt.Sprintf("/admin/accounts/%d", id)] = remote{id, account.ID, email, op}
	}
	inventoryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var calls atomic.Int32
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 8 {
			cancel()
		}
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	var result monitorScanResult
	_, err := f.service.readMonitorStatuses(inventoryCtx, &result)
	if err != nil || result.Unattempted == nil || *result.Unattempted != 3 || *result.Unknown != 8 || len(f.service.scanCursor.pending) != 3 {
		t.Fatalf("inventory=%+v calls=%d err=%v", result, calls.Load(), err)
	}
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(req *http.Request) (*http.Response, error) {
		item, ok := byPath[req.URL.Path]
		if !ok || req.Method != "GET" {
			return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
		body := fmt.Sprintf(`{"code":0,"data":{"id":%d,"status":"error","schedulable":false,"type":"oauth","platform":"openai","credentials":{"email":%q},"extra":{"kkai_auth_import":{"source_account_id":%d,"operation_id":%q}}}}`, item.id, item.email, item.source, item.operation)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	f.service.scanSub2Accounts()
	cycle := f.service.monitorState.ScanCycle
	if cycle.Attempted != 11 || cycle.Targets != 11 || cycle.Fresh != 3 || len(f.service.scanCursor.pending) != 0 {
		t.Fatalf("cycle=%+v", cycle)
	}
	if r := f.service.monitorState.LastScan; r.ChecksSubmitted != 3 {
		t.Fatalf("tail was not submitted: %+v", r)
	}
	// Simulate the existing credential check result. Every tail account then
	// reaches the same recovery queue as a head-of-list account.
	for i := 0; i < 3; i++ {
		work, err := f.store.ClaimAccountCheck(ctx)
		if err != nil || work == nil {
			t.Fatalf("claim: %v", err)
		}
		code := http.StatusUnauthorized
		if _, err = f.store.FinishAccountCheck(ctx, work.Check.ID, store.AccountCheckResult{Outcome: "unauthorized", ErrorCode: "unauthorized", HTTPStatus: &code}); err != nil {
			t.Fatal(err)
		}
	}
	f.service.scanSub2Accounts()
	if r := f.service.monitorState.LastScan; r.RecoveriesCreated < 3 {
		t.Fatalf("tail was not queued for recovery: %+v", r)
	}
}
