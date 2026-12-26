package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mxschmitt/playwright-go"
)

type emailCodeURLContextKey struct{}
type manualEmailCodeContextKey struct{}

const mailboxValidationURL = "https://auth.openai.com/api/accounts/email-otp/validate"

const codexConsentPath = "/sign-in-with-chatgpt/codex/consent"

const mailboxWaitTimeout = 120 * time.Second
const manualEmailCodeWait = 5 * time.Minute

// WithManualEmailCode connects an interactive caller to the existing challenge.
// The callback runs on the email form if no endpoint was supplied or polling timed out.
func WithManualEmailCode(ctx context.Context, read func(context.Context) (string, error)) context.Context {
	return context.WithValue(ctx, manualEmailCodeContextKey{}, read)
}

// WithoutEmailVerification makes a caller stop on the existing email-required
// classification instead of polling a saved mailbox or waiting for user input.
func WithoutEmailVerification(ctx context.Context) context.Context {
	return WithManualEmailCode(WithEmailCodeURL(ctx, ""), nil)
}

// ManualEmailCodeBudget is additional time reserved for interactive entry.
func ManualEmailCodeBudget(ctx context.Context) time.Duration {
	if manualEmailCodeReader(ctx) != nil {
		return manualEmailCodeWait
	}
	return 0
}

func manualEmailCodeReader(ctx context.Context) func(context.Context) (string, error) {
	read, _ := ctx.Value(manualEmailCodeContextKey{}).(func(context.Context) (string, error))
	return read
}

type mailboxChallenge struct {
	endpoint        string
	firstReceivedAt int64
	waitUntil       time.Time
	submitted       bool
	submittedFrom   string
	accepted        bool
	continueAfter   time.Time
	continuation    string
}

// The browser already submitted a fresh code. This observes only the issuer's
// response to that form submission, without replaying the validation request.
func observeMailboxValidation(page playwright.Page, profile oauthProfile, state string) <-chan string {
	result := make(chan string, 1)
	page.OnResponse(func(response playwright.Response) {
		if response.URL() != mailboxValidationURL || response.Status() != http.StatusOK {
			return
		}
		request := response.Request()
		if request.Method() != http.MethodPost || request.Frame() != page.MainFrame() {
			return
		}
		contentType, _ := response.HeaderValue("content-type")
		if !strings.Contains(strings.ToLower(contentType), "application/json") {
			return
		}
		go func() {
			body, err := response.Body()
			if err != nil {
				return
			}
			continuation, accepted := mailboxContinuation(body, profile, state)
			if !accepted {
				return
			}
			select {
			case result <- continuation:
			default:
			}
		}()
	})
	return result
}

func mailboxContinuation(body []byte, profile oauthProfile, state string) (string, bool) {
	var response *struct {
		ContinueURL string          `json:"continue_url"`
		Success     *bool           `json:"success"`
		Error       json.RawMessage `json:"error"`
	}
	if len(body) > 32<<10 || json.Unmarshal(body, &response) != nil || response == nil ||
		response.Success != nil && !*response.Success || len(response.Error) != 0 && string(response.Error) != "null" {
		return "", false
	}
	if response.ContinueURL == "" {
		return "", true
	}
	if _, err := profile.callbackCode(response.ContinueURL, state); err == nil {
		return response.ContinueURL, true
	}
	base := &url.URL{Scheme: "https", Host: "auth.openai.com"}
	target, err := base.Parse(response.ContinueURL)
	if err != nil || target.Scheme != base.Scheme || target.Host != base.Host || target.User != nil || target.Fragment != "" {
		return "", true
	}
	// Only known browser screens are eligible. In particular, never navigate
	// to an unrelated origin, an API path, or an unvalidated local callback.
	if target.Path == "/log-in/password" || strings.HasPrefix(target.Path, "/mfa-challenge/") ||
		profile == codexOAuth && target.Path == codexConsentPath {
		return target.String(), true
	}
	return "", true
}

