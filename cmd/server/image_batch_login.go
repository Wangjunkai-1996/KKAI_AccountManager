package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func registerImageLoginRequests(mux *http.ServeMux, s *imageSupplyService) {
	mux.HandleFunc("/api/image-supply/login-requests", corsMiddleware(s.handleLoginRequests))
	mux.HandleFunc("/api/image-supply/login-requests/query", corsMiddleware(s.handleLoginRequestsQuery))
}

func imageLoginError(w http.ResponseWriter, err error, details ...store.ImageLoginReceipt) {
	status, code, message := 503, "image_supply_unavailable", "生图服务暂不可用，请先核对原请求"
	switch {
	case errors.Is(err, store.ErrImageInvalid):
		status, code, message = 400, "invalid_request", "登录请求格式无效"
	case errors.Is(err, store.ErrImageRequestConflict):
		status, code, message = 409, "request_key_conflict", "请求键已用于其他内容，请核对原请求"
	case errors.Is(err, store.ErrImageCredentialsReview):
		status, code, message = 409, "credentials_review_required", "已保存的登录资料需要核对，请通过资料维护修改"
	case errors.Is(err, store.ErrImageTerminal), errors.Is(err, store.ErrAccountDiscarded):
		status, code, message = 410, "account_terminal", "账号已终止或退役"
	case errors.Is(err, store.ErrImageStale):
		status, code, message = 409, "version_changed", "操作状态已变化，请刷新后核对"
	case errors.Is(err, store.ErrAccountBusy):
		status, code, message = 409, "account_busy", "账号正在处理，请稍后沿原请求重试"
		w.Header().Set("Retry-After", "5")
	case errors.Is(err, store.ErrImageConflict):
		status, code, message = 409, "action_conflict", "账号当前不允许登录，请查看生图供应"
	case errors.Is(err, store.ErrImagePaused):
		code, message = "image_supply_paused", "生图服务已暂停，请恢复后核对原请求"
	case errors.Is(err, store.ErrImageUnconfigured):
		code, message = "not_configured", "生图服务尚未配置"
	}
	payload := map[string]any{"success": false, "code": code, "message": message}
	if len(details) != 0 && details[0].AccountID > 0 {
		payload["account_id"] = details[0].AccountID
		if details[0].OperationID != "" {
			payload["current"] = details[0]
		}
	}
	confirmationJSON(w, status, payload)
}

func imageLoginString(values map[string]json.RawMessage, key string, out *string) bool {
	raw := values[key]
	return len(raw) > 0 && string(raw) != "null" && json.Unmarshal(raw, out) == nil
}

func (s *imageSupplyService) loginAdmissionUnavailable() bool {
	return s.storageFailed.Load() || s.startupSync.Load() || s.ctx != nil && s.ctx.Err() != nil
}

func (s *imageSupplyService) applyLoginAvailability(receipt *store.ImageLoginReceipt) {
	if s.snapshotUnavailable() {
		receipt.Stale = true
		receipt.Schedulable = false
	}
	if s.loginAdmissionUnavailable() {
		receipt.RetryAllowed = false
		if receipt.Relation == "current" && !receipt.Stopped() {
			receipt.RequiredAction = "repair_configuration"
		}
	}
}

