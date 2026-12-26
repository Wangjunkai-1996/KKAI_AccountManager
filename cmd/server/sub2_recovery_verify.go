package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/accountstate"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const (
	recoveryProbeLimit   = 2 << 20
	recoveryProbeTimeout = 90 * time.Second
)

// Only fixed codes/messages leave the recovery boundary. Upstream bodies and
// transport errors can contain credentials and must never be persisted.
type recoveryOperationError struct {
	mailboxHint       string
	Code              string
	HTTPStatus        int
	RetryAfterSeconds int
	RequiresAction    bool
	CredentialInvalid bool
	Diagnostic        *store.RecoveryDiagnostic
}

func (e *recoveryOperationError) Error() string {
	if e.Code == login.EmailCodeWaitTimeout {
		return login.SafeMailboxTimeoutMessage(e.mailboxHint)
	}
	if e.Code == "account_discarded" {
		return "账号已在本地退役，操作已停止"
	}
	messages := map[string]string{
		"egress_change_unconfirmed":  "出口变更未确认，已停止登录，请刷新核对 Sub2 当前绑定；变更可能已生效",
		"inspection_scope_paused":    "巡检恢复范围已暂停或不包含此账号，保留检查点等待范围恢复",
		"storage_read_deferred":      "本地状态读取暂未完成，已保留本次任务的检查点",
		"check_queue_storage_failed": "检测任务保存失败，已暂停自动派发，请修复存储后重启服务",
		"workspace_issue":            "工作区或订阅待核实，付费操作已暂停",
		"group_unavailable":          "所选 Sub2 分组已删除、停用或不支持 OpenAI，请重新选择",
		"initial_groups_unconfirmed": "首次交付的分组尚未确认，已暂停本次更新，请人工核对",
		"group_conflict":             "Sub2 当前分组与本批目标不一致，请选择保留当前分组或按目标分组修正",
		"egress_mismatch":            "Sub2 出口配置与本批所选 IP 不一致，请人工核对",
		"egress_unavailable":         "无法确认或连接 Sub2 绑定的主出口，已停止登录，请在 Sub2 核对",
		"import_unconfirmed":         "尚未核对到 Sub2 创建结果；可重新核对，避免重复创建",
		"network_error":              "网络暂不可用，稍后自动重试", "timeout": "请求超时，稍后自动重试",
		"interrupted": "任务被中断，稍后自动核对", "rate_limited": "请求受到限流，等待后自动重试",
		"upstream_error": "上游服务暂不可用，稍后自动重试", "probe_failed": "Sub2 检测未通过，稍后自动复查",
		"protocol_error": "Sub2 响应未能确认，稍后自动核对", "credential_invalid": "新凭据已被上游明确拒绝，将重新登录",
		"sub2_auth_rejected": "Sub2 管理认证失败，请检查管理密钥或权限", "account_missing": "原 Sub2 账号不存在，请核对绑定",
		"sub2_account_missing": "Sub2 关联账号不存在，自动恢复已停止", "reimport_required": "Sub2 关联已移除，请明确重新导入",
		"request_rejected": "Sub2 拒绝恢复请求，请核对接口配置", "configuration": "恢复服务配置不完整，请检查配置",
		"account_unavailable": "账号当前不可用", "login_required": "登录需要人工处理，请检查账号信息或验证要求",
		"login_failed": "登录暂未完成，稍后自动重试", "identity_changed": "账号身份或绑定发生变化，请人工核对",
		"email_verification_required": "需要邮箱验证码，自动恢复已停止", "phone_verification_required": "需要手机/短信验证，自动恢复已停止",
		"phone_number_required": "OpenAI 要求添加手机号，账号已在本地退役",
		"password_rejected":     "密码错误，自动恢复已停止", "totp_rejected": "TOTP 验证码被拒绝，自动恢复已停止",
		"verification_code_rejected": "验证码被拒绝，自动恢复已停止", "credentials_rejected": "登录凭据被拒绝，自动恢复已停止",
		"auth_page_timeout": "认证页面暂未加载完成，稍后自动重试", "auth_page_timeout_exhausted": "本任务多次恢复失败且认证页面仍未完成，请人工核对",
		"challenge":                   "认证站暂时要求浏览器验证，稍后自动重试",
		"browser_runtime_permission":  "浏览器运行环境权限不足，请联系管理员检查 Node 与驱动权限",
		"reauthorize":                 "需要重新授权，请仅重新登录 AUTH，核对后再显式交付",
		store.RecoveryPlanUnconfirmed: store.RecoveryPlanUnconfirmedMessage,
		"sub2_plan_ineligible":        "当前账号未获准进入 Sub2 付费池，请核实套餐及账号策略",
		"free_local":                  "Free 账号不进入 Sub2；可用后按供应设置自动接入生图号池",
		"verify_remote_refresh":       "请先核对原 Sub2 账号的正常续期状态，必要时再重新授权",
		"manual_pause":                "Sub2 调度已关闭或账号已禁用，暂停来源未确认，保持原状态", "version_changed": "本地凭据版本已变化，请核对后继续",
		"probe_unsupported":        "Sub2 尚不支持保留错误状态的探测，请先升级 Sub2 后重新复检",
		"temp_cleanup_unsupported": "Sub2 尚不支持清理临时禁调度，请核对接口版本后重新复检",
		"temp_state_changed":       "探测期间临时禁调度、调度状态或模型映射发生变化，稍后重新核对",
		"temp_cleanup_unconfirmed": "临时禁调度字段尚未确认清除，稍后重新核对",
		"scheduling_unknown":       "凭据探测通过，调度条件仍待核对",
		"scheduling_blocked":       store.SchedulingRecheckMessage,
		"account_expired":          "Sub2 账号有效期已到期且启用了到期停调，请人工核对",
		"binding_evidence_missing": "旧任务等待按当前绑定重新核对",
		"checkpoint_unconfirmed":   "无法确认恢复检查点归属，请人工核对", "account_busy": "账号正在处理其他任务，稍后自动重试",
	}
	if message := messages[e.Code]; message != "" {
		if e.RequiresAction {
			switch e.Code {
			case "network_error", "timeout", "interrupted", "rate_limited", "upstream_error", "probe_failed", "protocol_error", "credential_invalid", "login_failed", "auth_page_timeout", "challenge", "account_busy":
				return strings.SplitN(message, "，", 2)[0] + "，自动重试已停止，可再次手动尝试"
			}
		}
		return message
	}
	if accountstate.IsWorkspaceIssueCode(e.Code) {
		return "工作区或订阅不可用，需要确认套餐"
	}
	if accountDeactivationConfirmed(e.Code) {
		return "上游确认账号已停用或删除"
	}
	return "恢复结果暂未确认，稍后自动核对"
}