func (m *mailboxChallenge) waitFailure(page playwright.Page, failure error) error {
	if !m.accepted || errors.Is(failure, context.Canceled) {
		return authPageWaitFailure(page, failure)
	}
	return &authRejectionError{Code: "email_oauth_continuation_timeout", Stage: "oauth", Message: "邮箱验证码已提交并获确认，但 OAuth 授权流程未完成"}
}

// NormalizeEmailCodeURL accepts the mailbox API format used by the login
// import file. Keep this endpoint narrow because it is fetched from a login
// flow and must not become an arbitrary server side request proxy.
func NormalizeEmailCodeURL(raw string) (string, error) {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, `https\://`, `https://`))
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "api.icmail.pro") || u.Port() != "" || u.Path != "/api/free/v4/getcode" || u.User != nil || u.Fragment != "" || strings.TrimSpace(u.Query().Get("id")) == "" {
		return "", ErrUnsupportedEmailCodeURL
	}
	return u.String(), nil
}

var ErrUnsupportedEmailCodeURL = errors.New("自动收码仅支持 https://api.icmail.pro/api/free/v4/getcode")

func WithEmailCodeURL(ctx context.Context, raw string) context.Context {
	url, err := NormalizeEmailCodeURL(raw)
	if err != nil {
		url = ""
	}
	return context.WithValue(ctx, emailCodeURLContextKey{}, url)
}

func emailCodeURLFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	url, _ := ctx.Value(emailCodeURLContextKey{}).(string)
	return url
}

func emailVerificationActive(page playwright.Page) bool {
	if page == nil {
		return false
	}
	u, err := url.Parse(page.URL())
	return err == nil && u.Scheme == "https" && u.Host == "auth.openai.com" && authVerificationKind(page, u.Path) == "email"
}

// An upstream email-required response may precede the rendered code input.
// Keep the flow alive only for this solvable challenge. The code is obtained
// only after the trusted page provides positive evidence.
func canHandleMailboxChallenge(ctx context.Context, page playwright.Page, failure error) bool {
	if failure == nil || (emailCodeURLFromContext(ctx) == "" && manualEmailCodeReader(ctx) == nil) || ctx.Err() != nil {
		return false
	}
	if errors.Is(failure, ErrCloudflareChallenge) {
		return false
	}
	if status, ok := AuthHTTPStatus(failure); ok && status != 400 && status != 401 && status != 403 {
		return false
	}
	info := DescribeError(authFailureWithPage(page, failure))
	return info.Code == LoginErrorEmailVerificationRequired && info.AccountStatus == ""
}

