package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/accountstate"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// The local confirmation consumer uses the same account lease, OAuth service,
// identity checks and global login limit as interactive and paid recovery.
// Its durable queue is independent of Sub2 configuration and browser lifetime.
type planConfirmationService struct {
	store    *store.Store
	recovery *sub2RecoveryService
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	wake     chan struct{}
	paused   atomic.Bool
}

func newPlanConfirmationService(history *store.Store, recovery *sub2RecoveryService) *planConfirmationService {
	ctx, cancel := context.WithCancel(context.Background())
	return &planConfirmationService{store: history, recovery: recovery, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1)}
}
func (s *planConfirmationService) Start() { s.wg.Add(1); go s.loop() }
func (s *planConfirmationService) Stop()  { s.cancel(); s.wg.Wait() }
func (s *planConfirmationService) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *planConfirmationService) autoEnabled(ctx context.Context) (bool, error) {
	enabled, saved, err := s.store.AutoRecoveryEnabled(ctx)
	if err != nil || saved {
		return enabled, err
	}
	return s.recovery != nil && s.recovery.autoRecovery.Load(), nil
}
func (s *planConfirmationService) loop() {
	defer s.wg.Done()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if !s.paused.Load() && s.ctx.Err() == nil {
			enabled, err := s.autoEnabled(s.ctx)
			if err == nil {
				err = s.pauseWorkspaceBindings()
			}
			if err == nil && enabled {
				err = s.store.EnqueueWorkspaceConfirmations(s.ctx)
			}
			var work *store.PlanConfirmationWork
			if err == nil {
				work, err = s.store.ClaimPlanConfirmationWithInspectionGate(s.ctx, enabled, s.recovery != nil && s.recovery.inspectionDispatchAllowed())
			}
			if err != nil && s.ctx.Err() == nil {
				s.pause()
			}
			if work != nil {
				s.execute(*work)
				continue
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}
func (s *planConfirmationService) pause() {
	s.paused.Store(true)
	log.Print("套餐复核存储操作未完成，已暂停领取；重启后按持久记录恢复")
}
func (s *planConfirmationService) settle(work store.PlanConfirmationWork, state, reason string, next *time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.store.SettlePlanConfirmation(ctx, work, state, reason, next); err != nil && !errors.Is(err, store.ErrPlanConfirmationStale) {
		s.pause()
	}
}

// Races with terminalization, deletion or a newer successful credential are
// ordinary item outcomes. Only storage failures pause the entire consumer.
func (s *planConfirmationService) workError(work store.PlanConfirmationWork, err error) {
	switch {
	case errors.Is(err, store.ErrPlanConfirmationStale), errors.Is(err, store.ErrPlanConfirmationNotFound):
		return
	case errors.Is(err, store.ErrAccountRecoveryVersionChanged):
		s.settle(work, store.PlanSuperseded, "version_changed", nil)
	case errors.Is(err, store.ErrAccountNotFound):
		s.settle(work, store.PlanCanceled, "account_missing", nil)
	case errors.Is(err, store.ErrAccountOfficialUnavailable), errors.Is(err, store.ErrAccountDiscarded):
		s.settle(work, store.PlanCanceled, "account_terminal", nil)
	default:
		s.pause()
	}
}

func (s *planConfirmationService) execute(work store.PlanConfirmationWork) {
	timeout := *loginTimeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	lease, err := s.store.AcquireAccountRecovery(ctx, work.AccountID)
	if errors.Is(err, store.ErrAccountBusy) {
		next := time.Now().Add(10 * time.Second)
		s.settle(work, store.PlanRetryWait, "account_busy", &next)
		return
	}
	if err != nil {
		if errors.Is(err, store.ErrAccountNotFound) {
			s.settle(work, store.PlanCanceled, "account_missing", nil)
		} else if errors.Is(err, store.ErrAccountOfficialUnavailable) || errors.Is(err, store.ErrAccountDiscarded) {
			s.settle(work, store.PlanCanceled, "account_terminal", nil)
		} else {
			s.pause()
		}
		return
	}
	defer lease.Release()
	release, err := acquireRecoveryLoginSlot(ctx)
	if err != nil {
		next := time.Now().Add(time.Minute)
		s.settle(work, store.PlanRetryWait, "interrupted", &next)
		return
	}
	defer release()
	// Read the persisted switch immediately before starting an automatic attempt.
	if work.Trigger == "workspace" || work.Trigger == "image" || work.Trigger == "inspection" {
		enabled := true
		if work.Trigger == "image" {
			settings, settingsErr := s.store.ImageSupplySettings(ctx)
			if settingsErr != nil {
				s.pause()
				return
			}
			enabled = settings.Enabled && settings.Configured && settings.PausedReason == "" && !settings.InventoryEpochPending
			if image := accountImageSupplyService; image != nil && image.store == s.store {
				enabled = enabled && !image.loginAdmissionUnavailable()
			}
		} else {
			var switchErr error
			enabled, switchErr = s.autoEnabled(ctx)
			if switchErr != nil {
				s.pause()
				return
			}
		}
		if !enabled {
			next := time.Now()
			s.settle(work, store.PlanRetryWait, "auto_recovery_disabled", &next)
			return
		}
	}
	account, err := s.store.GetAccountByID(ctx, work.AccountID)
	if err != nil {
		s.workError(work, err)
		return
	}
	credentials, err := s.store.GetCredentialsByID(ctx, work.AccountID)
	if err != nil {
		s.workError(work, err)
		return
	}
	if credentials.Password == "" {
		s.settle(work, store.PlanRequiresAction, "credentials_missing", nil)
		return
	}
	if s.recovery == nil || s.recovery.loginWithProxies == nil {
		s.settle(work, store.PlanRequiresAction, "configuration", nil)
		return
	}
	if work.Trigger != "image" && work.Trigger != "inspection" {
		credentials.Proxy, err = s.recovery.sub2.accountLoginProxy(ctx, account, nil, credentials.Proxy, s.recovery.checkLoginProxy)
	} else {
		credentials.Proxy, err = s.recovery.sub2.imageLoginProxy(ctx, account, credentials.Proxy, s.recovery.checkLoginProxy)
	}
	if err != nil {
		if work.Trigger == "inspection" {
			// A proxy timeout can exhaust the login context. Read the persisted
			// gate with its own bounded service context before classifying it.
			gateCtx, gateCancel := context.WithTimeout(s.ctx, 2*time.Second)
			s.recovery.inspectionHealthMu.Lock()
			gateErr := store.ErrInspectionConfirmationDeferred
			if s.recovery.inspectionDispatchAllowed() {
				gateErr = s.store.CheckInspectionConfirmation(gateCtx, work)
			}
			s.recovery.inspectionHealthMu.Unlock()
			gateCancel()
			if gateErr != nil {
				s.settleStartError(work, gateErr)
				return
			}
		}
		state, reason, next := confirmationFailure(err, work.RetryCount)
		s.settle(work, state, reason, next)
		return
	}
	// Proxy checks can take time; Begin also checks batch stop and source version.
	if work.Trigger == "workspace" || work.Trigger == "image" || work.Trigger == "inspection" {
		enabled := true
		if work.Trigger == "image" {
			settings, settingsErr := s.store.ImageSupplySettings(ctx)
			if settingsErr != nil {
				s.pause()
				return
			}
			enabled = settings.Enabled && settings.Configured && settings.PausedReason == "" && !settings.InventoryEpochPending
			if image := accountImageSupplyService; image != nil && image.store == s.store {
				enabled = enabled && !image.loginAdmissionUnavailable()
			}
		} else {
			var switchErr error
			enabled, switchErr = s.autoEnabled(ctx)
			if switchErr != nil {
				s.pause()
				return
			}
		}
		if !enabled {
			next := time.Now()
			s.settle(work, store.PlanRetryWait, "auto_recovery_disabled", &next)
			return
		}
	}
	var attempt store.Attempt
	if work.Trigger == "inspection" {
		s.recovery.inspectionHealthMu.Lock()
		if !s.recovery.inspectionDispatchAllowed() {
			err = store.ErrInspectionConfirmationDeferred
		} else {
			attempt, err = s.store.BeginPlanConfirmation(ctx, lease, work)
		}
		s.recovery.inspectionHealthMu.Unlock()
	} else {
		attempt, err = s.store.BeginPlanConfirmation(ctx, lease, work)
	}
	if err != nil {
		s.settleStartError(work, err)
		return
	}
	work.AttemptID = attempt.ID
	result, loginErr := s.recovery.loginWithProxies(login.WithEmailCodeURL(login.WithSingleAttempt(ctx), credentials.EmailCodeURL), credentials.Email, credentials.Password, credentials.TOTPSecret, credentials.Proxy, "")
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer finishCancel()
	if loginErr == nil && result != nil {
		loginErr = verifyStoredOAuthSubject(finishCtx, s.store, work.AccountID, result.AccessToken)
		// Workspace IDs may legitimately change when Team becomes personal Free.
		// Stable subject and the verified login email remain the identity boundary.
		if loginErr == nil && !strings.EqualFold(strings.TrimSpace(result.Email), strings.TrimSpace(account.Email)) {
			loginErr = &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
		}
	}
	if loginErr == nil && (result == nil || result.AccessToken == "" || result.RefreshToken == "") {
		loginErr = &recoveryOperationError{Code: "credentials_incomplete", RequiresAction: true}
	}
	var saved *store.Result
	var failure *store.Failure
	state, reason, next := store.PlanCompleted, "", (*time.Time)(nil)
	if loginErr != nil {
		info := describeLoginError(loginErr)
		var classified *recoveryOperationError
		if errors.As(loginErr, &classified) {
			info.Code = classified.Code
			info.Message = classified.Error()
			info.Retryable = !classified.RequiresAction
		}
		state, reason, next = confirmationFailure(loginErr, work.RetryCount)
		failure = &store.Failure{Stage: info.Stage, Code: info.Code, HTTPStatus: info.HTTPStatus, Retryable: info.Retryable, Message: info.Message, AccountStatus: info.AccountStatus}
		if work.Trigger == "inspection" && (reason == "auth_page_timeout" || reason == "auth_page_timeout_exhausted") {
			// Preserve the classification of joined page/deadline errors for
			// restart and explicit legacy-receipt resume budget checks.
			failure.Code = "auth_page_timeout"
		}
	} else {
		saved = &store.Result{AccessToken: result.AccessToken, RefreshToken: result.RefreshToken, ChatGPTAccountID: result.ChatGPTAccountID, OrganizationID: result.OrganizationID, PlanType: result.PlanType, ExpiresAt: result.ExpiresAt, ExpiresIn: result.ExpiresIn, AccessTokenExpiresAt: result.AccessTokenExpiresAt}
	}
	if err = s.store.FinishPlanConfirmation(finishCtx, lease, work, saved, failure, state, reason, next); err != nil {
		// Never repeat OAuth after an uncommitted result; startup recovery owns it.
		s.workError(work, err)
	}
}
func (s *planConfirmationService) settleStartError(work store.PlanConfirmationWork, err error) {
	switch {
	case errors.Is(err, store.ErrInspectionConfirmationDeferred):
		next := time.Now()
		s.settle(work, store.PlanRetryWait, "inspection_confirmation_deferred", &next)
	case errors.Is(err, store.ErrImagePaused):
		next := time.Now()
		s.settle(work, store.PlanRetryWait, "auto_recovery_disabled", &next)
	case errors.Is(err, store.ErrAccountRecoveryVersionChanged):
		s.settle(work, store.PlanSuperseded, "version_changed", nil)
	case errors.Is(err, store.ErrPlanConfirmationStale):
		s.settle(work, store.PlanCanceled, "stopped", nil)
	case errors.Is(err, store.ErrPlanConfirmationInvalid):
		s.settle(work, store.PlanRequiresAction, "eligibility_changed", nil)
	default:
		s.pause()
	}
}

func confirmationFailure(err error, retries int) (string, string, *time.Time) {
	info := describeLoginError(err)
	if accountstate.IsWorkspaceIssueCode(info.Code) {
		return store.PlanRequiresAction, "workspace_issue", nil
	}
	classified := classifyRecoveryLoginError(err)
	if accountstate.IsWorkspaceIssueCode(classified.Code) {
		return store.PlanRequiresAction, "workspace_issue", nil
	}
	if classified.Code == "auth_page_timeout" && retries >= recoveryAuthPageTimeoutMaxFailures-1 {
		return store.PlanRequiresAction, "auth_page_timeout_exhausted", nil
	}
	if classified.RequiresAction {
		return store.PlanRequiresAction, classified.Code, nil
	}
	next := time.Now().UTC().Add(recoveryRetryDelay(classified, retries))
	return store.PlanRetryWait, classified.Code, &next
}

func confirmationJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func confirmationError(w http.ResponseWriter, status int, code, message string) {
	confirmationJSON(w, status, map[string]any{"success": false, "code": code, "message": message})
}
func (s *planConfirmationService) unavailable(w http.ResponseWriter) bool {
	if s == nil || s.store == nil {
		confirmationError(w, 503, "confirmation_unavailable", "套餐复核暂不可用")
		return true
	}
	return false
}
func validQuery(r *http.Request, allowed ...string) bool {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false
	}
	for key, items := range values {
		found := false
		for _, a := range allowed {
			if key == a {
				found = true
			}
		}
		if !found || len(items) != 1 || (items[0] == "" && key != "q") {
			return false
		}
	}
	return true
}
func (s *planConfirmationService) handleFreeAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		confirmationError(w, 405, "method_not_allowed", "仅支持 GET")
		return
	}
	if s.unavailable(w) {
		return
	}
	if !validQuery(r, "view", "status", "candidate", "q", "sort", "page", "page_size") {
		confirmationError(w, 400, "invalid_filter", "筛选参数无效")
		return
	}
	q := r.URL.Query()
	filter := store.FreeAccountFilter{View: q.Get("view"), Status: q.Get("status"), Candidate: q.Get("candidate"), Q: q.Get("q"), Sort: q.Get("sort")}
	for key, target := range map[string]*int{"page": &filter.Page, "page_size": &filter.PageSize} {
		if value := q.Get(key); value != "" {
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed <= 0 || strings.Trim(value, "0123456789") != "" {
				confirmationError(w, 400, "invalid_filter", "页码无效")
				return
			}
			*target = parsed
		}
	}
	result, err := s.store.ListFreeAccounts(r.Context(), filter)
	if errors.Is(err, store.ErrInvalidFreeAccountFilter) {
		confirmationError(w, 400, "invalid_filter", "筛选参数无效")
		return
	}
	if err != nil {
		confirmationError(w, 503, "confirmation_unavailable", "清单暂不可用")
		return
	}
	if image := accountImageSupplyService; image != nil && image.store == s.store && image.snapshotUnavailable() {
		for _, row := range result.Rows {
			invalidateImageSnapshot(row.ImageSupply)
		}
	}
	confirmationJSON(w, 200, result)
}

