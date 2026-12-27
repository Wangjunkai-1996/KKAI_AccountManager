package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestHistorySelectedEgress(t *testing.T) {
	for _, mode := range []string{"success", "error paused", "active paused", "disabled", "schedule unknown", "identity changed", "revision missing", "revision changed", "detail unavailable", "concurrency invalid", "same route", "write conflict", "readback mismatch", "revision unchanged", "concurrency changed", "proxy changed", "proxy unavailable", "direct"} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			ctx := context.Background()
			writes, reads := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/admin/accounts/901" {
					if r.Method == http.MethodPut {
						writes++
						var body map[string]any
						if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
							t.Error(err)
						}
						want := map[string]any{"egress_mode": "pool", "egress_pool": map[string]any{"revision": float64(7), "route_ids": []any{float64(2)}, "primary_route_id": float64(2), "concurrency_per_egress": float64(4)}}
						if !reflect.DeepEqual(body, want) {
							t.Errorf("unexpected mutation %v", body)
						}
						if mode == "write conflict" {
							w.WriteHeader(409)
							return
						}
						writeRecoveryEnvelope(w, map[string]any{})
						return
					}
					reads++
					if mode == "detail unavailable" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					rec := httptest.NewRecorder()
					f.handle(rec, r)
					var envelope struct{ Data map[string]any }
					if err := json.NewDecoder(rec.Body).Decode(&envelope); err != nil {
						t.Fatal(err)
					}
					d := envelope.Data
					d["egress_revision"] = 7
					switch mode {
					case "error paused":
						d["status"], d["schedulable"] = "error", false
					case "active paused":
						d["status"], d["schedulable"] = "active", false
					case "disabled":
						d["status"] = "disabled"
					case "schedule unknown":
						delete(d, "schedulable")
					case "identity changed":
						d["credentials"].(map[string]any)["email"] = "different@example.test"
					case "revision missing":
						delete(d, "egress_revision")
					}
					if writes > 0 && mode != "revision unchanged" {
						d["egress_revision"] = 8
					}
					if mode == "revision changed" {
						d["egress_revision"] = 8
					}
					primary := 1
					if writes > 0 && mode != "readback mismatch" || mode == "same route" {
						primary = 2
					}
					d["egress_mode"] = "pool"
					concurrency := 4
					if mode == "concurrency invalid" {
						concurrency = 0
					}
					if writes > 0 && mode == "concurrency changed" {
						concurrency = 5
					}
					d["egress_pool"] = map[string]any{"route_ids": []int{primary}, "primary_route_id": primary, "concurrency_per_egress": concurrency}
					writeRecoveryEnvelope(w, d)
					return
				}
				if r.URL.Path == "/admin/egress-routes/assignable" {
					kind := "proxy"
					var proxy any = 2
					if mode == "direct" {
						kind = "direct"
						proxy = nil
					}
					writeRecoveryEnvelope(w, map[string]any{"items": []any{map[string]any{"id": 2, "kind": kind, "proxy_id": proxy, "protocol": "http", "eligible": true, "state": "active"}}})
					return
				}
				if r.URL.Path == "/admin/proxies/2" {
					host := "selected.example"
					if writes > 0 && mode == "proxy changed" {
						host = "changed.example"
					}
					writeRecoveryEnvelope(w, map[string]any{"protocol": "http", "host": host, "port": 8080, "status": "active"})
					return
				}
				t.Errorf("unexpected request %s", r.URL.Path)
			}))
			defer server.Close()
			f.service.sub2.baseURL, f.service.sub2.client = server.URL, server.Client()
			expected := &store.HistoryBindingExpectation{Destination: "fixture", RemoteID: 901, OperationID: "operation", CredentialVersion: f.account.CredentialVersion}
			check := func(context.Context, string) (login.ProxyCheckResult, error) {
				return login.ProxyCheckResult{Reachable: mode != "proxy unavailable"}, nil
			}
			err := f.service.sub2.changeHistoryEgress(ctx, f.account, expected, 2, 7, "http://selected.example:8080", check)
			if mode == "success" || mode == "error paused" {
				if err != nil || writes != 1 || reads != 2 {
					t.Fatalf("write/readback failed: %v %d %d", err, writes, reads)
				}
			} else if mode == "same route" {
				if err != nil || writes != 0 || reads != 1 {
					t.Fatalf("same route must not require a new revision: %v writes=%d reads=%d", err, writes, reads)
				}
			} else {
				if err == nil {
					t.Fatal("unsafe change accepted")
				}
				info := describeLoginError(err)
				preflightCodes := map[string]string{
					"active paused": "egress_account_paused", "disabled": "egress_account_disabled",
					"schedule unknown": "egress_schedule_unknown", "identity changed": "egress_identity_changed",
					"revision missing": "egress_revision_unavailable", "revision changed": "egress_revision_changed",
					"detail unavailable": "egress_status_unavailable", "concurrency invalid": "egress_concurrency_invalid",
					"proxy unavailable": "egress_proxy_unavailable", "direct": "egress_proxy_unavailable",
				}
				wantCode := preflightCodes[mode]
				if wantCode == "" {
					wantCode = "egress_change_unconfirmed"
				}
				if info.Code != wantCode || info.Stage != login.LoginStageProxy || info.Retryable {
					t.Fatalf("egress failure lost its manual retry classification: %+v", info)
				}
				if preflightCodes[mode] != "" && writes != 0 {
					t.Fatal("unexpected mutation")
				}
			}
		})
	}
}

