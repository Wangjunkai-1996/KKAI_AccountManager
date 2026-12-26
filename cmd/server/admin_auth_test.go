package main

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func testAdmin(t *testing.T) *adminAuth {
	t.Helper()
	salt := make([]byte, 16)
	hash, err := pbkdf2.Key(sha256.New, "fixture-password", salt, 600000, 32)
	if err != nil {
		t.Fatal(err)
	}
	a, err := newAdminAuth(adminConfig{Username: "owner", PasswordHash: "pbkdf2-sha256$600000$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(hash), SessionKey: strings.Repeat("01", 32), Origin: "https://auth.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAdminLoginAndSessionBoundary(t *testing.T) {
	a := testAdmin(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	handler := a.wrap(next)
	request := func(method, path, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, a.config.Origin+path, strings.NewReader(body))
		if method == "POST" {
			r.Header.Set("Origin", a.config.Origin)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	page := request("GET", "/login", "")
	if page.Code != 200 || page.Header().Get("Referrer-Policy") != "same-origin" || !strings.Contains(page.Body.String(), `autocomplete="username"`) || !strings.Contains(page.Body.String(), `autocomplete="current-password"`) {
		t.Fatal("native login form missing")
	}
	csrf := page.Result().Cookies()[0]
	form := url.Values{"username": {"owner"}, "password": {"wrong"}, "csrf": {csrf.Value}}
	if w := request("POST", "/login", form.Encode(), csrf); w.Code != 401 || strings.Contains(w.Body.String(), "wrong") {
		t.Fatal("password rejection failed")
	}
	form.Set("password", "fixture-password")
	if w := request("POST", "/login", form.Encode()); w.Code != 403 {
		t.Fatal("missing CSRF accepted")
	}
	success := request("POST", "/login", form.Encode(), csrf)
	if success.Code != 303 || success.Header().Get("Location") != "/" {
		t.Fatalf("login: %d", success.Code)
	}
	session := success.Result().Cookies()[0]
	if !session.Secure || !session.HttpOnly || session.SameSite != http.SameSiteStrictMode || session.Path != "/" || session.MaxAge != 604800 || session.Domain != "" {
		t.Fatalf("unsafe session properties: %+v", session)
	}
	for _, path := range []string{"/api/relogin-batches", "/api/relogin-batches/1", "/api/relogin-batches/1/cancel", "/api/relogin-batches.js", "/api/history", "/api/history/status?account_ids=1", "/api/history/1/credentials/reveal", "/api/login", "/api/login/stream", "/api/login/email-code", "/api/sub2/import", "/api/account-checks", "/api/account-recovery", "/api/client.js", "/api/account-deliveries/1/retry"} {
		for _, method := range []string{"GET", "POST"} {
			if w := request(method, path, ""); w.Code != 401 || !strings.Contains(w.Body.String(), "admin_auth_required") {
				t.Fatalf("unprotected %s %s: %d", method, path, w.Code)
			}
			if w := request(method, path, "", session); w.Code != 204 {
				t.Fatalf("authenticated %s: %d", path, w.Code)
			}
		}
	}
	if w := request("GET", "/", ""); w.Code != 303 || w.Header().Get("Location") != "/login" {
		t.Fatal("page not redirected")
	}
	for _, path := range []string{"/health", "/ready"} {
		if request("GET", path, "").Code != 204 {
			t.Fatal("probe denied")
		}
	}
	for _, modify := range []func(*http.Request){
		func(r *http.Request) { r.Host = "127.0.0.1" },
		func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
	} {
		r := httptest.NewRequest("POST", a.config.Origin+"/api/login", nil)
		r.Header.Set("Origin", a.config.Origin)
		r.AddCookie(session)
		modify(r)
		r.Header.Set("X-Forwarded-Host", a.host)
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("spoof accepted: %d", w.Code)
		}
	}
	expired, _ := a.ticket("session", time.Now().Add(-time.Second).Unix())
	csrfAsSession, _ := a.ticket("login", time.Now().Add(time.Minute).Unix())
	for _, bad := range []string{session.Value + "x", expired, csrfAsSession} {
		if request("GET", "/api/history", "", &http.Cookie{Name: a.cookieName, Value: bad}).Code != 401 {
			t.Fatal("invalid session accepted")
		}
	}
	config := a.config
	config.Username = "another-owner"
	changed, err := newAdminAuth(config)
	if err != nil || changed.validTicket(session.Value, "session", adminSessionTTL) {
		t.Fatal("credential change did not invalidate session")
	}
	a.limiter = newRateLimiter(1, time.Minute)
	request("POST", "/login", form.Encode(), csrf)
	limited := request("POST", "/login", form.Encode(), csrf)
	if limited.Code != 429 || limited.Header().Get("Retry-After") == "" {
		t.Fatal("login limit missing")
	}
}

func TestAdminConfigurationFailsClosed(t *testing.T) {
	a := testAdmin(t)
	if _, err := loadAdminAuth(""); err == nil {
		t.Fatal("configuration optional")
	}
	path := t.TempDir() + "/admin.json"
	raw, _ := json.Marshal(a.config)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAdminAuth(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAdminAuth(path); err == nil {
		t.Fatal("world-readable secret accepted")
	}
	os.Chmod(path, 0600)
	os.WriteFile(path, append(raw, []byte(`{}`)...), 0600)
	if _, err := loadAdminAuth(path); err == nil {
		t.Fatal("trailing configuration accepted")
	}
	for _, origin := range []string{"http://auth.example.test", "https://auth.example.test/path", "https://user@auth.example.test", "https://auth.example.test?redirect=1"} {
		config := a.config
		config.Origin = origin
		if _, err := newAdminAuth(config); err == nil {
			t.Fatalf("invalid origin %s", origin)
		}
	}
	config := a.config
	config.Origin = "http://127.0.0.1:18082"
	local, err := newAdminAuth(config)
	if err != nil || local.secure || local.cookieName == a.cookieName {
		t.Fatal("local dev cookie invalid")
	}
}