func (s *imageSupplyService) handleLoginRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		confirmationError(w, 405, "method_not_allowed", "仅支持 POST")
		return
	}
	values, ok := confirmationBody(w, r, "request_key", "email", "password", "totp_secret", "email_code_url", "supplier", "expected_operation_id", "expected_revision")
	if !ok {
		return
	}
	var req store.ImageLoginRequest
	if !imageLoginString(values, "request_key", &req.RequestKey) || !imageLoginString(values, "email", &req.Email) ||
		!imageLoginString(values, "password", &req.Password) || !imageLoginString(values, "totp_secret", &req.TOTPSecret) {
		imageLoginError(w, store.ErrImageInvalid)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	req.TOTPSecret = strings.TrimSpace(req.TOTPSecret)
	if _, present := values["supplier"]; present && !imageLoginString(values, "supplier", &req.Supplier) {
		imageLoginError(w, store.ErrImageInvalid)
		return
	}
	if raw, present := values["email_code_url"]; present && string(raw) != "null" {
		if err := json.Unmarshal(raw, &req.EmailCodeURL); err != nil {
			imageLoginError(w, store.ErrImageInvalid)
			return
		}
	}
	var emailCodeErr error
	req.EmailCodeURL, emailCodeErr = login.NormalizeEmailCodeURL(req.EmailCodeURL)
	if emailCodeErr != nil {
		imageLoginError(w, store.ErrImageInvalid)
		return
	}
	if !store.ValidImageLoginRequestKey(req.RequestKey) || len(req.Email) > 254 || !emailPattern.MatchString(req.Email) ||
		len(req.Password) < 8 || len(req.Password) > 4096 || req.TOTPSecret != "" && !login.ValidateTOTPSecret(req.TOTPSecret) {
		imageLoginError(w, store.ErrImageInvalid)
		return
	}
	operation, hasOperation := values["expected_operation_id"]
	revision, hasRevision := values["expected_revision"]
	if hasOperation != hasRevision {
		imageLoginError(w, store.ErrImageInvalid)
		return
	}
	if hasOperation {
		var id string
		var version int64
		if string(operation) == "null" || json.Unmarshal(operation, &id) != nil || !store.ValidImageLoginRequestKey("image-login-"+id) ||
			len(revision) == 0 || strings.Trim(string(revision), "0123456789") != "" || json.Unmarshal(revision, &version) != nil || version > imageMaxInteger {
			imageLoginError(w, store.ErrImageInvalid)
			return
		}
		req.ExpectedOperationID, req.ExpectedRevision = &id, &version
	}
	if s == nil || s.store == nil {
		imageLoginError(w, nil)
		return
	}
	req.AdmissionUnavailable = s.loginAdmissionUnavailable()
	receipt, replayed, err := s.store.SubmitImageLoginRequest(r.Context(), req)
	s.applyLoginAvailability(&receipt)
	if err != nil {
		imageLoginError(w, err, receipt)
		return
	}
	status := http.StatusOK
	if !replayed && receipt.Disposition == "accepted" {
		status = http.StatusAccepted
	}
	if !replayed {
		s.notifyLogin()
	}
	confirmationJSON(w, status, map[string]any{"success": true, "replayed": replayed, "receipt": receipt})
}

func (s *imageSupplyService) handleLoginRequestsQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		confirmationError(w, 405, "method_not_allowed", "仅支持 POST")
		return
	}
	values, ok := confirmationBody(w, r, "request_keys", "timeline_request_key")
	if !ok {
		return
	}
	var keys []string
	if json.Unmarshal(values["request_keys"], &keys) != nil || len(keys) < 1 || len(keys) > 100 {
		imageLoginError(w, store.ErrImageInvalid)
		return
	}
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if !store.ValidImageLoginRequestKey(key) || seen[key] {
			imageLoginError(w, store.ErrImageInvalid)
			return
		}
		seen[key] = true
	}
	var opts store.ImageLoginQueryOptions
	if _, detailed := values["timeline_request_key"]; detailed {
		if !imageLoginString(values, "timeline_request_key", &opts.TimelineRequestKey) || !seen[opts.TimelineRequestKey] {
			imageLoginError(w, store.ErrImageInvalid)
			return
		}
	}
	if s == nil || s.store == nil {
		imageLoginError(w, nil)
		return
	}
	opts.Browser = s.loginBrowser.Load().snapshot()
	result, err := s.store.QueryImageLoginRequests(r.Context(), keys, opts)
	if err != nil {
		imageLoginError(w, err)
		return
	}
	for _, item := range result.Items {
		if item.Receipt != nil {
			s.applyLoginAvailability(item.Receipt)
		}
	}
	confirmationJSON(w, 200, result)
}
