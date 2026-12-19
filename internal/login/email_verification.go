package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mxschmitt/playwright-go"
)

type emailCodeURLContextKey struct{}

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
		return "", errors.New("邮箱验证码接口必须是 https://api.icmail.pro/api/free/v4/getcode")
	}
	return u.String(), nil
}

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
// Keep the flow alive only for this solvable challenge; the actual code is
// fetched and filled only after the trusted page provides positive evidence.
func canHandleMailboxChallenge(ctx context.Context, page playwright.Page, failure error) bool {
	if failure == nil || emailCodeURLFromContext(ctx) == "" || ctx.Err() != nil {
		return false
	}
	info := DescribeError(authFailureWithPage(page, failure))
	return info.Code == LoginErrorEmailVerificationRequired && info.AccountStatus == ""
}

func handleEmailVerification(ctx context.Context, page playwright.Page, codeURL string, submitted *bool, deadline time.Time) (bool, error) {
	if strings.TrimSpace(codeURL) == "" || !emailVerificationActive(page) {
		return false, nil
	}
	if *submitted {
		if rejection := submittedEmailCodeRejection(page); rejection != nil {
			return true, rejection
		}
		return true, nil
	}
	emitProgress(ctx, "email", "正在等待邮箱验证码")
	code, err := waitEmailVerificationCode(ctx, page, codeURL, deadline)
	if err != nil {
		return true, err
	}
	if code == "" {
		return false, nil
	}
	input := page.Locator(authCodeInputSelector).First()
	if count, countErr := input.Count(); countErr != nil || count == 0 {
		return true, nil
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
	if err := button.Click(playwright.LocatorClickOptions{Timeout: playwright.Float(10000)}); err != nil {
		return true, fmt.Errorf("提交邮箱验证码失败: %w", err)
	}
	*submitted = true
	return true, nil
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

func waitEmailVerificationCode(ctx context.Context, page playwright.Page, endpoint string, deadline time.Time) (string, error) {
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if !emailVerificationActive(page) {
			return "", nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", fmt.Errorf("%w: %w：等待邮箱验证码超时", ErrUnexpectedAuthPage, ErrAuthPageTimeout)
		}
		requestCtx, cancel := context.WithTimeout(ctx, minDuration(remaining, 5*time.Second))
		req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
		if err == nil {
			resp, requestErr := client.Do(req)
			if requestErr == nil {
				code := decodeEmailVerificationCode(resp)
				resp.Body.Close()
				if code != "" {
					cancel()
					return code, nil
				}
			} else if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
		}
		cancel()
		wait := minDuration(2*time.Second, time.Until(deadline))
		if wait <= 0 {
			return "", fmt.Errorf("%w: %w：等待邮箱验证码超时", ErrUnexpectedAuthPage, ErrAuthPageTimeout)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
}

func decodeEmailVerificationCode(resp *http.Response) string {
	if resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	if err != nil {
		return ""
	}
	var payload struct {
		Code json.RawMessage `json:"code"`
	}
	if json.Unmarshal(body, &payload) != nil || len(payload.Code) == 0 || string(payload.Code) == "null" {
		return ""
	}
	value := strings.TrimSpace(string(payload.Code))
	if strings.HasPrefix(value, `"`) {
		var decoded string
		if json.Unmarshal(payload.Code, &decoded) != nil {
			return ""
		}
		value = strings.TrimSpace(decoded)
	}
	if len(value) < 4 || len(value) > 10 {
		return ""
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return value
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
