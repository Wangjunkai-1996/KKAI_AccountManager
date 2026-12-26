package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestHistoryBatchHTTPGroupReachesLogin(t *testing.T) {
	f := newRecoveryFixture(t, true)
	ctx := context.Background()
	if _, err := f.store.UpdateAccountRecoveryTask(ctx, f.task.ID, store.RecoveryCanceled, "fixture setup"); err != nil {
		t.Fatal(err)
	}
	// A previous email challenge is history, not a reason to skip this attempt.
	prior, err := f.store.StartAttempt(ctx, f.account.Email)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.FinishAttempt(ctx, prior.ID, false, nil, &store.Failure{Code: "email_verification_required", Message: "email required"}); err != nil {
		t.Fatal(err)
	}
	prior.Release()
	oldHistory, oldImporter := loginHistory, sub2Importer
	loginHistory, sub2Importer = f.store, f.service.sub2
	t.Cleanup(func() { loginHistory, sub2Importer = oldHistory, oldImporter })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/groups/all" {
			writeRecoveryEnvelope(w, []any{map[string]any{"id": 7, "name": "chosen", "platform": "openai", "status": "active"}})
			return
		}
		f.handle(w, r)
	}))
	defer server.Close()
	sub2Importer.baseURL, sub2Importer.client = server.URL, server.Client()
	calls := 0
	handler := historyLoginHandler(func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.LoginResult, error) {
		calls++
		if email != f.account.Email || password != "password" || proxy != "http://fixture.example:8080" || upstream != "" {
			t.Error("login did not receive saved identity and original proxy")
		}
		if login.ManualEmailCodeBudget(ctx) != 0 {
			t.Error("batch unexpectedly waits for manual code")
		}
		return &login.LoginResult{Email: email, AccessToken: "new-at", RefreshToken: "new-rt", ChatGPTAccountID: "workspace", PlanType: "plus"}, nil
	}, f.service.checkLoginProxy)
	body := fmt.Sprintf(`{"account_id":%d,"auto_deliver":true,"skip_email_verification":true,"manual_email_code":true,"bind_group_id":7,"expected_binding_operation_id":"operation","expected_remote_account_id":901,"expected_credential_version":%d}`, f.account.ID, f.account.CredentialVersion)
	req := httptest.NewRequest(http.MethodPost, "/api/history/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(ctx, adminSessionKey{}, adminSessionProof{8}))
	w := httptest.NewRecorder()
	handler(w, req)
	if w.Code != 200 || calls != 1 {
		t.Fatalf("request stopped before login: HTTP %d calls=%d %s", w.Code, calls, w.Body.String())
	}
	var result struct {
		Type    string
		Success bool
		Data    struct{ Delivery store.AccountDelivery }
	}
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if strings.HasPrefix(line, "data: ") {
			var event struct{ Type string }
			_ = json.Unmarshal([]byte(line[6:]), &event)
			if event.Type == "result" {
				if err := json.Unmarshal([]byte(line[6:]), &result); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	d, err := f.store.GetAccountDelivery(ctx, result.Data.Delivery.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Success || d.ID <= 0 || d.AllowCreate || d.OriginalRemoteID != 901 || d.Options.BoundGroupID != 7 || d.CredentialVersion <= f.account.CredentialVersion {
		t.Fatalf("wrong original-account receipt: %s", w.Body.String())
	}
	for _, method := range f.methods {
		if strings.HasPrefix(method, "POST /admin/accounts") || strings.HasPrefix(method, "PUT /admin/accounts") {
			t.Fatalf("login changed remote before delivery: %s", method)
		}
	}
}

func TestLoginDeliveryValidationSeparatesOriginalFromCreate(t *testing.T) {
	for _, bound := range []bool{false, true} {
		req := LoginRequest{Email: "fixture@example.test", Password: "password", AutoDeliver: true, DeliveryOptions: &store.DeliveryOptions{BoundGroupID: 7, Priority: 1, Concurrency: 1}}
		if bound {
			req.expectedBinding = &store.HistoryBindingExpectation{RemoteID: 901, OperationID: "original", CredentialVersion: 1}
		}
		err := validateLoginRequest(&req)
		if (err == nil) != bound {
			t.Fatalf("bound=%t err=%v", bound, err)
		}
	}
}

func TestHistoryBoundDirectHTTPReachesLogin(t *testing.T) {
	f := newRecoveryFixture(t, true)
	ctx := context.Background()
	if _, err := f.store.UpdateAccountRecoveryTask(ctx, f.task.ID, store.RecoveryCanceled, "fixture setup"); err != nil {
		t.Fatal(err)
	}
	oldHistory, oldImporter := loginHistory, sub2Importer
	loginHistory, sub2Importer = f.store, f.service.sub2
	t.Cleanup(func() { loginHistory, sub2Importer = oldHistory, oldImporter })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/egress-routes/assignable":
			writeRecoveryEnvelope(w, map[string]any{"items": []any{map[string]any{"id": 9, "kind": "direct", "state": "active", "eligible": true, "public_ip": "51.81.109.154"}}})
		case "/admin/accounts/901":
			rec := httptest.NewRecorder()
			f.handle(rec, r)
			var data struct{ Data map[string]any }
			if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
				t.Error(err)
				return
			}
			data.Data["egress_mode"] = "pool"
			data.Data["proxy_id"] = nil
			data.Data["egress_pool"] = map[string]any{"route_ids": []int{9}, "primary_route_id": 9}
			writeRecoveryEnvelope(w, data.Data)
		default:
			f.handle(w, r)
		}
	}))
	defer server.Close()
	sub2Importer.baseURL, sub2Importer.client = server.URL, server.Client()
	calls := 0
	handler := historyLoginHandler(func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.LoginResult, error) {
		calls++
		if proxy != "direct" || upstream != "" {
			t.Error("original direct exit changed")
		}
		return nil, context.Canceled // No external OAuth traffic in this regression.
	}, func(ctx context.Context, proxy string) (login.ProxyCheckResult, error) {
		if proxy != "direct" {
			t.Error("proxy substituted before login")
		}
		return login.ProxyCheckResult{Reachable: true, HTTPStatus: 403, Mode: "direct", PublicIP: "51.81.109.154"}, nil
	})
	body := fmt.Sprintf(`{"account_id":%d,"auto_deliver":true,"manual_email_code":true,"expected_binding_operation_id":"operation","expected_remote_account_id":901,"expected_credential_version":%d}`, f.account.ID, f.account.CredentialVersion)
	response := callCheckAPI(handler, http.MethodPost, "/api/history/login", body)
	if calls != 1 || response.Code != 200 || strings.Contains(response.Body.String(), "egress_unavailable") {
		t.Fatalf("direct login blocked: calls=%d HTTP %d %s", calls, response.Code, response.Body.String())
	}
}