// Decode once, rejecting duplicate members as well as unknown fields, arrays,
// null, oversized bodies and trailing data before any durable mutation.
func confirmationBody(w http.ResponseWriter, r *http.Request, allowed ...string) (map[string]json.RawMessage, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		confirmationError(w, 415, "unsupported_media_type", "需要 JSON 请求体")
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			confirmationError(w, 413, "request_too_large", "请求过大")
		} else {
			confirmationError(w, 400, "invalid_request", "无法读取请求")
		}
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		confirmationError(w, 400, "invalid_request", "需要 JSON 对象")
		return nil, false
	}
	values := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err = decoder.Token()
		key, ok := token.(string)
		found := false
		for _, a := range allowed {
			if key == a {
				found = true
			}
		}
		_, duplicate := values[key]
		if err != nil || !ok || !found || duplicate {
			confirmationError(w, 400, "invalid_request", "请求字段无效或重复")
			return nil, false
		}
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil {
			confirmationError(w, 400, "invalid_request", "JSON 格式无效")
			return nil, false
		}
		values[key] = raw
	}
	if _, err = decoder.Token(); err != nil {
		confirmationError(w, 400, "invalid_request", "JSON 格式无效")
		return nil, false
	}
	if _, err = decoder.Token(); err != io.EOF {
		confirmationError(w, 400, "invalid_request", "请求含额外内容")
		return nil, false
	}
	return values, true
}
func (s *planConfirmationService) decorate(ctx context.Context, batch *store.PlanConfirmationBatch) error {
	if batch.Items != nil {
		destination := ""
		if s.recovery != nil && s.recovery.sub2 != nil {
			destination = s.recovery.sub2.destinationKey
		}
		resume, err := s.store.InspectionConfirmationResume(ctx, batch.ID, destination, recoveryAuthPageTimeoutMaxFailures, inspectionResumeFailurePolicy)
		if err != nil {
			return err
		}
		batch.InspectionResume = resume
	}
	if batch.Trigger == "workspace" && batch.State == "active" {
		enabled, err := s.autoEnabled(ctx)
		if err != nil {
			return err
		}
		if !enabled {
			reason := "auto_recovery_disabled"
			batch.PauseReason = &reason
		}
	}
	return nil
}
func (s *planConfirmationService) respondBatch(w http.ResponseWriter, r *http.Request, status int, batch store.PlanConfirmationBatch, err error, reused ...bool) {
	switch {
	case errors.Is(err, store.ErrPlanConfirmationNotFound):
		confirmationError(w, 404, "batch_not_found", "批次不存在")
	case errors.Is(err, store.ErrPlanConfirmationConflict):
		confirmationError(w, 409, "idempotency_conflict", "请求键已用于其他账号集合")
	case errors.Is(err, store.ErrPlanConfirmationInvalid):
		confirmationError(w, 400, "invalid_request", "请求键或账号集合无效")
	case err != nil:
		confirmationError(w, 503, "confirmation_unavailable", "套餐复核暂不可用")
	default:
		if s.decorate(r.Context(), &batch) != nil {
			confirmationError(w, 503, "confirmation_unavailable", "批次暂不可用")
			return
		}
		payload := map[string]any{"success": true, "batch": batch}
		if len(reused) > 0 {
			payload["reused"] = reused[0]
		}
		confirmationJSON(w, status, payload)
	}
}
func (s *planConfirmationService) handleCollection(w http.ResponseWriter, r *http.Request) {
	if s.unavailable(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		if !validQuery(r, "state") || r.URL.Query().Get("state") != "active" {
			confirmationError(w, 400, "invalid_request", "仅支持 state=active")
			return
		}
		batches, err := s.store.ListActivePlanConfirmations(r.Context())
		if err != nil {
			confirmationError(w, 503, "confirmation_unavailable", "批次暂不可用")
			return
		}
		for i := range batches {
			if s.decorate(r.Context(), &batches[i]) != nil {
				confirmationError(w, 503, "confirmation_unavailable", "批次暂不可用")
				return
			}
		}
		confirmationJSON(w, 200, map[string]any{"success": true, "batches": batches})
	case http.MethodPost:
		if r.URL.RawQuery != "" {
			confirmationError(w, 400, "invalid_request", "提交不接受查询参数")
			return
		}
		values, ok := confirmationBody(w, r, "request_key", "account_ids")
		if !ok {
			return
		}
		var key string
		var ids []int64
		if len(values) != 2 || json.Unmarshal(values["request_key"], &key) != nil || json.Unmarshal(values["account_ids"], &ids) != nil {
			confirmationError(w, 400, "invalid_request", "请求键或账号集合无效")
			return
		}
		if s.paused.Load() {
			batch, found, err := s.store.LookupPlanConfirmation(r.Context(), key, ids)
			if err != nil || found {
				s.respondBatch(w, r, 200, batch, err, found)
			} else {
				confirmationError(w, 503, "confirmation_unavailable", "复核消费者已暂停，需重启服务恢复")
			}
			return
		}
		batch, reused, err := s.store.CreatePlanConfirmation(r.Context(), key, ids)
		status := 201
		if reused {
			status = 200
		}
		s.respondBatch(w, r, status, batch, err, reused)
		if err == nil {
			s.notify()
		}
	default:
		confirmationError(w, 405, "method_not_allowed", "不支持该方法")
	}
}
func (s *planConfirmationService) handleAction(w http.ResponseWriter, r *http.Request) {
	if s.unavailable(w) {
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/plan-confirmations/"), "/")
	if len(parts) > 2 || len(parts[0]) != 32 || strings.Trim(parts[0], "0123456789abcdef") != "" {
		confirmationError(w, 404, "batch_not_found", "批次不存在")
		return
	}
	if r.URL.RawQuery != "" {
		confirmationError(w, 400, "invalid_request", "不接受查询参数")
		return
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		batch, err := s.store.GetPlanConfirmation(r.Context(), parts[0])
		s.respondBatch(w, r, 200, batch, err)
		return
	}
	if len(parts) == 2 && parts[1] == "resume-inspection" {
		s.handleInspectionResume(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "stop" {
		if r.Method != http.MethodPost {
			confirmationError(w, 405, "method_not_allowed", "停止仅支持 POST")
			return
		}
		if _, ok := confirmationBody(w, r); !ok {
			return
		}
		batch, err := s.store.StopPlanConfirmation(r.Context(), parts[0])
		s.respondBatch(w, r, 200, batch, err)
		return
	}
	if len(parts) == 1 {
		confirmationError(w, 405, "method_not_allowed", "详情仅支持 GET")
	} else {
		confirmationError(w, 404, "batch_not_found", "批次不存在")
	}
}