func TestHistoryEgressRequestRequiresBinding(t *testing.T) {
	old := loginHistory
	loginHistory = newTestHistory(t)
	defer func() { loginHistory = old }()
	for _, body := range []string{
		`{"account_id":1,"skip_email_verification":true}`,
		`{"account_id":1,"bind_group_id":7,"auto_deliver":true}`,
		`{"account_id":1,"bind_group_id":0,"auto_deliver":true,"expected_binding_operation_id":"original","expected_remote_account_id":901,"expected_credential_version":1}`,
		`{"account_id":1,"bind_egress_route_id":2}`,
		`{"account_id":1,"expected_egress_revision":0}`,
		`{"account_id":1,"bind_egress_route_id":-1,"expected_egress_revision":0,"auto_deliver":true}`,
		`{"account_id":1,"bind_egress_route_id":2,"expected_egress_revision":0,"auto_deliver":true}`,
	} {
		w := callCheckAPI(handleHistoryLogin(nil), http.MethodPost, "/api/history/login", body)
		if w.Code != 400 {
			data, _ := io.ReadAll(w.Result().Body)
			t.Fatalf("HTTP %d %s", w.Code, data)
		}
	}
}

// Connect the real history persistence, manual challenge and existing delivery
// worker. Only the OAuth issuer and remote Sub2 API are simulated.
func TestHistorySelectedEgressManualCodeDelivery(t *testing.T) {
	f := newRecoveryFixture(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := f.store.UpdateAccountRecoveryTask(ctx, f.task.ID, store.RecoveryCanceled, "fixture setup"); err != nil {
		t.Fatal(err)
	}
	oldHistory, oldImporter := loginHistory, sub2Importer
	loginHistory, sub2Importer = f.store, f.service.sub2
	t.Cleanup(func() { loginHistory, sub2Importer = oldHistory, oldImporter })
	revision, primary, writes, groupID, groupWrites := 7, 1, 0, 9, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/groups/all":
			writeRecoveryEnvelope(w, []any{map[string]any{"id": 7, "name": "chosen", "platform": "openai", "status": "active"}})
		case "/admin/egress-routes/assignable":
			writeRecoveryEnvelope(w, map[string]any{"items": []any{map[string]any{"id": 2, "kind": "proxy", "proxy_id": 2, "protocol": "http", "eligible": true, "state": "active"}}})
		case "/admin/proxies/2":
			writeRecoveryEnvelope(w, map[string]any{"protocol": "http", "host": "selected.example", "port": 8080, "status": "active"})
		case "/admin/accounts/901":
			if r.Method == http.MethodPut {
				var raw json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				var groups map[string]any
				_ = json.Unmarshal(raw, &groups)
				if ids, ok := groups["group_ids"].([]any); ok {
					if len(groups) != 1 || !reflect.DeepEqual(ids, []any{float64(7)}) {
						t.Error("group update changed other account settings")
					}
					groupID, groupWrites = 7, groupWrites+1
					f.mu.Lock()
					f.events = append(f.events, "groups")
					f.mu.Unlock()
					writeRecoveryEnvelope(w, map[string]any{})
					return
				}
				var body struct {
					Pool struct {
						Revision int `json:"revision"`
						Primary  int `json:"primary_route_id"`
					} `json:"egress_pool"`
				}
				if json.Unmarshal(raw, &body) != nil || body.Pool.Revision != revision || body.Pool.Primary != 2 {
					t.Error("egress update lost the expected revision or selected route")
					w.WriteHeader(http.StatusConflict)
					return
				}
				primary, revision, writes = 2, revision+1, writes+1
				writeRecoveryEnvelope(w, map[string]any{})
				return
			}
			rec := httptest.NewRecorder()
			f.handle(rec, r)
			var envelope struct{ Data map[string]any }
			if err := json.NewDecoder(rec.Body).Decode(&envelope); err != nil {
				t.Error(err)
				w.WriteHeader(500)
				return
			}
			envelope.Data["egress_revision"] = revision
			envelope.Data["group_ids"] = []int{groupID}
			envelope.Data["egress_mode"] = "pool"
			envelope.Data["egress_pool"] = map[string]any{"route_ids": []int{primary}, "primary_route_id": primary, "concurrency_per_egress": 4}
			writeRecoveryEnvelope(w, envelope.Data)
		default:
			f.handle(w, r)
		}
	}))
	defer server.Close()
	f.service.sub2.baseURL, f.service.sub2.client = server.URL, server.Client()
	expected := &store.HistoryBindingExpectation{Destination: "fixture", RemoteID: 901, OperationID: "operation", CredentialVersion: f.account.CredentialVersion}
	proxy := "http://selected.example:8080"
	req := LoginRequest{Email: f.account.Email, Password: "password", Proxy: proxy, AutoDeliver: true, expectedBinding: expected,
		DeliveryOptions: &store.DeliveryOptions{BoundGroupID: 7, Priority: 1, Concurrency: 4, Merchant: "测试号商", Deadline: "2026-12-31"}}
	session := adminSessionProof{8}
	events := make(chan manualEmailCodeEvent, 1)
	readCode := waitForManualEmailCode(session, events)
	ctx = login.WithManualEmailCode(ctx, readCode)
	type outcome struct {
		result *login.LoginResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := runWithHistoryAccount(ctx, f.account.ID, req, func(ctx context.Context) (*login.LoginResult, error) {
			if err := sub2Importer.changeHistoryEgress(ctx, f.account, expected, 2, 7, proxy, f.service.checkLoginProxy); err != nil {
				return nil, err
			}
			code, err := readCode(ctx)
			if err != nil {
				return nil, err
			}
			if code != "012345" {
				t.Error("manual code did not reach the current login")
			}
			return &login.LoginResult{Email: f.account.Email, AccessToken: "manual-at", RefreshToken: "manual-rt", ChatGPTAccountID: "workspace", PlanType: "plus"}, nil
		})
		done <- outcome{result, err}
	}()
	var event manualEmailCodeEvent
	select {
	case event = <-events:
	case got := <-done:
		t.Fatalf("login ended before requesting code: %v", got.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	body, _ := json.Marshal(map[string]string{"challenge_id": event.ChallengeID, "code": "012345"})
	request := httptest.NewRequest(http.MethodPost, "/api/login/email-code", strings.NewReader(string(body)))
	request = request.WithContext(context.WithValue(ctx, adminSessionKey{}, session))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handleManualEmailCode(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("manual code rejected: %d", response.Code)
	}
	var got outcome
	select {
	case got = <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got.err != nil || got.result == nil {
		t.Fatalf("login failed: %v", got.err)
	}
	delivery, ok := got.result.Delivery.(store.AccountDelivery)
	if !ok || delivery.AllowCreate || delivery.OriginalRemoteID != 901 || delivery.CredentialVersion <= expected.CredentialVersion {
		t.Fatalf("original-account delivery not frozen: %+v", delivery)
	}
	if delivery.Options.BoundGroupID != 7 || groupWrites != 0 {
		t.Fatal("group selection was not persisted for application after the probe")
	}
	defaults, err := sub2Importer.historyDeliveryOptions(ctx, f.account.ID)
	if err != nil || defaults.BoundGroupID != 0 {
		t.Fatal("group override leaked into the next login")
	}
	credentials, err := f.store.GetCredentialsByID(ctx, f.account.ID)
	if err != nil || credentials.Proxy != proxy {
		t.Fatalf("selected login proxy not persisted: %v", err)
	}
	f.service.autoRecovery.Store(false)
	worker := newAccountDeliveryService(f.store, sub2Importer, f.service)
	defer worker.Stop()
	worker.runOnce()
	delivery, err = f.store.GetAccountDelivery(ctx, delivery.ID)
	if err != nil || delivery.RecoveryTaskID == 0 {
		t.Fatalf("delivery was not handed off: %+v %v", delivery, err)
	}
	task, err := f.store.ClaimAccountRecoveryTask(ctx, delivery.RecoveryTaskID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.process(task)
	statuses, err := listDeliveryStatuses(ctx, f.store)
	if err != nil || statuses[f.account.ID].State != "completed" {
		t.Fatalf("original account did not recover: %+v %v", statuses[f.account.ID], err)
	}
	binding, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
	if err != nil || binding.Sub2AccountID != 901 || binding.OperationID != "operation" || primary != 2 || revision != 8 || writes != 1 {
		t.Fatal("original account identity or chosen egress was replaced")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	applied, _ := f.applyBody["credentials"].(map[string]any)
	if f.applyCalls != 1 || f.testCalls != 1 || !f.schedule || f.loginCalls != 0 || f.refreshCalls != 0 || applied["access_token"] != "manual-at" {
		t.Fatalf("saved credentials were not applied and probed exactly once: %+v", f.events)
	}
	for _, method := range f.methods {
		if method == "POST /admin/accounts" || method == "POST /admin/accounts/data" {
			t.Fatal("a new remote account was created")
		}
	}
	if !strings.Contains(strings.Join(f.events, ","), "apply,test,groups,enable") || groupWrites != 1 || groupID != 7 {
		t.Fatal("account was enabled before the successful probe")
	}
}