func (m *mailboxChallenge) checkPage(ctx context.Context, page playwright.Page) (bool, error) {
	// Classify the page once. The email form can appear between two reads
	// during navigation; the same evidence must select polling or rejection.
	failure := accountRejectionOnPage(page)
	var rejection *authRejectionError
	read := manualEmailCodeReader(ctx)
	if (m.endpoint == "" && read == nil) || !errors.As(failure, &rejection) || rejection.Code != LoginErrorEmailVerificationRequired {
		return false, failure
	}
	if m.submitted {
		if rejection := submittedEmailCodeRejection(page); rejection != nil {
			return true, rejection
		}
		return true, nil
	}
	var code string
	var receivedAt int64
	if m.endpoint != "" {
		if m.waitUntil.IsZero() {
			m.waitUntil = time.Now().Add(mailboxWaitTimeout)
			emitProgress(ctx, "email", "正在等待邮箱验证码")
		}
		var err error
		code, receivedAt, err = waitEmailVerificationCode(ctx, page, m.endpoint, m.firstReceivedAt, m.waitUntil)
		if err == nil {
			read = nil
		} else if read == nil || !errors.As(err, &rejection) || rejection.Code != EmailCodeWaitTimeout || ctx.Err() != nil || !emailVerificationActive(page) {
			return true, err
		}
	}
	if read != nil && emailVerificationActive(page) {
		challengeURL := page.URL()
		manualCtx, cancel := context.WithTimeout(ctx, manualEmailCodeWait)
		defer cancel()
		var err error
		code, err = read(manualCtx)
		if err != nil || manualCtx.Err() != nil {
			if errors.Is(manualCtx.Err(), context.Canceled) {
				return true, context.Canceled
			}
			return true, &authRejectionError{Code: "email_manual_entry_timeout", Stage: LoginStageEmail, Message: "等待手填邮箱验证码结束，本次登录已关闭"}
		}
		if page.URL() != challengeURL || !emailVerificationActive(page) {
			return true, &authRejectionError{Code: "email_challenge_expired", Stage: LoginStageEmail, Message: "当前邮箱验证页已失效，请重新登录"}
		}
		receivedAt = time.Now().Unix()
	}
	if code == "" || !emailVerificationActive(page) {
		return false, nil
	}
	input := page.Locator(authCodeInputSelector).First()
	if count, countErr := input.Count(); countErr != nil || count == 0 {
		return true, nil
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if err := input.Fill(code); err != nil {
		return true, fmt.Errorf("填写邮箱验证码失败: %w", err)
	}
	button, count, err := findAuthActionButton(page)
	if err != nil {
		return true, fmt.Errorf("提交邮箱验证码失败: %w", err)
	}
	if count == 0 {
		return true, errors.New("提交邮箱验证码失败：未找到验证按钮")
	}
	m.submittedFrom = page.URL()
	if err := button.Click(playwright.LocatorClickOptions{Timeout: playwright.Float(10000)}); err != nil {
		return true, fmt.Errorf("提交邮箱验证码失败: %w", err)
	}
	m.submitted = true
	m.firstReceivedAt = receivedAt + 1
	return true, nil
}

func (m *mailboxChallenge) submissionRejection(failure error) error {
	if !m.submitted || errors.Is(failure, ErrCloudflareChallenge) {
		return nil
	}
	var status *authHTTPStatusError
	if !errors.As(failure, &status) || status.Path != strings.TrimPrefix(mailboxValidationURL, "https://") ||
		(status.Status != http.StatusUnauthorized && status.Status != http.StatusBadRequest) ||
		accountStatusForAuthError(status.UpstreamCode, status.Message) != "" {
		return nil
	}
	return errors.Join(failure, verificationRejection(LoginErrorVerificationCodeRejected, LoginStageEmail))
}

const EmailCodeWaitTimeout = "email_code_wait_timeout"

const mailboxTimeoutDefault = "等待新邮箱验证码超时，请检查收码接口和邮件投递后手动重试"

// Only fixed, local reasons can reach account history. The observation is
// from the final poll, not proof of whether a message was sent or delivered.
var mailboxTimeoutMessages = map[string]string{
	"old_message":         "邮箱验证码超时，最后一次只查到旧邮件。请确认新邮件投递和收件时间",
	"waiting_for_code":    "邮箱验证码超时，最后一次查询未返回验证码。请检查收件箱和垃圾邮件",
	"request_error":       "邮箱验证码超时，最后一次收码请求失败。请检查接口连通性后手动重试",
	"http_404":            "邮箱验证码超时，收码接口最后返回 404。请核对收码地址和邮箱绑定",
	"http_429":            "邮箱验证码超时，收码接口最后返回 429。请等待限流解除后手动重试",
	"invalid_response":    "邮箱验证码超时，收码接口最后返回的格式无效。请检查接口响应格式",
	"missing_received_at": "邮箱验证码超时，最后一次查询缺少有效收件时间。请检查接口时间字段",
}

// SafeMailboxTimeoutMessage also handles old rows without a poll result.
func SafeMailboxTimeoutMessage(message string) string {
	for _, allowed := range mailboxTimeoutMessages {
		if message == allowed {
			return allowed
		}
	}
	return mailboxTimeoutDefault
}

func mailboxWaitError(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	return &authRejectionError{Code: EmailCodeWaitTimeout, Stage: LoginStageEmail, Message: mailboxTimeoutDefault}
}

func submittedEmailCodeRejection(page playwright.Page) error {
	alert := page.Locator("[role='alert']:visible, [aria-live='assertive']:visible, [data-testid='error-message']:visible").First()
	visible, err := alert.IsVisible()
	if err != nil || !visible {
		return nil
	}
	text, err := alert.InnerText(playwright.LocatorInnerTextOptions{Timeout: playwright.Float(1000)})
	if err != nil {
		return nil
	}
	text = strings.ToLower(strings.Join(strings.Fields(text), " "))
	if containsAny(text, []string{"incorrect code", "invalid code", "code is incorrect", "code is invalid", "验证码错误", "验证码不正确"}) {
		return verificationRejection(LoginErrorVerificationCodeRejected, LoginStageEmail)
	}
	return nil
}

func waitEmailVerificationCode(ctx context.Context, page playwright.Page, endpoint string, firstReceivedAt int64, deadline time.Time) (_ string, _ int64, resultErr error) {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	lastResult := "not_requested"
	defer func() {
		var rejection *authRejectionError
		if errors.As(resultErr, &rejection) && rejection.Code == EmailCodeWaitTimeout {
			if hint := mailboxTimeoutMessages[lastResult]; hint != "" {
				rejection.Message = hint
			}
			log.Printf("邮箱验证码轮询超时: last_result=%s", lastResult)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, mailboxWaitError(err)
		}
		if !emailVerificationActive(page) {
			return "", 0, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", 0, mailboxWaitError(context.DeadlineExceeded)
		}
		nextPoll := 2 * time.Second
		requestCtx, cancel := context.WithTimeout(ctx, minDuration(remaining, 5*time.Second))
		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
		if err == nil {
			req.Header.Set("Cache-Control", "no-cache")
			resp, requestErr := client.Do(req)
			lastResult = "request_error"
			if requestErr == nil {
				if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
					nextPoll = max(5*time.Second, parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()))
				}
				code, receivedAt, observation := decodeEmailVerificationCode(resp, firstReceivedAt)
				lastResult = observation
				resp.Body.Close()
				if code != "" {
					cancel()
					return code, receivedAt, nil
				}
			} else if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
		}
		cancel()
		wait := minDuration(nextPoll, time.Until(deadline))
		if wait <= 0 {
			return "", 0, mailboxWaitError(context.DeadlineExceeded)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", 0, mailboxWaitError(ctx.Err())
		case <-timer.C:
		}
	}
}

