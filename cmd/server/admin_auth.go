package main

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const adminSessionTTL = 7 * 24 * time.Hour

type adminSessionKey struct{}

//go:embed admin_login.html
var adminLoginHTML string

var adminLoginTemplate = template.Must(template.New("login").Parse(adminLoginHTML))

type adminConfig struct {
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"`
	SessionKey   string `json:"session_key"`
	Origin       string `json:"origin"`
}

type adminAuth struct {
	config                  adminConfig
	salt, passwordHash, key []byte
	host, cookieName        string
	secure                  bool
	limiter                 *rateLimiter
}

func loadAdminAuth(path string) (*adminAuth, error) {
	if path == "" {
		return nil, errors.New("OPENAI_LOGIN_ADMIN_CONFIG must point to a protected administrator configuration")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open administrator configuration")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0137 != 0 || info.Size() > 8192 {
		return nil, errors.New("administrator configuration must be a regular file with mode 0600 or 0640")
	}
	var config adminConfig
	dec := json.NewDecoder(io.LimitReader(f, 8193))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&config); err != nil {
		return nil, errors.New("invalid administrator configuration")
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid administrator configuration")
	}
	return newAdminAuth(config)
}

func newAdminAuth(config adminConfig) (*adminAuth, error) {
	invalid := errors.New("invalid administrator username, password hash, session key or origin")
	u, err := url.Parse(config.Origin)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, invalid
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, invalid
	}
	parts := strings.Split(config.PasswordHash, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" || parts[1] != "600000" ||
		strings.TrimSpace(config.Username) != config.Username || config.Username == "" || len(config.Username) > 128 || strings.IndexFunc(config.Username, unicode.IsControl) >= 0 {
		return nil, invalid
	}
	salt, e1 := hex.DecodeString(parts[2])
	hash, e2 := hex.DecodeString(parts[3])
	key, e3 := hex.DecodeString(config.SessionKey)
	if e1 != nil || e2 != nil || e3 != nil || len(salt) != 16 || len(hash) != 32 || len(key) != 32 {
		return nil, invalid
	}
	// Changing the configured credentials also invalidates existing sessions.
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(config.Username + "\x00" + config.PasswordHash))
	a := &adminAuth{config: config, salt: salt, passwordHash: hash, key: mac.Sum(nil), host: u.Host, secure: u.Scheme == "https", cookieName: "__Host-kkai_auth", limiter: newRateLimiter(10, time.Minute)}
	if !a.secure {
		a.cookieName = "kkai_auth_local"
	}
	return a, nil
}

func (a *adminAuth) ticket(purpose string, expires int64) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	body := strconv.FormatInt(expires, 10) + "." + hex.EncodeToString(nonce[:])
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte(purpose + "\x00" + body))
	return body + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (a *adminAuth) validTicket(value, purpose string, ttl time.Duration) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}
	expires, err := strconv.ParseInt(parts[0], 10, 64)
	now := time.Now().Unix()
	if err != nil || expires <= now || expires > now+int64(ttl/time.Second)+5 {
		return false
	}
	nonce, e1 := hex.DecodeString(parts[1])
	sig, e2 := base64.RawURLEncoding.DecodeString(parts[2])
	if e1 != nil || e2 != nil || len(nonce) != 16 {
		return false
	}
	mac := hmac.New(sha256.New, a.key)
	mac.Write([]byte(purpose + "\x00" + parts[0] + "." + parts[1]))
	return hmac.Equal(sig, mac.Sum(nil))
}

func (a *adminAuth) cookie(name, value string, ttl time.Duration) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", Secure: a.secure, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(ttl / time.Second), Expires: time.Now().Add(ttl)}
}

func (a *adminAuth) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		// Native form POSTs need their same-origin Origin header; no-referrer
		// makes Chromium send an opaque (null) origin for navigations.
		w.Header().Set("Referrer-Policy", "same-origin")
		// Only these read-only, non-secret probes bypass administrator sessions.
		if (r.URL.Path == "/health" || r.URL.Path == "/ready") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			next.ServeHTTP(w, r)
			return
		}
		if r.Host != a.host || (r.Header.Get("Origin") != "" && r.Header.Get("Origin") != a.config.Origin) ||
			r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "请求来源无效", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != a.config.Origin {
			http.Error(w, "请求来源无效", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/login" {
			a.login(w, r)
			return
		}
		cookie, err := r.Cookie(a.cookieName)
		if err != nil || !a.validTicket(cookie.Value, "session", adminSessionTTL) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				respondJSONStatus(w, 401, LoginResponse{Code: "admin_auth_required", Message: "登录已过期，请重新登录管理页面"})
			} else {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
			}
			return
		}
		session := sha256.Sum256([]byte(cookie.Value))
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), adminSessionKey{}, session)))
	})
}

func (a *adminAuth) loginPage(w http.ResponseWriter, status int, message string) {
	token, err := a.ticket("login", time.Now().Add(10*time.Minute).Unix())
	if err != nil {
		http.Error(w, "登录暂不可用", 503)
		return
	}
	http.SetCookie(w, a.cookie(a.cookieName+"_csrf", token, 10*time.Minute))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	_ = adminLoginTemplate.Execute(w, struct{ CSRF, Error string }{token, message})
}

func (a *adminAuth) login(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.loginPage(w, 200, "")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "Method not allowed", 405)
		return
	}
	// ponytail: one bounded limiter for the only administrator, independent of
	// proxy headers. Use trusted-proxy per-client limits only if multiuser is added.
	if delay := a.limiter.reserve("administrator"); delay > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(delay.Seconds())+1))
		a.loginPage(w, 429, "尝试过于频繁，请稍后再试")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if r.ParseForm() != nil {
		a.loginPage(w, 400, "登录表单无效")
		return
	}
	csrf, err := r.Cookie(a.cookieName + "_csrf")
	if err != nil || subtle.ConstantTimeCompare([]byte(csrf.Value), []byte(r.PostForm.Get("csrf"))) != 1 || !a.validTicket(csrf.Value, "login", 10*time.Minute) {
		a.loginPage(w, 403, "页面已过期，请重新提交登录")
		return
	}
	password := r.PostForm.Get("password")
	if len(password) > 1024 {
		a.loginPage(w, 400, "登录表单无效")
		return
	}
	hash, err := pbkdf2.Key(sha256.New, password, a.salt, 600000, 32)
	username := sha256.Sum256([]byte(r.PostForm.Get("username")))
	expected := sha256.Sum256([]byte(a.config.Username))
	if err != nil || subtle.ConstantTimeCompare(hash, a.passwordHash)&subtle.ConstantTimeCompare(username[:], expected[:]) != 1 {
		a.loginPage(w, 401, "用户名或密码不正确")
		return
	}
	token, err := a.ticket("session", time.Now().Add(adminSessionTTL).Unix())
	if err != nil {
		http.Error(w, "登录暂不可用", 503)
		return
	}
	http.SetCookie(w, a.cookie(a.cookieName, token, adminSessionTTL))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
