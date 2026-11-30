package login

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/mxschmitt/playwright-go"
)

type oauthProfile uint8
type oauthProfileKey struct{}

const (
	codexOAuth oauthProfile = iota
	webImageOAuth

	webImageClientID    = "app_2SKx67EdpoN0G6j64rFvigXD"
	webImageAuthOrigin  = "https://auth.openai.com"
	webImageAuthorize   = webImageAuthOrigin + "/api/accounts/authorize"
	webImageToken       = webImageAuthOrigin + "/api/accounts/oauth/token"
	webImageOrigin      = "https://platform.openai.com"
	webImageRedirectURI = webImageOrigin + "/auth/callback"
	webImageUserAgent   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/145.0.0.0 Safari/537.36"
)

// WebImageCredentials deliberately cannot be used to finish a Codex login.
type WebImageCredentials struct {
	AccessToken  string
	RefreshToken string
}

func (s *Service) LoginWebImageWithProxiesContext(ctx context.Context, email, password, totpSecret, proxy, upstream string) (*WebImageCredentials, error) {
	result, err := s.loginForProfile(ctx, webImageOAuth, email, password, totpSecret, proxy, upstream)
	if err != nil {
		return nil, err
	}
	return &WebImageCredentials{AccessToken: result.AccessToken, RefreshToken: result.RefreshToken}, nil
}

func oauthProfileFor(ctx context.Context) oauthProfile {
	profile, _ := ctx.Value(oauthProfileKey{}).(oauthProfile)
	return profile
}

func (p oauthProfile) authorizeURL(state, verifier string) (string, error) {
	challenge := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"response_type":         {"code"},
		"scope":                 {"openid profile email offline_access"},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(challenge[:])},
		"code_challenge_method": {"S256"},
	}
	endpoint := oauthAuthorize
	if p == webImageOAuth {
		nonce, err := randomString(32)
		if err != nil {
			return "", err
		}
		var device [16]byte
		if _, err := rand.Read(device[:]); err != nil {
			return "", err
		}
		device[6], device[8] = device[6]&0x0f|0x40, device[8]&0x3f|0x80
		endpoint = webImageAuthorize
		params.Set("client_id", webImageClientID)
		params.Set("redirect_uri", webImageRedirectURI)
		params.Set("issuer", webImageAuthOrigin)
		params.Set("audience", "https://api.openai.com/v1")
		params.Set("device_id", fmt.Sprintf("%x-%x-%x-%x-%x", device[:4], device[4:6], device[6:8], device[8:10], device[10:]))
		params.Set("screen_hint", "login_or_signup")
		params.Set("max_age", "0")
		params.Set("response_mode", "query")
		params.Set("nonce", nonce)
		params.Set("auth0Client", "eyJuYW1lIjoiYXV0aDAtc3BhLWpzIiwidmVyc2lvbiI6IjEuMjEuMCJ9")
	} else {
		params.Set("client_id", oauthClientID)
		params.Set("redirect_uri", oauthRedirectURI)
		params.Set("id_token_add_organizations", "true")
		params.Set("codex_cli_simplified_flow", "true")
	}
	return endpoint + "?" + params.Encode(), nil
}

func (p oauthProfile) tokenEndpoint() string {
	if p == webImageOAuth {
		return webImageToken
	}
	return oauthToken
}

func (p oauthProfile) tokenRequest(ctx context.Context, code, verifier string) (*http.Request, error) {
	form := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {oauthClientID},
		"code": {code}, "redirect_uri": {oauthRedirectURI}, "code_verifier": {verifier},
	}
	body, contentType := form.Encode(), "application/x-www-form-urlencoded"
	if p == webImageOAuth {
		payload, err := json.Marshal(map[string]string{
			"grant_type": "authorization_code", "client_id": webImageClientID,
			"code": code, "redirect_uri": webImageRedirectURI, "code_verifier": verifier,
		})
		if err != nil {
			return nil, err
		}
		body, contentType = string(payload), "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.tokenEndpoint(), strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if p == webImageOAuth {
		req.Header.Set("User-Agent", webImageUserAgent)
		req.Header.Set("Origin", webImageOrigin)
		req.Header.Set("Referer", webImageOrigin+"/")
	}
	return req, nil
}

func (p oauthProfile) matchesCallback(raw string) bool {
	redirect := oauthRedirectURI
	if p == webImageOAuth {
		redirect = webImageRedirectURI
	}
	target, err := url.Parse(raw)
	return err == nil && target.User == nil && !strings.Contains(raw, "#") &&
		target.Scheme+"://"+target.Host+target.EscapedPath() == redirect
}

func (p oauthProfile) callbackCode(raw, expectedState string) (string, error) {
	if !p.matchesCallback(raw) {
		return "", errors.New("OAuth 回调地址不匹配")
	}
	callback, _ := url.Parse(raw)
	query, err := url.ParseQuery(callback.RawQuery)
	if err != nil || expectedState == "" || len(query["state"]) != 1 || query.Get("state") != expectedState {
		return "", errors.New("OAuth state 校验失败")
	}
	if len(query["code"]) > 1 || len(query["error"]) > 1 || len(query["error_description"]) > 1 ||
		query.Has("code") && query.Has("error") {
		return "", errors.New("OAuth 回调参数冲突")
	}
	if code := query.Get("error"); code != "" {
		normalized := normalizeAuthCode(code)
		if normalized == "" {
			normalized = LoginErrorOAuth
		}
		return "", &authRejectionError{Code: normalized, Message: sanitizeLoginText(query.Get("error_description")), Stage: "oauth", webImagePersonalResponse: p == webImageOAuth}
	}
	if code := query.Get("code"); strings.TrimSpace(code) != "" {
		return code, nil
	}
	return "", errors.New("OAuth 回调缺少 authorization code")
}

func captureWebImageCallback(page playwright.Page, callbacks chan<- string) error {
	// Prevent the browser from also consuming the one-time authorization code.
	return page.Route(webImageRedirectURI+"*", func(route playwright.Route) {
		req := route.Request()
		if !webImageOAuth.matchesCallback(req.URL()) {
			_ = route.Continue()
			return
		}
		if req.Method() == http.MethodGet && req.IsNavigationRequest() {
			select {
			case callbacks <- req.URL():
			default:
			}
		}
		_ = route.Abort()
	})
}

func webImageAuthPage(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.User == nil && u.Scheme == "https" && u.Host == "auth.openai.com"
}
