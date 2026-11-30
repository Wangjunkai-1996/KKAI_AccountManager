package login

import (
	"errors"
	"testing"
)

func TestWebImageTerminalEvidence(t *testing.T) {
	const email = "fixture@example.test"
	const exact = "You do not have an account because it has been deleted or deactivated."
	for _, tt := range []struct {
		body string
		ok   bool
	}{
		{`{"username":{"kind":"email","value":"Fixture@example.test"}}`, true},
		{`{"username":"fixture@example.test"}`, true},
		{`{"username":{"kind":"email","value":"other@example.test"}}`, false},
		{`{"username":{"kind":"phone","value":"fixture@example.test"}}`, false},
		{`{}`, false},
	} {
		if webImageUsernameMatches(tt.body, email) != tt.ok {
			t.Errorf("unexpected username match for %s", tt.body)
		}
	}
	for _, tt := range []struct {
		name    string
		failure error
		code    string
	}{
		{"explicit code", &authHTTPStatusError{webImagePersonalResponse: true, Status: 403, UpstreamCode: "user_deactivated"}, "user_deactivated"},
		{"exact page", &authRejectionError{webImagePersonalResponse: true, Code: "account_unavailable", Message: exact}, "deleted_or_deactivated"},
		{"official visible HTML after failed navigation", errors.Join(&authHTTPStatusError{Status: 403}, &authRejectionError{webImagePersonalResponse: true, Code: "account_unavailable", Message: exact}), "deleted_or_deactivated"},
		{"workspace conflicting with page", errors.Join(&authHTTPStatusError{Status: 403, UpstreamCode: "deactivated_workspace"}, &authRejectionError{webImagePersonalResponse: true, Code: "account_unavailable", Message: exact}), ""},
		{"unattributed unavailable", &authRejectionError{Code: "account_unavailable", Message: exact}, ""},
		{"generic unavailable", &authRejectionError{webImagePersonalResponse: true, Code: "account_unavailable"}, ""},
		{"plain http status", &authHTTPStatusError{webImagePersonalResponse: true, Status: 401}, ""},
		{"workspace", &authHTTPStatusError{webImagePersonalResponse: true, Status: 403, UpstreamCode: "deactivated_workspace", Message: exact}, ""},
		{"other endpoint", &authHTTPStatusError{Status: 403, UpstreamCode: "user_deactivated"}, ""},
		{"transport error", &authHTTPStatusError{webImagePersonalResponse: true, Status: 503, UpstreamCode: "user_deactivated"}, ""},
		{"plain string", errors.New(exact), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := bindWebImageTerminal(tt.failure, email)
			code, _, ok := WebImageTerminal(result, email)
			if ok != (tt.code != "") || code != tt.code {
				t.Fatalf("code=%q accepted=%t", code, ok)
			}
			if _, _, ok := WebImageTerminal(result, "other@example.test"); ok {
				t.Fatal("other email accepted")
			}
		})
	}
}

func TestWebImageTerminalMFA403(t *testing.T) {
	const email = "fixture@example.test"
	const url = "https://auth.openai.com/api/accounts/mfa/verify"
	const message = "You do not have an account because it has been deleted or deactivated."
	for _, tc := range []struct {
		path, code, message string
		terminal            bool
	}{
		{url, "account_deactivated", message, true},
		{url, "invalid_totp", "Invalid verification code", false},
		{url, "", "Forbidden", false},
		{"https://auth.openai.com/api/accounts/workspace/select", "account_deactivated", message, false},
		{"https://example.test/api/accounts/mfa/verify", "account_deactivated", message, false},
	} {
		err := bindWebImageTerminal(&authHTTPStatusError{Status: 403, Stage: LoginStageMFA, UpstreamCode: tc.code,
			Message: tc.message, webImagePersonalResponse: webImagePersonalAuthURL(tc.path)}, email)
		code, status, ok := WebImageTerminal(err, email)
		if ok != tc.terminal || ok && (code != "account_deactivated" || status != 403) {
			t.Fatalf("MFA code %q trusted=%t status=%d", tc.code, ok, status)
		}
	}
}
