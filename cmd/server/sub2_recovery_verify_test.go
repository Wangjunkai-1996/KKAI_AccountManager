package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestRecoveryVerifySSE(t *testing.T) {
	complete := "data: {\"type\":\"test_complete\",\"success\":true}\n\n"
	for _, tc := range []struct {
		name string
		body string
		ok   bool
	}{
		{"complete", "data: {\"type\":\"test_start\"}\n\n" + complete, true},
		{"crlf", strings.ReplaceAll(complete, "\n", "\r\n"), true},
		{"multiline", "data: {\"type\":\"test_complete\",\n" + "data: \"success\":true}\n\n", true},
		{"done_after_complete", complete + "data: [DONE]\n\n", true},
		{"empty", "", false},
		{"truncated_content", "data: {\"type\":\"content\",\"text\":\"ok\"}\n\n", false},
		{"truncated_frame", strings.TrimSuffix(complete, "\n"), false},
		{"truncated_after_success", complete + "data: {\"type\":", false},
		{"failure", "data: {\"type\":\"test_complete\",\"success\":false}\n\n", false},
		{"missing_success", "data: {\"type\":\"test_complete\"}\n\n", false},
		{"error_then_success", "data: {\"type\":\"error\",\"error\":\"at-secret\"}\n\n" + complete, false},
		{"error_after_success", complete + "data: {\"type\":\"error\",\"error\":\"at-secret\"}\n\n", false},
		{"event_error", "event: error\ndata: {}\n\n" + complete, false},
		{"error_property", "data: {\"type\":\"test_complete\",\"success\":true,\"error\":\"at-secret\"}\n\n", false},
		{"invalid_json", "data: {\n\n" + complete, false},
		{"done_only", "data: [DONE]\n\n", false},
		{"oversized", complete + strings.Repeat(": keepalive\n\n", recoveryProbeLimit/10), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := readRecoveryProbeEvents(strings.NewReader(tc.body))
			if (err == nil) != tc.ok {
				t.Fatalf("error=%v want success=%v", err, tc.ok)
			}
			if err != nil && strings.Contains(err.Error(), "at-secret") {
				t.Fatal("probe error exposed upstream body")
			}
		})
	}
	if err := readRecoveryProbeEvents(io.MultiReader(strings.NewReader(complete), recoveryVerifyReadFailure{})); err == nil {
		t.Fatal("read failure after success must not pass")
	}
}

type recoveryVerifyReadFailure struct{}

func (recoveryVerifyReadFailure) Read([]byte) (int, error) {
	return 0, errors.New("at-secret")
}

func TestRecoveryVerifyProbeHTTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/admin/accounts/42/probe" || r.Header.Get("x-api-key") != "test-admin" {
			t.Error("wrong probe target or authorization")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["model_id"] != store.AccountCheckModel || len(body) != 1 {
			t.Error("probe must use current check model and account-owned route")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		_, _ = io.WriteString(w, "data: {\"type\":\"test_complete\",\"success\":true}\n\n")
	}))
	defer server.Close()
	svc := &sub2RecoveryService{sub2: &sub2ImportService{baseURL: server.URL, adminAPIKey: "test-admin", client: server.Client()}}
	if err := svc.verifySub2AccountProbe(context.Background(), 42); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryVerifyProbeTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"test_start\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	svc := &sub2RecoveryService{sub2: &sub2ImportService{baseURL: server.URL, adminAPIKey: "test-admin", client: server.Client()}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := svc.verifySub2AccountProbe(ctx, 42); err == nil {
		t.Fatal("timeout must fail closed")
	}
}

func TestRecoveryVerifyProbeUnsupportedDoesNotFallBackToMutatingTest(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/admin/accounts/42/probe" {
			t.Error("must not fall back to /test")
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	svc := &sub2RecoveryService{sub2: &sub2ImportService{baseURL: server.URL, client: server.Client()}}
	failure := classifyRecoveryError(svc.verifySub2AccountProbe(context.Background(), 42))
	if failure.Code != "probe_unsupported" || !failure.RequiresAction || calls != 1 {
		t.Fatalf("unsupported probe was not stopped safely: %+v calls=%d", failure, calls)
	}
}

func TestRecoveryVerifyErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
		invalid, manual  bool
	}{
		{"revoked", `{"type":"error","error":{"code":"token_revoked","status":401,"message":"at-secret"}}`, "credential_invalid", true, false},
		{"string_revoked", `{"type":"error","error":"token_revoked"}`, "credential_invalid", true, false},
		{"string_invalid", `{"type":"error","error":"invalid_token"}`, "credential_invalid", true, false},
		{"upstream_401", `{"type":"error","status":401}`, "credential_invalid", true, false},
		{"disabled", `{"type":"error","error":{"code":"account_deactivated","status":401}}`, "account_deactivated", false, false},
		{"wrapped_upstream_401", `{"type":"error","error":"API returned 401: {\"error\":{\"code\":\"token_revoked\"}}"}`, "credential_invalid", true, false},
		{"limited", `{"type":"error","status":429}`, "rate_limited", false, false},
		{"server_error", `{"type":"error","status":503}`, "upstream_error", false, false},
		{"opaque_error", `{"type":"error","error":"token_revoked at-secret"}`, "probe_failed", false, false},
		{"unstructured_401", `{"type":"error","message":"HTTP 401 at-secret"}`, "probe_failed", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := readRecoveryProbeEvents(strings.NewReader("data: " + tc.body + "\n\n"))
			failure := classifyRecoveryError(err)
			if failure.Code != tc.code || failure.CredentialInvalid != tc.invalid || failure.RequiresAction != tc.manual || strings.Contains(failure.Error(), "at-secret") {
				t.Fatalf("wrong or unsafe classification: %+v", failure)
			}
		})
	}
	for _, status := range []int{401, 403, 404, 429, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "180")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"token_revoked","message":"at-secret"}`)
		}))
		svc := &sub2RecoveryService{sub2: &sub2ImportService{baseURL: server.URL, client: server.Client()}}
		failure := classifyRecoveryError(svc.verifySub2AccountProbe(context.Background(), 42))
		server.Close()
		if failure.CredentialInvalid || failure.HTTPStatus != status || failure.RetryAfterSeconds != 180 || failure.RequiresAction != (status < 429) {
			t.Fatalf("management failure mistaken for model failure: %+v", failure)
		}
	}
}

func TestRecoveryVerifyWrappedError(t *testing.T) {
	for _, tc := range []struct {
		name, raw, code string
		status          int
		invalid, manual bool
	}{
		{"text_body", "API returned 401: unauthorized at-secret", "credential_invalid", 401, true, false},
		{"wrapped_sub2_token_revoked", "Token revoked (401): Encountered invalidated oauth token for user, failing request", "credential_invalid", 401, true, false},
		{"revoked_wrong_status", "Token revoked (503): at-secret", "probe_failed", 0, false, false},
		{"revoked_missing_colon", "Token revoked (401) at-secret", "probe_failed", 0, false, false},
		{"revoked_embedded_prefix", "failure: Token revoked (401): at-secret", "probe_failed", 0, false, false},
		{"revoked_malformed_status", "Token revoked (0401): at-secret", "probe_failed", 0, false, false},
		{"empty_body", "API returned 401:", "credential_invalid", 401, true, false},
		{"subscription without code", "API returned 402: Payment Required", "probe_failed", 402, false, false},
		{"deactivated workspace", `API returned 402: {"error":{"code":"deactivated_workspace"}}`, "deactivated_workspace", 402, false, true},
		{"other_billing_reason", `API returned 402: {"error":{"code":"insufficient_quota"}}`, "probe_failed", 402, false, false},
		{"no_space_body", "API returned 401:unauthorized", "credential_invalid", 401, true, false},
		{"disabled", `API returned 401: {"error":{"code":"account_disabled","status":503}}`, "account_disabled", 401, false, false},
		{"body_status_ignored", `API returned 401: {"status":503,"status_code":502,"error":{"status":429,"status_code":403}}`, "credential_invalid", 401, true, false},
		{"body_cannot_create_401", `API returned 503: {"status":401,"error":{"status_code":401}}`, "upstream_error", 503, false, false},
		{"wrong_prefix", "HTTP 401: at-secret", "probe_failed", 0, false, false},
		{"embedded_prefix", "failure: API returned 401: at-secret", "probe_failed", 0, false, false},
		{"missing_colon", "API returned 401 at-secret", "probe_failed", 0, false, false},
		{"four_digits", "API returned 0401: at-secret", "probe_failed", 0, false, false},
		{"suffix_digit", "API returned 4010: at-secret", "probe_failed", 0, false, false},
		{"signed_status", "API returned +401: at-secret", "probe_failed", 0, false, false},
		{"low_status", "API returned 099: at-secret", "probe_failed", 0, false, false},
		{"high_status", "API returned 600: at-secret", "probe_failed", 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := json.Marshal(map[string]any{"type": "error", "error": tc.raw})
			if err != nil {
				t.Fatal(err)
			}
			failure := recoveryProbeEventError(payload)
			if failure.Code != tc.code || failure.HTTPStatus != tc.status || failure.CredentialInvalid != tc.invalid || failure.RequiresAction != tc.manual || strings.Contains(failure.Error(), "at-secret") {
				t.Fatalf("wrong or unsafe classification: %+v", failure)
			}
		})
	}
}

func TestRecoveryVerifyWrappedConcurrency503(t *testing.T) {
	const message = `authentication failed (status=503): {"error":"Too many concurrent requests"}`
	for _, tc := range []struct {
		name, message, errorType, nestedCode, explicitCode, want string
		status                                                   int
		invalid, manual                                          bool
	}{
		{"known_wrapper", message, "authentication_error", "", "", "upstream_error", 401, false, false},
		{"inner_json_whitespace", "authentication failed (status=503): { \"error\" : \"Too many concurrent requests\" }", "authentication_error", "", "", "upstream_error", 401, false, false},
		{"revoked", message, "authentication_error", "token_revoked", "", "credential_invalid", 401, true, false},
		{"invalidated", message, "authentication_error", "token_invalidated", "", "credential_invalid", 401, true, false},
		{"disabled", message, "authentication_error", "account_disabled", "", "account_disabled", 401, false, false},
		{"workspace", message, "authentication_error", "deactivated_workspace", "", "deactivated_workspace", 401, false, true},
		{"explicit_revoked", message, "authentication_error", "", "token_revoked", "credential_invalid", 401, true, false},
		{"explicit_workspace", message, "authentication_error", "", "deactivated_workspace", "deactivated_workspace", 401, false, true},
		{"other_401", `authentication failed (status=401): {"error":"Too many concurrent requests"}`, "authentication_error", "", "", "credential_invalid", 401, true, false},
		{"other_503", `authentication failed (status=503): {"error":"invalid credentials"}`, "authentication_error", "", "", "credential_invalid", 401, true, false},
		{"embedded_message", "at-secret " + message, "authentication_error", "", "", "credential_invalid", 401, true, false},
		{"malformed_json", `authentication failed (status=503): {"error":"Too many concurrent requests"`, "authentication_error", "", "", "credential_invalid", 401, true, false},
		{"trailing_text", message + " at-secret", "authentication_error", "", "", "credential_invalid", 401, true, false},
		{"inner_code", `authentication failed (status=503): {"error":"Too many concurrent requests","code":"token_revoked"}`, "authentication_error", "", "", "credential_invalid", 401, true, false},
		{"wrong_type", message, "permission_error", "", "", "credential_invalid", 401, true, false},
		{"wrong_outer_status", message, "authentication_error", "", "", "credential_invalid", 403, true, false},
	} {
		for _, wrapped := range []bool{false, true} {
			form := "structured"
			if wrapped {
				form = "sub2_string"
			}
			t.Run(tc.name+"/"+form, func(t *testing.T) {
				nested := map[string]any{"type": tc.errorType, "code": nil, "message": tc.message}
				if tc.nestedCode != "" {
					nested["code"] = tc.nestedCode
				}
				event := map[string]any{"type": "error", "status": tc.status, "error": nested, "retry_after": 120}
				if tc.explicitCode != "" {
					event["code"] = tc.explicitCode
				}
				if wrapped {
					body, err := json.Marshal(map[string]any{"error": nested})
					if err != nil {
						t.Fatal(err)
					}
					event["error"] = "API returned " + strconv.Itoa(tc.status) + ": " + string(body)
				}
				payload, err := json.Marshal(event)
				if err != nil {
					t.Fatal(err)
				}
				failure := classifyRecoveryError(readRecoveryProbeEvents(strings.NewReader("data: " + string(payload) + "\n\n")))
				if failure.Code != tc.want || failure.CredentialInvalid != tc.invalid || failure.RequiresAction != tc.manual || failure.HTTPStatus != tc.status || failure.RetryAfterSeconds != 120 {
					t.Fatalf("classification=%+v", failure)
				}
				if strings.Contains(failure.Error(), "at-secret") || strings.Contains(failure.Error(), "Too many concurrent requests") {
					t.Fatal("probe classification leaked upstream message")
				}
			})
		}
	}
	for _, body := range []string{
		`{"code":"token_revoked","error":{"type":"authentication_error","message":"authentication failed (status=503): {\"error\":\"Too many concurrent requests\"}"}}`,
		`{"error_code":"token_revoked","error":{"type":"authentication_error","message":"authentication failed (status=503): {\"error\":\"Too many concurrent requests\"}"}}`,
		`{"error":{"type":"authentication_error","message":"Unauthorized"},"echo":"authentication failed (status=503): {\"error\":\"Too many concurrent requests\"}"}`,
	} {
		payload, err := json.Marshal(map[string]any{"type": "error", "error": "API returned 401: " + body})
		if err != nil {
			t.Fatal(err)
		}
		if failure := recoveryProbeEventError(payload); failure.Code != "credential_invalid" || !failure.CredentialInvalid {
			t.Fatalf("explicit code or echoed text bypassed credential failure: %+v", failure)
		}
	}
}

func TestWorkspaceAvailabilityRecoveryProbePaymentRequired(t *testing.T) {
	failure := recoveryProbeEventError([]byte(`{"type":"error","error":{"code":"payment_required","status":402}}`))
	if failure.Code != "payment_required" || failure.HTTPStatus != http.StatusPaymentRequired || accountDeactivationConfirmed(failure.Code) {
		t.Fatalf("payment-required probe = %+v", failure)
	}
	for _, payload := range []string{
		`{"type":"error","status":402}`,
		`{"type":"error","error":{"status":402}}`,
	} {
		failure := recoveryProbeEventError([]byte(payload))
		if accountDeactivationConfirmed(failure.Code) {
			t.Fatalf("unstructured 402 became official evidence: %+v", failure)
		}
	}
}

func TestRecoveryRetryBackoff(t *testing.T) {
	failure := &recoveryOperationError{Code: "network_error"}
	if recoveryRetryDelay(failure, 0) != time.Minute || recoveryRetryDelay(failure, 3) != 8*time.Minute || recoveryRetryDelay(failure, 100) != time.Hour {
		t.Fatal("network backoff must grow with a bounded delay, without a hard stop")
	}
	failure.Code, failure.RetryAfterSeconds = "rate_limited", 7200
	if recoveryRetryDelay(failure, 0) != 2*time.Hour {
		t.Fatal("Retry-After was ignored")
	}
}

func TestRecoveryRetryAfterDurationDoesNotOverflow(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	if got := recoveryRetryAfterDuration(maxInt); got <= 0 {
		t.Fatalf("large Retry-After wrapped to %s", got)
	}
	if got := recoveryRetryDelay(&recoveryOperationError{Code: "rate_limited", RetryAfterSeconds: maxInt}, 0); got < time.Hour {
		t.Fatalf("large Retry-After shortened to %s", got)
	}
	if got := recoveryRetryAfterDuration(-1); got != 0 {
		t.Fatalf("negative Retry-After = %s, want 0", got)
	}
}

func TestRecoveryLoginHTTP4xxRequiresAction(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, 499} {
		failure := classifyRecoveryLoginInfo(login.LoginErrorInfo{Code: login.LoginErrorAuthHTTPStatus, HTTPStatus: status}, 0)
		if failure.Code != "login_required" || !failure.RequiresAction || failure.HTTPStatus != status {
			t.Fatalf("HTTP %d classified as %+v, want manual login_required", status, failure)
		}
	}
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{name: "rate limited", status: http.StatusTooManyRequests, code: "rate_limited"},
		{name: "server error", status: http.StatusBadGateway, code: "upstream_error"},
		{name: "challenge", status: http.StatusForbidden, code: "challenge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := login.LoginErrorInfo{Code: login.LoginErrorAuthHTTPStatus, HTTPStatus: tc.status}
			if tc.code == "challenge" {
				info.Code = login.LoginErrorCloudflareChallenge
			}
			failure := classifyRecoveryLoginInfo(info, 0)
			if failure.Code != tc.code || failure.RequiresAction {
				t.Fatalf("HTTP %d (%s) classified as %+v", tc.status, tc.name, failure)
			}
		})
	}
	for _, code := range []string{"invalid_grant", "access_denied", login.LoginErrorOAuth, login.LoginErrorTokenExchange, login.LoginErrorUnexpectedPage} {
		failure := classifyRecoveryLoginInfo(login.LoginErrorInfo{Code: code}, 0)
		if failure.Code != "login_required" || !failure.RequiresAction {
			t.Fatalf("deterministic login code %q classified as %+v, want manual handling", code, failure)
		}
	}
	pageTimeout := classifyRecoveryLoginInfo(login.LoginErrorInfo{Code: login.LoginErrorUnexpectedPage, Retryable: true}, 0)
	if pageTimeout.Code != "auth_page_timeout" || pageTimeout.RequiresAction || recoveryRetryDelay(pageTimeout, 0) != 5*time.Minute || recoveryRetryDelay(pageTimeout, 1) != 10*time.Minute {
		t.Fatalf("transient page timeout was not scheduled with login backoff: %+v", pageTimeout)
	}
	pageHTTP4xx := classifyRecoveryLoginInfo(login.LoginErrorInfo{Code: login.LoginErrorUnexpectedPage, Retryable: true, HTTPStatus: http.StatusForbidden}, 0)
	if pageHTTP4xx.Code != "login_required" || !pageHTTP4xx.RequiresAction {
		t.Fatalf("explicit auth rejection was retried: %+v", pageHTTP4xx)
	}
	deletedPage := classifyRecoveryLoginInfo(login.LoginErrorInfo{Code: "account_deleted", AccountStatus: "deleted"}, 0)
	if deletedPage.Code != "account_unavailable" || !deletedPage.RequiresAction {
		t.Fatalf("deleted account was retried: %+v", deletedPage)
	}
	challenge := classifyRecoveryLoginInfo(login.LoginErrorInfo{Code: login.LoginErrorCloudflareChallenge, HTTPStatus: http.StatusForbidden}, 37)
	if challenge.Code != "challenge" || challenge.RetryAfterSeconds != 37 || challenge.RequiresAction {
		t.Fatalf("challenge Retry-After lost: %+v", challenge)
	}
}

func recoveryVerifyDetailFixture() map[string]any {
	return map[string]any{
		"id": float64(42), "platform": "openai", "type": "oauth", "status": "active", "error_message": "",
		"credentials":        map[string]any{"email": "recover@example.test", "chatgpt_account_id": "workspace"},
		"credentials_status": map[string]any{"has_access_token": true, "has_refresh_token": true},
		"extra":              map[string]any{"kkai_auth_import": map[string]any{"source_account_id": float64(7)}},
	}
}

func TestRecoveryVerifyActualDTO(t *testing.T) {
	account := store.Account{Email: "recover@example.test", ChatGPTAccountID: "workspace"}
	for _, tc := range []struct {
		name       string
		change     func(map[string]any)
		identityOK bool
		readyOK    bool
	}{
		{"ready", func(map[string]any) {}, true, true},
		{"error_can_reauthorize", func(d map[string]any) { d["status"] = "error" }, true, false},
		{"missing_status", func(d map[string]any) { delete(d, "status") }, true, false},
		{"error_message", func(d map[string]any) { d["error_message"] = "401" }, true, false},
		{"missing_credentials_status", func(d map[string]any) { delete(d, "credentials_status") }, true, false},
		{"missing_rt", func(d map[string]any) { delete(d["credentials_status"].(map[string]any), "has_refresh_token") }, true, false},
		{"false_at", func(d map[string]any) { d["credentials_status"].(map[string]any)["has_access_token"] = false }, true, false},
		{"missing_type", func(d map[string]any) { delete(d, "type") }, false, false},
		{"wrong_platform", func(d map[string]any) { d["platform"] = "anthropic" }, false, false},
		{"wrong_identity", func(d map[string]any) { d["credentials"].(map[string]any)["email"] = "other@example.test" }, false, false},
		{"previous_workspace", func(d map[string]any) { d["credentials"].(map[string]any)["chatgpt_account_id"] = "other" }, true, false},
		{"missing_marker", func(d map[string]any) { delete(d, "extra") }, false, false},
		{"synthetic", func(d map[string]any) { d["extra"].(map[string]any)["synthetic_ui_test"] = true }, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail := recoveryVerifyDetailFixture()
			tc.change(detail)
			if err := verifySub2RecoveryIdentity(detail, 42, 7, account); (err == nil) != tc.identityOK {
				t.Fatalf("identity error=%v want success=%v", err, tc.identityOK)
			}
			if err := verifySub2RecoveryDetail(detail, 42, 7, account); (err == nil) != tc.readyOK {
				t.Fatalf("ready error=%v want success=%v", err, tc.readyOK)
			}
		})
	}
}

func TestRecoveryVerifyExternalAssociation(t *testing.T) {
	account := store.Account{Email: "recover@example.test", ChatGPTAccountID: "workspace"}
	binding := store.Sub2Import{AccountID: 7, Sub2AccountID: 42, State: "imported", OperationID: "linked-verified"}
	detail := recoveryVerifyDetailFixture()
	delete(detail, "extra")
	if err := verifySub2RecoveryDetail(detail, 42, 7, account, binding); err != nil {
		t.Fatalf("verified external association rejected: %v", err)
	}
	if err := verifySub2RecoveryIdentity(detail, 42, 7, account); err == nil {
		t.Fatal("missing local association accepted")
	}
	detail["extra"] = map[string]any{"kkai_auth_import": map[string]any{"source_account_id": float64(8)}}
	if err := verifySub2RecoveryIdentity(detail, 42, 7, account, binding); err == nil {
		t.Fatal("foreign import marker accepted")
	}
	delete(detail, "extra")
	detail["credentials"].(map[string]any)["chatgpt_account_id"] = "different-workspace"
	if err := verifySub2RecoveryIdentity(detail, 42, 7, account, binding); err != nil {
		t.Fatalf("workspace change prevented recovery of the bound account: %v", err)
	}
	if err := verifySub2RecoveryDetail(detail, 42, 7, account, binding); err == nil {
		t.Fatal("post-apply workspace mismatch accepted")
	}
}

func TestRecoveryVerifyUpdatedMetadata(t *testing.T) {
	account := store.Account{Email: "recover@example.test", ChatGPTAccountID: "personal-workspace", PlanType: "free", ExpiresAt: 2100000000}
	for _, field := range []string{"organization_id", "plan_type", "expires_at"} {
		t.Run(field, func(t *testing.T) {
			detail := recoveryVerifyDetailFixture()
			credentials := detail["credentials"].(map[string]any)
			credentials["chatgpt_account_id"], credentials["organization_id"], credentials["plan_type"], credentials["expires_at"] = account.ChatGPTAccountID, "", account.PlanType, float64(account.ExpiresAt)
			if err := verifySub2RecoveryDetail(detail, 42, 7, account); err != nil {
				t.Fatalf("correct updated metadata rejected: %v", err)
			}
			credentials[field] = "previous-value"
			if err := verifySub2RecoveryDetail(detail, 42, 7, account); err == nil {
				t.Fatalf("stale %s accepted", field)
			}
		})
	}
}

func TestRecoveryLoginMailboxTimeout(t *testing.T) {
	info := login.LoginErrorInfo{Stage: login.LoginStageEmail, Code: login.EmailCodeWaitTimeout, Message: "private@example.test 123456"}
	failure := classifyRecoveryLoginInfo(info, 0)
	if failure.Code != login.EmailCodeWaitTimeout || !failure.RequiresAction || strings.Contains(failure.Error(), "private") || !strings.Contains(failure.Error(), "收码") || !manualLoginRetryAllowed(failure.Code) {
		t.Fatal("timeout should allow only manual action", failure)
	}
	info.Message = "邮箱验证码超时，收码接口最后返回 404。请核对收码地址和邮箱绑定"
	failure = classifyRecoveryLoginInfo(info, 0)
	if failure.Error() != info.Message || failure.HTTPStatus != 0 {
		t.Fatal("mailbox 404 is not an upstream account failure", failure)
	}
	f := newRecoveryFixture(t, true)
	f.service.recordRecoveryFailure(f.task, store.RecoveryLoggingIn, failure)
	task := f.state(t)
	if task.RetryAction != "manual" || task.ManualAction != info.Message || task.NextRetryAt != nil {
		t.Fatalf("lost manual reason %s %s", task.RetryAction, task.ManualAction)
	}
	a := store.Account{LastErrorCode: login.EmailCodeWaitTimeout, LastError: "等待本次登录的新邮箱验证码超时"}
	normalizeHistoryLoginFailure(&a)
	if !strings.Contains(a.LastError, "手动重试") {
		t.Fatal("no guidance for legacy rows")
	}
}
