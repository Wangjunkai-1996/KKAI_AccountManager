package login

import (
	"context"
	"net/url"
	"strings"
	"testing"
)

func TestWebImageOAuthProfileContract(t *testing.T) {
	verifier := strings.Repeat("v", 64)
	endpoint, err := webImageOAuth.authorizeURL("state-1", verifier)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme != "https" || parsed.Host != "auth.openai.com" || parsed.Path != "/api/accounts/authorize" {
		t.Fatalf("unexpected endpoint: %s", endpoint)
	}
	q := parsed.Query()
	for _, key := range []string{"client_id", "redirect_uri", "audience", "scope", "state", "code_challenge", "nonce"} {
		if key == "nonce" {
			continue
		}
		if q.Get(key) == "" {
			t.Fatalf("missing %s", key)
		}
	}
	if q.Get("client_id") != webImageClientID || q.Get("redirect_uri") != webImageRedirectURI {
		t.Fatalf("wrong web client parameters")
	}
	if _, err := webImageOAuth.callbackCode(webImageRedirectURI+"?state=state-1&code=ok#fragment", "state-1"); err == nil {
		t.Fatal("fragment callback accepted")
	}
	if _, err := webImageOAuth.callbackCode(webImageRedirectURI+"?state=state-1&code=a&code=b", "state-1"); err == nil {
		t.Fatal("duplicate code accepted")
	}
	if _, err := webImageOAuth.callbackCode(webImageRedirectURI+"?state=state-1&code=ok&error=denied", "state-1"); err == nil {
		t.Fatal("conflicting callback accepted")
	}
	req, err := webImageOAuth.tokenRequest(context.Background(), "code", verifier)
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != "POST" || req.URL.String() != webImageToken || req.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("wrong token request: %s %s", req.Method, req.URL)
	}
}
