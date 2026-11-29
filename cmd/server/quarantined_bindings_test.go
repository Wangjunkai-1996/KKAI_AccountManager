package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestWorkspaceQuarantinedReconcileReadsOriginalOnly(t *testing.T) {
	for _, scenario := range []string{"free", "paid", "missing", "wrong_identity", "proxy_404"} {
		t.Run(scenario, func(t *testing.T) {
			f := newRecoveryFixture(t, false)
			ctx := context.Background()
			binding, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.db.Exec(`UPDATE sub2_imports SET state='cleanup_quarantined' WHERE id=?`, binding.ID); err != nil {
				t.Fatal(err)
			}
			attempt, err := f.store.StartAttempt(ctx, f.account.Email)
			if err != nil {
				t.Fatal(err)
			}
			plan, workspace := "plus", "workspace"
			if scenario == "free" {
				plan, workspace = "free", "personal"
			}
			if err = f.store.FinishAttempt(ctx, attempt.ID, true, &store.Result{PlanType: plan, ChatGPTAccountID: workspace, AccessToken: "fixture-new", RefreshToken: "fixture-rt"}, nil); err != nil {
				t.Fatal(err)
			}
			attempt.Release()
			calls := 0
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "GET" || r.URL.Path != "/admin/accounts/901" {
					t.Errorf("unexpected remote mutation/path: %s %s", r.Method, r.URL.Path)
				}
				if scenario == "proxy_404" {
					http.Error(w, "proxy page", 404)
					return
				}
				if scenario == "missing" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(404)
					_, _ = w.Write([]byte(`{"code":404,"reason":"ACCOUNT_NOT_FOUND","message":"account not found"}`))
					return
				}
				email := f.account.Email
				if scenario == "wrong_identity" {
					email = "different@example.test"
				}
				writeRecoveryEnvelope(w, map[string]any{"id": 901, "platform": "openai", "type": "oauth", "schedulable": false, "status": "error", "updated_at": time.Now().UTC().Format(time.RFC3339Nano),
					"credentials": map[string]any{"email": email, "chatgpt_account_id": "workspace"},
					"extra":       map[string]any{"kkai_auth_import": map[string]any{"source_account_id": f.account.ID, "operation_id": binding.OperationID}}})
			}))
			defer remote.Close()
			f.service.sub2.baseURL = remote.URL
			f.service.sub2.client = remote.Client()
			request := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/sub2/import/%d/reconcile", binding.ID), strings.NewReader(fmt.Sprintf(`{"expected_operation_id":%q,"expected_remote_id":%d,"expected_binding_version":%d,"expected_credential_version":%d}`, binding.OperationID, binding.Sub2AccountID, binding.CredentialVersion, attempt.ID)))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			f.service.sub2.handleAction(response, request)
			got, err := f.store.GetSub2ImportByID(ctx, binding.ID)
			if err != nil {
				t.Fatal(err)
			}
			expected := map[string]string{"free": "cleanup_pending", "paid": "imported", "missing": "remote_missing", "wrong_identity": "cleanup_quarantined", "proxy_404": "cleanup_quarantined"}[scenario]
			if got.State != expected {
				t.Fatalf("state=%s want=%s response=%d %s", got.State, expected, response.Code, response.Body.String())
			}
			if calls != 1 || f.applyCalls != 0 || f.loginCalls != 0 || f.refreshCalls != 0 || f.schedule {
				t.Fatalf("extra authority or requests: calls=%d", calls)
			}
			if strings.Contains(response.Body.String(), "fixture-rt") || strings.Contains(response.Body.String(), "fixture-new") {
				t.Fatal("secret in metadata response")
			}
		})
	}
}
