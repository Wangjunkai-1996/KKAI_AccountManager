package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestSub2ImportReceiptReportsLocalStorageFailures(t *testing.T) {
	for _, test := range []struct {
		name, failure string
		accepted      bool
	}{
		{"before admission", "ALTER TABLE account_recovery_tasks RENAME COLUMN retry_count TO unavailable_count", false},
		{"after admission", "UPDATE sub2_imports SET created_at='unreadable-timestamp'", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, _, d := newDeliveryFixture(t)
			if _, err := f.db.Exec(test.failure); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]any{"account_ids": []int64{d.AccountID}, "delivery_options": d.Options})
			if err != nil {
				t.Fatal(err)
			}
			response := httptest.NewRecorder()
			f.service.sub2.handleImport(response, httptest.NewRequest(http.MethodPost, "/api/sub2/import", strings.NewReader(string(body))))
			if !test.accepted {
				if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "delivery_read_failed") {
					t.Fatalf("storage failure reported as ineligible: %d %s", response.Code, response.Body.String())
				}
				return
			}
			var result struct {
				Deliveries []deliveryReceipt
				Imports    []json.RawMessage
				ReadFailed []int64 `json:"read_failed_account_ids"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if response.Code != http.StatusOK || len(result.Imports) != 0 || len(result.Deliveries) != 1 || result.Deliveries[0].ID != d.ID ||
				len(result.ReadFailed) != 1 || result.ReadFailed[0] != d.AccountID {
				t.Fatalf("lost receipt or reported a fictional import: %d %s", response.Code, response.Body.String())
			}
			check := httptest.NewRecorder()
			f.service.sub2.handleAction(check, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/sub2/import/%d/reconcile", 1), nil))
			if check.Code != http.StatusServiceUnavailable || !strings.Contains(check.Body.String(), "delivery_read_failed") {
				t.Fatalf("reconcile storage failure reported as absent: %d %s", check.Code, check.Body.String())
			}
		})
	}
}

func TestAccountDeliveryRetryReattachesExactRecoveryAfterInterruptedHandoff(t *testing.T) {
	f, service, d := newDeliveryFixture(t)
	ctx := context.Background()
	binding, err := f.store.GetSub2Import(ctx, d.DestinationKey, d.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	recovery, _, err := f.store.CreateAccountDeliveryRecoveryTaskForIntent(ctx, d, binding, true)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	body := fmt.Sprintf(`{"credential_version":%d,"intent_revision":%d}`, d.CredentialVersion, d.IntentRevision)
	service.handleAction(response, httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/account-deliveries/%d/retry", d.ID), strings.NewReader(body)))
	got, err := f.store.GetAccountDelivery(ctx, d.ID)
	if err != nil || response.Code != http.StatusAccepted || got.RecoveryTaskID != recovery.ID || got.State != "verifying" {
		t.Fatalf("interrupted handoff retried a different record: receipt=%d recovery=%d state=%s response=%d %s err=%v", got.ID, got.RecoveryTaskID, got.State, response.Code, response.Body.String(), err)
	}
	if len(f.methods) > 0 {
		t.Fatalf("attaching a live recovery touched remote: %v", f.methods)
	}
}

func TestSub2ImportUpgradeRequiresObservedReceipt(t *testing.T) {
	ctx := context.Background()
	f, _, _ := newDeliveryFixture(t)
	options := store.DefaultDeliveryOptions()
	options.Merchant, options.Deadline = "fixture", "2026-12-31"
	for _, nonce := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy_nonce=%v", nonce), func(t *testing.T) {
			account, attempt, err := f.store.BeginAttempt(ctx, store.Credentials{Email: fmt.Sprintf("upgrade-%v@example.test", nonce), Password: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			d, err := f.store.FinishAttemptAndQueueDeliveryUpdate(ctx, attempt.ID, &store.Result{ChatGPTAccountID: "fixture-workspace", PlanType: "plus", AccessToken: "fixture", RefreshToken: "fixture"}, "fixture", options)
			attempt.Release()
			if err != nil {
				t.Fatal(err)
			}
			if nonce {
				if _, err := f.db.Exec("UPDATE account_deliveries SET allow_create=1,import_operation_id='delivery-0123456789abcdef0123456789abcdef' WHERE id=?", d.ID); err != nil {
					t.Fatal(err)
				}
			}
			request := map[string]any{"account_ids": []int64{account.ID}, "delivery_options": options}
			for _, guarded := range []bool{false, true} {
				if guarded {
					request["expected_deliveries"] = []importExpectation{{AccountID: account.ID, CredentialVersion: d.CredentialVersion, DeliveryID: &d.ID, IntentRevision: &d.IntentRevision}}
				}
				body, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				f.service.sub2.handleImport(w, httptest.NewRequest(http.MethodPost, "/api/sub2/import", strings.NewReader(string(body))))
				now, err := f.store.GetAccountDelivery(ctx, d.ID)
				if err != nil {
					t.Fatal(err)
				}
				if guarded {
					if w.Code != http.StatusOK || !now.AllowCreate || now.ImportOperationID != "" || now.IntentRevision != d.IntentRevision+1 {
						t.Fatalf("guarded upgrade: %d %s %+v", w.Code, w.Body.String(), now)
					}
				} else if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "delivery_stale") || now.IntentRevision != d.IntentRevision || now.AllowCreate != nonce {
					t.Fatalf("unguarded upgrade: %d %s %+v", w.Code, w.Body.String(), now)
				}
			}
		})
	}
}

func TestAccountDeliveryManualAfterLocalLoginReconcilesOriginalImport(t *testing.T) {
	t.Run("canceled on credential change", func(t *testing.T) { manualAfterLocalLoginReconcile(t, false) })
	t.Run("manual confirmation after deadline", func(t *testing.T) { manualAfterLocalLoginReconcile(t, true) })
}

func manualAfterLocalLoginReconcile(t *testing.T, timedOut bool) {
	x := newFirstDeliveryFixture(t)
	ctx := context.Background()
	x.visible, x.loseReply = false, true
	first := x.login(t, "initial", false)
	x.delivery.process(ctx, first)
	b, err := x.f.store.GetSub2Import(ctx, first.DestinationKey, first.AccountID)
	if err != nil || b.State != "unknown" || x.posts != 1 {
		t.Fatalf("initial create outcome: %+v posts=%d err=%v", b, x.posts, err)
	}
	attempt, err := x.f.store.StartAttempt(ctx, x.f.account.Email)
	if err != nil {
		t.Fatal(err)
	}
	err = x.f.store.FinishAttempt(ctx, attempt.ID, true, &store.Result{ChatGPTAccountID: "workspace", PlanType: "self_serve_business_prolite",
		AccessToken: "manual", RefreshToken: "fixture", ExpiresAt: 2100000000}, nil)
	attempt.Release()
	if err != nil {
		t.Fatal(err)
	}
	old, err := x.f.store.GetLatestAccountDelivery(ctx, first.AccountID, first.DestinationKey)
	if err != nil || old.ID != first.ID {
		t.Fatalf("local-only login queued a delivery: %+v %v", old, err)
	}
	// Account credentials changed while the delivery was in backoff. Simulate
	// the normal worker reaching it before the operator submits their request.
	state, action := "canceled", ""
	old.ErrorCode = "version_changed"
	if timedOut {
		state, action, old.ErrorCode = "requires_action", "核对原操作", "import_unconfirmed"
	}
	if _, err := x.f.store.UpdateAccountDeliveryForOperation(ctx, old, state, "核对原操作", action, nil, 0); err != nil {
		t.Fatal(err)
	}
	guard := importExpectation{AccountID: first.AccountID, CredentialVersion: attempt.ID, DeliveryID: &first.ID, IntentRevision: &first.IntentRevision}
	raw, err := json.Marshal(map[string]any{"account_ids": []int64{first.AccountID}, "delivery_options": first.Options, "expected_deliveries": []importExpectation{guard}})
	if err != nil {
		t.Fatal(err)
	}
	var latest store.AccountDelivery
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		x.f.service.sub2.handleImport(w, httptest.NewRequest(http.MethodPost, "/api/sub2/import", strings.NewReader(string(raw))))
		d, err := x.f.store.GetLatestAccountDelivery(ctx, first.AccountID, first.DestinationKey)
		if w.Code != http.StatusOK || err != nil || !d.ReconcileOnly || d.AllowCreate || d.CredentialVersion != attempt.ID || d.ImportOperationID != b.OperationID ||
			d.ImportCredentialVersion != first.CredentialVersion || latest.ID != 0 && latest.ID != d.ID {
			t.Fatalf("manual request lost the original operation: %d %s %+v %v", w.Code, w.Body.String(), d, err)
		}
		latest = d
	}
	x.visible = true
	x.complete(t, latest)
	if x.posts != 1 {
		t.Fatalf("original create was repeated: %d", x.posts)
	}
}

func TestAccountDeliveryManualAfterLocalLoginKeepsUnsentImport(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("workspace_change=%v", changed), func(t *testing.T) {
			ctx := context.Background()
			x := newFirstDeliveryFixture(t)
			first := x.login(t, "old", false)
			original, err := x.f.service.sub2.ensureDeliveryTask(ctx, first.AccountID, true, first.Options)
			if err != nil || original.State != "queued" || x.posts != 0 {
				t.Fatalf("original unsent intent: %+v, %v", original, err)
			}
			workspace := "workspace"
			if changed {
				workspace = "another-workspace"
			}
			if err := x.f.store.UpdateOAuthResultByID(ctx, first.AccountID, store.Result{ChatGPTAccountID: workspace,
				PlanType: "self_serve_business_prolite", AccessToken: "manual", RefreshToken: "fixture", ExpiresAt: 2100000000}); err != nil {
				t.Fatal(err)
			}
			version, err := x.f.store.GetAccountCredentialVersion(ctx, first.AccountID)
			if err != nil {
				t.Fatal(err)
			}
			guard := store.DeliveryExpectation{ID: first.ID, CredentialVersion: version, IntentRevision: first.IntentRevision}
			d, err := x.f.store.QueueAccountDeliveryFromReceipt(ctx, first.AccountID, first.DestinationKey, first.Options, guard)
			if err != nil {
				t.Fatal(err)
			}
			if changed {
				x.delivery.process(ctx, d)
				if d.State != "requires_action" || d.ErrorCode != "identity_changed" || d.AllowCreate || d.ReconcileOnly || x.posts != 0 {
					t.Fatalf("workspace conflict accepted: %+v, posts=%d", d, x.posts)
				}
				return
			}
			x.complete(t, d)
			b, err := x.f.store.GetSub2Import(ctx, first.DestinationKey, first.AccountID)
			if err != nil || b.ID != original.ID || b.OperationID != original.OperationID || b.IdempotencyKey != original.IdempotencyKey ||
				b.CredentialVersion != version || x.posts != 1 || x.payload.Data.Accounts[0].Credentials["access_token"] != "manual" {
				t.Fatalf("manual submission replaced original import: binding=%+v posts=%d err=%v", b, x.posts, err)
			}
		})
	}
}