func classifyRecoveryError(err error) *recoveryOperationError {
	if errors.Is(err, store.ErrRecoveryBindingChanged) {
		return &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	if errors.Is(err, store.ErrRecoveryBindingUnconfirmed) {
		return &recoveryOperationError{Code: "binding_evidence_missing", RequiresAction: true}
	}
	if errors.Is(err, store.ErrSub2PlanIneligible) {
		return &recoveryOperationError{Code: store.RecoveryPlanUnconfirmed, RequiresAction: true}
	}
	if errors.Is(err, store.ErrAccountDiscarded) {
		return &recoveryOperationError{Code: "account_discarded"}
	}
	if errors.Is(err, store.ErrSub2AccountMissing) {
		return &recoveryOperationError{Code: "sub2_account_missing", RequiresAction: true}
	}
	var failure *recoveryOperationError
	if errors.As(err, &failure) {
		return failure
	}
	var api *sub2APIError
	if errors.As(err, &api) {
		return recoveryHTTPError(api.Status, api.RetryAfterSeconds)
	}
	var network net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout() {
		return &recoveryOperationError{Code: "timeout"}
	}
	if errors.Is(err, context.Canceled) {
		return &recoveryOperationError{Code: "interrupted"}
	}
	return &recoveryOperationError{Code: "network_error"}
}

func recoveryHTTPError(status, retryAfter int) *recoveryOperationError {
	failure := &recoveryOperationError{HTTPStatus: status, RetryAfterSeconds: retryAfter}
	switch {
	case status == http.StatusTooManyRequests:
		failure.Code = "rate_limited"
	case status >= 500:
		failure.Code = "upstream_error"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		failure.Code, failure.RequiresAction = "sub2_auth_rejected", true
	case status == http.StatusNotFound:
		failure.Code, failure.RequiresAction = "account_missing", true
	case status >= 400:
		failure.Code, failure.RequiresAction = "request_rejected", true
	default:
		failure.Code = "protocol_error"
	}
	return failure
}

func recoveryRetryAfter(raw string) int {
	seconds, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		if at, parseErr := http.ParseTime(raw); parseErr == nil {
			seconds = int(time.Until(at).Seconds()) + 1
		}
	}
	if seconds < 0 {
		return 0
	}
	if seconds > 86400 {
		return 86400
	}
	return seconds
}