func decodeEmailVerificationCode(resp *http.Response, firstReceivedAt int64) (string, int64, string) {
	if resp == nil {
		return "", 0, "request_error"
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", 0, fmt.Sprintf("http_%d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if err != nil {
		return "", 0, "invalid_response"
	}
	var payload struct {
		Code       json.RawMessage `json:"code"`
		ReceivedAt int64           `json:"received_at"`
	}
	// received_at is the provider's Unix timestamp in seconds. The API can
	// return its last stored message until delivery of the current challenge.
	if json.Unmarshal(body, &payload) != nil {
		return "", 0, "invalid_response"
	}
	if len(payload.Code) == 0 || string(payload.Code) == "null" {
		return "", 0, "waiting_for_code"
	}
	if payload.ReceivedAt <= 0 {
		return "", 0, "missing_received_at"
	}
	if payload.ReceivedAt < firstReceivedAt {
		return "", 0, "old_message"
	}
	value := strings.TrimSpace(string(payload.Code))
	if strings.HasPrefix(value, `"`) {
		var decoded string
		if json.Unmarshal(payload.Code, &decoded) != nil {
			return "", 0, "invalid_response"
		}
		value = strings.TrimSpace(decoded)
	}
	if len(value) < 4 || len(value) > 10 {
		return "", 0, "invalid_response"
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return "", 0, "invalid_response"
		}
	}
	return value, payload.ReceivedAt, "current_message"
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
