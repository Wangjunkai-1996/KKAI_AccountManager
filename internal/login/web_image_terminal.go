package login

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/accountstate"
)

const webImageUsernameURL = webImageAuthOrigin + "/api/accounts/authorize/continue"

func webImagePersonalAuthURL(raw string) bool {
	switch raw {
	case webImageUsernameURL, webImageAuthOrigin + "/api/accounts/password/verify", webImageAuthOrigin + "/api/accounts/mfa/verify":
		return true
	}
	return false
}

// A new browser context has no previous account. Bind its rejection to the
// username actually submitted by the main frame, including redirects or pages
// without an account identifier. Unrecognized submissions leave it unbound.
func webImageUsernameMatches(body, expected string) bool {
	if len(body) > 16<<10 || strings.TrimSpace(expected) == "" {
		return false
	}
	var payload struct {
		Username json.RawMessage
	}
	if json.Unmarshal([]byte(body), &payload) != nil {
		return false
	}
	var value string
	if json.Unmarshal(payload.Username, &value) != nil {
		var username struct{ Kind, Value string }
		if json.Unmarshal(payload.Username, &username) != nil || username.Kind != "email" {
			return false
		}
		value = username.Value
	}
	return strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(expected))
}

type webImageTerminalError struct {
	error
	email, code string
	httpStatus  int
}

func (e *webImageTerminalError) Unwrap() error { return e.error }

func bindWebImageTerminal(failure error, email string) error {
	if failure == nil || errors.Is(failure, ErrCloudflareChallenge) {
		return failure
	}
	var code, message string
	httpStatus := 0
	var httpErr *authHTTPStatusError
	var rejection *authRejectionError
	if errors.As(failure, &httpErr) {
		if accountstate.IsWorkspaceIssueCode(httpErr.UpstreamCode) || (httpErr.Status != 400 && httpErr.Status != 401 &&
			httpErr.Status != 403 && httpErr.Status != 404 && httpErr.Status != 410) {
			return failure
		}
		if httpErr.webImagePersonalResponse {
			code, message, httpStatus = httpErr.UpstreamCode, httpErr.Message, httpErr.Status
		}
	}
	// An HTML rejection can be joined to a generic HTTP failure. Attribute
	// the official visible message, independently of the failing resource.
	if accountStatusForAuthError(code, message) == "" && errors.As(failure, &rejection) && rejection.webImagePersonalResponse {
		code, message = rejection.Code, rejection.Message
	}
	if accountstate.IsWorkspaceIssueCode(code) {
		return failure
	}
	if accountstate.OfficialStatus(code) == "" {
		if accountStatusForAuthError("", message) != "deleted_or_deactivated" {
			return failure
		}
		code = "deleted_or_deactivated"
	}
	return &webImageTerminalError{error: failure, email: email, code: code, httpStatus: httpStatus}
}

// WebImageTerminal returns evidence only for the exact account in this attempt.
func WebImageTerminal(err error, expectedEmail string) (string, int, bool) {
	var terminal *webImageTerminalError
	if !errors.As(err, &terminal) || strings.TrimSpace(expectedEmail) == "" ||
		!strings.EqualFold(strings.TrimSpace(expectedEmail), strings.TrimSpace(terminal.email)) {
		return "", 0, false
	}
	return terminal.code, terminal.httpStatus, true
}