func recoveryWrappedConcurrency503(message string) bool {
	const prefix = "authentication failed (status=503): "
	if !strings.HasPrefix(message, prefix) {
		return false
	}
	var detail map[string]json.RawMessage
	if json.Unmarshal([]byte(strings.TrimPrefix(message, prefix)), &detail) != nil || len(detail) != 1 {
		return false
	}
	var reason string
	return json.Unmarshal(detail["error"], &reason) == nil && reason == "Too many concurrent requests"
}

// parseRecoveryWrappedError accepts the exact error string emitted by Sub2's
// account-test endpoint when an upstream request fails. Its status is authoritative;
// a JSON body can provide a more specific code but cannot replace that status.
func parseRecoveryWrappedError(raw string) (status int, code string, ok bool) {
	// Accept Sub2's fixed revoked-token diagnostic, not arbitrary text that
	// happens to mention 401. The diagnostic body is never retained.
	if strings.HasPrefix(raw, "Token revoked (401):") {
		return http.StatusUnauthorized, "token_revoked", true
	}
	const prefix = "API returned "
	if !strings.HasPrefix(raw, prefix) {
		return 0, "", false
	}
	rest := strings.TrimPrefix(raw, prefix)
	if len(rest) < 4 || rest[3] != ':' {
		return 0, "", false
	}
	statusRaw := rest[:3]
	if strings.Trim(statusRaw, "0123456789") != "" {
		return 0, "", false
	}
	status, err := strconv.Atoi(statusRaw)
	if err != nil || status < 100 || status > 599 {
		return 0, "", false
	}
	var envelope struct {
		Code      string          `json:"code"`
		ErrorCode string          `json:"error_code"`
		Error     json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(rest[4:])), &envelope) != nil {
		return status, "", true
	}
	if envelope.Code != "" {
		code = envelope.Code
	}
	if len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		var nested struct {
			Code    string `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		}
		if json.Unmarshal(envelope.Error, &nested) == nil {
			if nested.Code != "" {
				code = nested.Code
			} else if nested.Type != "" {
				code = nested.Type
			}
			if status == http.StatusUnauthorized && nested.Code == "" && nested.Type == "authentication_error" && recoveryWrappedConcurrency503(nested.Message) {
				// This exact provider wrapper reports a transient capacity failure.
				// Keep the observed 401 and never supersede an explicit error code.
				code = envelope.Code
				if code == "" {
					code = envelope.ErrorCode
				}
				if code == "" {
					code = "upstream_error"
				}
			}
		}
	}
	return status, code, true
}

// An SSE error is account-test evidence, unlike the HTTP status of the
// management endpoint. Only explicit structured codes/statuses invalidate AT.
func recoveryProbeEventError(payload []byte) *recoveryOperationError {
	var event struct {
		Code       string          `json:"code"`
		ErrorCode  string          `json:"error_code"`
		Status     int             `json:"status"`
		StatusCode int             `json:"status_code"`
		RetryAfter int             `json:"retry_after"`
		Error      json.RawMessage `json:"error"`
	}
	failure := &recoveryOperationError{Code: "probe_failed"}
	if json.Unmarshal(payload, &event) != nil {
		return failure
	}
	explicitCode := event.Code
	if explicitCode == "" {
		explicitCode = event.ErrorCode
	}
	if len(event.Error) > 0 {
		var nested struct {
			Code       string `json:"code"`
			Type       string `json:"type"`
			Message    string `json:"message"`
			Status     int    `json:"status"`
			StatusCode int    `json:"status_code"`
		}
		if json.Unmarshal(event.Error, &nested) == nil {
			if nested.Code != "" {
				event.Code = nested.Code
			} else if nested.Type != "" {
				event.Code = nested.Type
			}
			if nested.Status != 0 {
				event.Status = nested.Status
			}
			if nested.StatusCode != 0 {
				event.StatusCode = nested.StatusCode
			}
			status := event.Status
			if status == 0 {
				status = event.StatusCode
			}
			if status == http.StatusUnauthorized && nested.Code == "" && nested.Type == "authentication_error" && recoveryWrappedConcurrency503(nested.Message) {
				event.Code = "upstream_error"
			}
		} else {
			var code string
			if json.Unmarshal(event.Error, &code) == nil {
				event.Code = code
				if status, wrappedCode, ok := parseRecoveryWrappedError(code); ok {
					event.Status = status
					event.Code = wrappedCode
				}
			}
		}
	}
	if event.Code == "" {
		event.Code = event.ErrorCode
	}
	if event.Status == 0 {
		event.Status = event.StatusCode
	}
	if event.Status == http.StatusUnauthorized && event.Code == "upstream_error" && explicitCode != "" {
		event.Code = explicitCode
	}
	failure.HTTPStatus = event.Status
	if event.RetryAfter > 0 && event.RetryAfter <= 86400 {
		failure.RetryAfterSeconds = event.RetryAfter
	}
	code := strings.ToLower(strings.TrimSpace(event.Code))
	if accountstate.IsWorkspaceIssueCode(code) {
		failure.Code, failure.RequiresAction = code, true
		return failure
	}
	if accountDeactivationConfirmed(code) {
		failure.Code = code
		return failure
	}
	switch code {
	case "token_revoked", "token_invalidated", "token_expired", "access_token_expired", "invalid_token", "unauthorized", "authentication_error":
		failure.Code, failure.CredentialInvalid = "credential_invalid", true
	case "rate_limit_exceeded", "rate_limited", "too_many_requests":
		failure.Code = "rate_limited"
	case "server_error", "service_unavailable", "upstream_error":
		failure.Code = "upstream_error"
	default:
		switch {
		case event.Status == http.StatusUnauthorized:
			failure.Code, failure.CredentialInvalid = "credential_invalid", true
		case event.Status == http.StatusTooManyRequests:
			failure.Code = "rate_limited"
		case event.Status >= 500:
			failure.Code = "upstream_error"
		}
	}
	return failure
}

// verifySub2AccountProbe never uses the interactive /test endpoint: successful
// tests clear runtime errors and can hide a concurrent automatic 401 pause.
// Sub2 resolves the account's own credentials and egress for this probe.
func (s *sub2RecoveryService) verifySub2AccountProbe(ctx context.Context, accountID int64) error {
	return s.probeSub2Model(ctx, accountID, store.AccountCheckModel)
}

func (s *sub2RecoveryService) probeSub2Model(ctx context.Context, accountID int64, model string) error {
	if s == nil || s.sub2 == nil || s.sub2.client == nil || accountID <= 0 {
		return &recoveryOperationError{Code: "configuration", RequiresAction: true}
	}
	probeCtx, cancel := context.WithTimeout(ctx, recoveryProbeTimeout)
	defer cancel()
	body := strings.NewReader(`{"model_id":"` + model + `"}`)
	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost,
		s.sub2.baseURL+"/admin/accounts/"+strconv.FormatInt(accountID, 10)+"/probe", body)
	if err != nil {
		return &recoveryOperationError{Code: "configuration", RequiresAction: true}
	}
	// The activation intent permits only one submission, even after a transport failure.
	if model == plusActivationModel {
		req.GetBody = nil
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("x-api-key", s.sub2.adminAPIKey)
	client := *s.sub2.client
	client.Timeout = recoveryProbeTimeout
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return classifyRecoveryError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return &recoveryOperationError{Code: "probe_unsupported", HTTPStatus: resp.StatusCode, RetryAfterSeconds: recoveryRetryAfter(resp.Header.Get("Retry-After")), RequiresAction: true}
	}
	if resp.StatusCode != http.StatusOK {
		return recoveryHTTPError(resp.StatusCode, recoveryRetryAfter(resp.Header.Get("Retry-After")))
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/event-stream" {
		return &recoveryOperationError{Code: "protocol_error"}
	}
	if err := readRecoveryProbeEvents(resp.Body); err != nil {
		if probeCtx.Err() != nil {
			return classifyRecoveryError(probeCtx.Err())
		}
		return err
	}
	if probeCtx.Err() != nil {
		return classifyRecoveryError(probeCtx.Err())
	}
	return nil
}

func readRecoveryProbeEvents(body io.Reader) error {
	limited := &io.LimitedReader{R: body, N: recoveryProbeLimit + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 4096), 256<<10)
	completed := false
	var data strings.Builder
	eventName := ""
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if eventName == "error" || eventName == "response.failed" {
				return recoveryProbeEventError([]byte(data.String()))
			}
			if data.Len() > 0 {
				payload := strings.TrimSpace(data.String())
				if payload != "[DONE]" {
					var event struct {
						Type    string          `json:"type"`
						Success *bool           `json:"success"`
						Error   json.RawMessage `json:"error"`
					}
					if err := json.Unmarshal([]byte(payload), &event); err != nil || event.Type == "" {
						return &recoveryOperationError{Code: "protocol_error"}
					}
					if event.Type == "error" || event.Type == "response.failed" || event.Type == "test_failed" ||
						(event.Success != nil && !*event.Success) ||
						(len(event.Error) > 0 && string(event.Error) != "null" && string(event.Error) != `""`) {
						return recoveryProbeEventError([]byte(payload))
					}
					if event.Type == "test_complete" {
						if event.Success == nil || !*event.Success {
							return &recoveryOperationError{Code: "probe_failed"}
						}
						completed = true
					}
				} else if !completed {
					return &recoveryOperationError{Code: "protocol_error"}
				}
			}
			data.Reset()
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		} else if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	if scanner.Err() != nil || limited.N <= 0 || data.Len() > 0 || eventName != "" {
		return &recoveryOperationError{Code: "protocol_error"}
	}
	if !completed {
		return &recoveryOperationError{Code: "protocol_error"}
	}
	return nil
}

// verifySub2RecoveryIdentity validates the actual redacted account DTO. An
// account may legitimately be in error before reauthorization, so this helper
// checks identity and type independently from readiness.
func verifySub2RecoveryIdentity(detail map[string]any, expectedSub2ID, accountID int64, account store.Account, bindings ...store.Sub2Import) error {
	// A persisted binding identifies the remote record; changing workspace or
	// plan must not prevent updating it or resuming saved OAuth credentials.
	account.ChatGPTAccountID = ""
	if err := verifySub2AccountIdentity(detail, expectedSub2ID, accountID, account); err != nil {
		return err
	}
	extra, _ := detail["extra"].(map[string]any)
	if _, exists := extra["kkai_auth_import"]; exists {
		return nil // A present marker was checked by verifySub2AccountIdentity.
	}
	for _, binding := range bindings {
		if binding.AccountID == accountID && binding.Sub2AccountID == expectedSub2ID && (binding.State == "imported" || binding.State == "cleanup_pending") {
			return nil
		}
	}
	return errors.New("Sub2 import marker or verified local association missing")
}

// A linked account may have no import marker. When present, the marker
// must identify the exact import operation frozen for this delivery.
func boundImportMarkerMatches(detail map[string]any, binding store.Sub2Import) bool {
	if strings.HasPrefix(binding.OperationID, "linked-") {
		observed, ok := observedImportOperation(detail, binding.AccountID)
		return ok && (binding.LinkedRemoteOperation == nil || observed == *binding.LinkedRemoteOperation)
	}
	extra, _ := detail["extra"].(map[string]any)
	if _, exists := extra["kkai_auth_import"]; exists {
		return matchesImportMarker(detail, binding)
	}
	return strings.HasPrefix(binding.OperationID, "linked-")
}

// Association and recovery both validate credential identity, never the
// editable display name. A present foreign import marker remains a conflict.
func verifySub2AccountIdentity(detail map[string]any, expectedSub2ID, accountID int64, account store.Account) error {
	id, validID := sub2AccountID(detail["id"])
	if expectedSub2ID <= 0 || accountID <= 0 || !validID || id != expectedSub2ID {
		return errors.New("Sub2 account id mismatch")
	}
	if platform, ok := detail["platform"].(string); !ok || platform != "openai" {
		return errors.New("Sub2 platform mismatch")
	}
	if typ, ok := detail["type"].(string); !ok || typ != "oauth" {
		return errors.New("Sub2 account type is not oauth")
	}
	credentials, ok := detail["credentials"].(map[string]any)
	if !ok {
		return errors.New("Sub2 credential identity missing")
	}
	email, ok := credentials["email"].(string)
	if !ok || strings.TrimSpace(email) == "" || !strings.EqualFold(strings.TrimSpace(email), strings.TrimSpace(account.Email)) {
		return errors.New("Sub2 credential email mismatch")
	}
	if account.ChatGPTAccountID != "" {
		id, ok := credentials["chatgpt_account_id"].(string)
		if !ok || id != account.ChatGPTAccountID {
			return errors.New("Sub2 credential account mismatch")
		}
	}
	for _, key := range []string{"email", "account_email"} {
		if value, ok := detail[key].(string); ok && strings.TrimSpace(value) != "" && !strings.EqualFold(strings.TrimSpace(value), strings.TrimSpace(account.Email)) {
			return errors.New("Sub2 email mismatch")
		}
	}
	extra, _ := detail["extra"].(map[string]any)
	if synthetic, _ := extra["synthetic_ui_test"].(bool); synthetic {
		return errors.New("Sub2 synthetic account cannot be recovered")
	}
	if rawMarker, exists := extra["kkai_auth_import"]; exists {
		marker, ok := rawMarker.(map[string]any)
		if !ok || toFloat(marker["source_account_id"]) != float64(accountID) {
			return errors.New("Sub2 import marker mismatch")
		}
	}
	return nil
}

// verifySub2RecoveryDetail is the post-apply gate. Token plaintext is never
// returned by the DTO; credential existence plus the account probe verifies it.
func verifySub2RecoveryDetail(detail map[string]any, expectedSub2ID, accountID int64, account store.Account, bindings ...store.Sub2Import) error {
	if err := verifySub2RecoveryMetadata(detail, expectedSub2ID, accountID, account, bindings...); err != nil {
		return err
	}
	return verifySub2RecoveryRuntime(detail)
}

// An error raised during the probe is a runtime failure, not lost ownership
// or proof of a manual pause. Keep it visible and retry without clearing it.
func verifySub2RecoveryRuntime(detail map[string]any) error {
	if recoveryAccountDisabled(detail) {
		return &recoveryOperationError{Code: "account_unavailable", RequiresAction: true}
	}
	status, _ := detail["status"].(string)
	message, known := detail["error_message"].(string)
	if !strings.EqualFold(status, "active") || !known || strings.TrimSpace(message) != "" {
		return &recoveryOperationError{Code: "probe_failed"}
	}
	return nil
}

func verifySub2RecoveryMetadata(detail map[string]any, expectedSub2ID, accountID int64, account store.Account, bindings ...store.Sub2Import) error {
	if err := verifySub2RecoveryIdentity(detail, expectedSub2ID, accountID, account, bindings...); err != nil {
		return err
	}
	credentials, _ := detail["credentials"].(map[string]any)
	if id, ok := credentials["chatgpt_account_id"].(string); !ok || id == "" || id != account.ChatGPTAccountID {
		return errors.New("Sub2 updated workspace mismatch")
	}
	if org, _ := credentials["organization_id"].(string); org != account.OrganizationID {
		return errors.New("Sub2 updated organization mismatch")
	}
	if plan, _ := credentials["plan_type"].(string); account.PlanType != "" && plan != account.PlanType {
		return errors.New("Sub2 updated plan mismatch")
	}
	if account.ExpiresAt > 0 && int64(toFloat(credentials["expires_at"])) != account.ExpiresAt {
		return errors.New("Sub2 updated credential expiry mismatch")
	}
	status, ok := detail["credentials_status"].(map[string]any)
	if !ok {
		return errors.New("Sub2 credentials status missing")
	}
	for _, key := range []string{"has_access_token", "has_refresh_token"} {
		value, ok := status[key].(bool)
		if !ok || !value {
			return errors.New("Sub2 credentials incomplete")
		}
	}
	return nil
}
