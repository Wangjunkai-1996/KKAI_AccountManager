package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type imageSupplyService struct {
	store         *store.Store
	client        *imageSupplyClient
	checkProxy    func(context.Context, string) (login.ProxyCheckResult, error)
	login         func(context.Context, string, string, string, string, string) (*login.WebImageCredentials, error)
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup
	storageFailed atomic.Bool
	syncError     atomic.Value // last incomplete pass, fixed code only
	loginBrowser  atomic.Pointer[imageLoginBrowserTracker]
	loginWake     chan struct{}
	controlWake   chan struct{}
}

// Only the existing login worker publishes a tracker. A fresh tracker and
// claim identity prevent callbacks from leaking across accounts or retries.
type imageLoginBrowserTracker struct {
	mu sync.Mutex
	store.ImageLoginBrowserObservation
}

func (t *imageLoginBrowserTracker) record(update login.Progress) {
	if !store.ValidImageLoginBrowserStage(update.Stage) || !t.mu.TryLock() {
		return
	}
	defer t.mu.Unlock()
	for _, step := range t.Steps {
		if step.Stage == update.Stage {
			return
		}
	}
	observed := time.Now().UTC()
	t.Steps = append(t.Steps, store.ImageLoginBrowserStep{Stage: update.Stage, ObservedAt: &observed})
}

func (t *imageLoginBrowserTracker) snapshot() store.ImageLoginBrowserObservation {
	if t == nil {
		return store.ImageLoginBrowserObservation{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := t.ImageLoginBrowserObservation
	out.Steps = append([]store.ImageLoginBrowserStep(nil), out.Steps...)
	return out
}

func newImageSupplyService(history *store.Store, service *login.Service) (*imageSupplyService, error) {
	client, configErr := loadImageSupplyClient()
	ctx, cancel := context.WithCancel(context.Background())
	s := &imageSupplyService{store: history, client: client, checkProxy: service.CheckProxy, ctx: ctx, cancel: cancel, login: service.LoginWebImageWithProxiesContext,
		loginWake: make(chan struct{}, 1), controlWake: make(chan struct{}, 1)}
	source, target := "", ""
	if client != nil {
		source, target = client.source, client.target
	}
	if err := history.ConfigureImageSupply(ctx, source, target); err != nil {
		cancel()
		return nil, err
	}
	if configErr != nil {
		log.Print("生图供应配置无效，已暂停该集成；请检查本地配置和密钥文件")
		if err := history.SetImageSupplyStatus(ctx, "configuration", nil); err != nil {
			cancel()
			return nil, err
		}
	}
	return s, nil
}
func (s *imageSupplyService) Start() {
	if s.client == nil {
		return
	}
	s.wg.Add(2)
	go s.loop("login")
	go s.loop("control")
}
func (s *imageSupplyService) Stop() {
	s.cancel()
	s.wg.Wait()
	if s.client != nil {
		s.client.http.CloseIdleConnections()
	}
}
func (s *imageSupplyService) notifyLogin() {
	select {
	case s.loginWake <- struct{}{}:
	default:
	}
}

func (s *imageSupplyService) loop(lane string) {
	defer s.wg.Done()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var nextReconcile time.Time
	wake := s.loginWake
	if lane == "control" {
		wake = s.controlWake
	}
	for s.ctx.Err() == nil {
		if !s.storageFailed.Load() {
			reconciledOld := false
			if lane == "control" {
				s.storageError(s.store.ReconcileImageCredentialRepairs(s.ctx))
				if time.Now().After(nextReconcile) {
					s.reconcile()
					nextReconcile = time.Now().Add(time.Minute)
				}
				// Each pass can inspect one old operation and advance one current
				// task, so neither backlog can starve the other.
				if !s.storageFailed.Load() {
					reconciledOld = s.reconcileSuperseded()
				}
			}
			if !s.storageFailed.Load() {
				task, err := s.store.ClaimImageTask(s.ctx, lane)
				if err != nil {
					s.storageError(err)
				} else if task != nil {
					if lane == "login" {
						s.executeLogin(*task)
					} else {
						s.executeControl(*task)
					}
					continue
				}
			}
			if reconciledOld && !s.storageFailed.Load() {
				continue
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
		}
	}
}

func (s *imageSupplyService) reconcileSuperseded() bool {
	task, err := s.store.NextSupersededImageTask(s.ctx)
	if err != nil {
		s.storageError(err)
		return false
	}
	if task == nil {
		return false
	}
	var row *store.ImageRemoteAccount
	var pointErr error
	if task.SourceInstance != s.client.source || task.TargetInstance != s.client.target {
		pointErr = &imageManagementError{code: "target_instance_mismatch"}
	} else {
		ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
		row, pointErr = s.client.point(ctx, task.AccountID)
		cancel()
	}
	if s.ctx.Err() != nil {
		return false
	}
	if row != nil && (row.AcceptedRevision <= 0 || row.ActiveRevision < 0 || row.ActiveRevision > row.AcceptedRevision || row.CredentialRevision < 0) {
		pointErr = &imageManagementError{code: "invalid_response"}
	}
	settleCtx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	delay := time.Minute
	if pointErr != nil {
		// A failed read supplies no evidence about the older operation.
		row = nil
		var remote *imageManagementError
		if errors.As(pointErr, &remote) {
			if remote.retryAfter > delay {
				delay = remote.retryAfter
			}
			switch remote.code {
			case "configuration", "integration_auth", "target_instance_mismatch":
				s.storageError(s.store.SetImageSupplyStatus(settleCtx, remote.code, nil))
			}
		}
	}
	err = s.store.ReconcileSupersededImageTask(settleCtx, *task, row, time.Now().Add(delay))
	s.storageError(err)
	return err == nil
}
func (s *imageSupplyService) storageError(err error) {
	if err == nil || errors.Is(err, store.ErrImageStale) || errors.Is(err, context.Canceled) {
		return
	}
	s.storageFailed.Store(true)
	log.Print("生图供应存储操作未完成，已暂停 worker；重启后按持久任务恢复")
}
func (s *imageSupplyService) settle(task store.ImageTask, state, reason string, delay time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var next *time.Time
	if delay > 0 {
		at := time.Now().UTC().Add(delay)
		next = &at
	}
	s.storageError(s.store.SettleImageTask(ctx, task, state, reason, next))
}
func (s *imageSupplyService) taskError(task store.ImageTask, err error) {
	switch {
	case errors.Is(err, store.ErrImageStale):
		s.settle(task, "canceled", "source_changed", 0)
	case errors.Is(err, store.ErrImagePaused), errors.Is(err, store.ErrImageUnconfigured):
		s.settle(task, "retry_wait", "supply_paused", time.Minute)
	default:
		s.storageError(err)
	}
}
func (s *imageSupplyService) executeLogin(task store.ImageTask) {
	timeout := *loginTimeout
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	lease, err := s.store.AcquireAccountRecovery(ctx, task.AccountID)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrAccountBusy):
			s.settle(task, "retry_wait", "account_busy", 10*time.Second)
		case errors.Is(err, store.ErrAccountNotFound):
			s.settle(task, "canceled", "account_missing", 0)
		default:
			s.taskError(task, err)
		}
		return
	}
	defer lease.Release()
	release, err := acquireRecoveryLoginSlot(ctx)
	if err != nil {
		s.settle(task, "retry_wait", "interrupted", time.Minute)
		return
	}
	defer func() { release() }()
	credentials, err := s.store.GetCredentialsByID(ctx, task.AccountID)
	if err != nil {
		s.taskError(task, err)
		return
	}
	if credentials.Password == "" {
		s.settle(task, "review_required", "credentials_missing", 0)
		return
	}
	if err = s.store.MarkImageLoginStarted(ctx, task); err != nil {
		s.taskError(task, err)
		return
	}
	proxy, err := savedLoginProxy(ctx, task.AccountID, credentials.Proxy, s.checkProxy, true)
	if err != nil {
		s.loginFailure(task, err, classifyRecoveryLoginError(err).Code, "")
		return
	}
	if err = s.store.BeginImageLoginBrowserAttempt(ctx, task); err != nil {
		s.taskError(task, err)
		return
	}
	browser := &imageLoginBrowserTracker{ImageLoginBrowserObservation: store.ImageLoginBrowserObservation{
		TaskID: task.ID, OperationID: task.OperationID, ClaimGeneration: task.ClaimGeneration,
	}}
	s.loginBrowser.Store(browser)
	defer s.loginBrowser.CompareAndSwap(browser, nil)
	loginCtx := login.WithProgress(login.WithSingleAttempt(ctx), browser.record)
	result, loginErr := s.login(loginCtx, credentials.Email, credentials.Password, credentials.TOTPSecret, proxy, "")
	// Hold the account lease through persistence, release the shared browser slot now.
	release()
	release = func() {}
	if s.ctx.Err() != nil {
		s.settle(task, "retry_wait", "interrupted", time.Minute)
		return
	}
	if loginErr != nil {
		s.loginFailure(task, loginErr, login.DescribeError(loginErr).Code, credentials.Email, browser.snapshot())
		return
	}
	if result == nil || result.AccessToken == "" || result.RefreshToken == "" {
		s.settle(task, "review_required", "credentials_incomplete", 0)
		return
	}
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer finishCancel()
	err = s.store.SaveImageLoginResult(finishCtx, task, store.ImageCredentials{AccessToken: result.AccessToken, RefreshToken: result.RefreshToken, ExpectedEmail: credentials.Email}, browser.snapshot())
	if err != nil {
		s.taskError(task, err)
		return
	}
	select {
	case s.controlWake <- struct{}{}:
	default:
	}
}

func (s *imageSupplyService) loginFailure(task store.ImageTask, failure error, code, submittedEmail string, evidence ...store.ImageLoginBrowserObservation) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	info := login.DescribeError(failure)
	if err := s.store.RecordImageLoginFailure(ctx, task, store.Failure{Stage: info.Stage, Code: code, HTTPStatus: info.HTTPStatus, Retryable: info.Retryable}, evidence...); err != nil {
		cancel()
		s.taskError(task, err)
		return
	}
	// Retirement supersedes this login task with the existing removal command.
	if err := s.store.CheckImageTask(ctx, task); err != nil {
		cancel()
		s.taskError(task, err)
		return
	}
	if terminal, httpStatus, ok := login.WebImageTerminal(failure, submittedEmail); ok {
		err := s.store.RetireImageLoginAccount(ctx, task, submittedEmail, terminal, httpStatus)
		cancel()
		if err != nil {
			s.taskError(task, err)
		}
		return
	}
	state, reason, next := confirmationFailure(failure, task.Attempts)
	cancel()
	directChallenge := task.EnrollmentSource == store.ImageSourceDirect && code == login.LoginErrorCloudflareChallenge && info.Stage == login.LoginStageChallenge
	if state == store.PlanRequiresAction || task.Attempts >= 2 && !directChallenge {
		s.settle(task, "review_required", reason, 0)
		return
	}
	delay := time.Minute
	if task.EnrollmentSource == store.ImageSourceDirect && reason == "challenge" {
		delay = max(delay, recoveryRetryAfterDuration(classifyRecoveryLoginError(failure).RetryAfterSeconds))
		var upstream interface{ RetryAfterDuration() time.Duration }
		if errors.As(failure, &upstream) {
			delay = max(delay, upstream.RetryAfterDuration())
		}
	} else if next != nil {
		delay = time.Until(*next)
	}
	s.settle(task, "retry_wait", reason, delay)
}
func (s *imageSupplyService) executeControl(task store.ImageTask) {
	ctx, cancel := context.WithTimeout(s.ctx, 40*time.Second)
	defer cancel()
	if err := s.store.CheckImageTask(ctx, task); err != nil {
		s.taskError(task, err)
		return
	}
	if task.Phase == "review" {
		waiting, err := s.store.CreateImagePlanConfirmation(ctx, task)
		if err != nil {
			s.taskError(task, err)
			return
		}
		if waiting {
			s.settle(task, "retry_wait", "plan_unconfirmed", time.Minute)
		}
		return
	}
	// A point read precedes every write, including the first. It recovers a
	// receipt lost between target persistence and the local sent checkpoint.
	row, err := s.client.point(ctx, task.AccountID)
	if err != nil {
		s.remoteError(task, err)
		return
	}
	if row != nil {
		if err = s.store.ReconcileImageAccount(ctx, s.client.target, *row); err != nil {
			s.remoteError(task, err)
			return
		}
		if err = s.store.CheckImageTask(ctx, task); err != nil {
			s.taskError(task, err)
			return
		}
		if row.AcceptedRevision == task.ManagedRevision && row.OperationID == task.OperationID {
			s.settle(task, "retry_wait", "pending_validation", 10*time.Second)
			return
		}
		if row.AcceptedRevision >= task.ManagedRevision || row.TerminalBlocked && task.DesiredState == "active" {
			s.settle(task, "review_required", "operation_conflict", 0)
			return
		}
	} else if err = s.store.CheckImagePointMissing(ctx, task); err != nil {
		s.remoteError(task, err)
		return
	}
	// Recheck both intent and the switch before every write. Sent work can
	// still be read back while disabled.
	if err = s.store.MarkImageTaskSent(ctx, task); err != nil {
		if errors.Is(err, store.ErrImageReadOnly) {
			s.settle(task, "retry_wait", "credentials_changed", time.Minute)
		} else {
			s.taskError(task, err)
		}
		return
	}
	task.Sent = true
	row, err = s.client.put(ctx, task)
	if err != nil {
		s.remoteError(task, err)
		return
	}
	if err = s.store.ReconcileImageAccount(ctx, s.client.target, *row); err != nil {
		s.remoteError(task, err)
		return
	}
	s.settle(task, "retry_wait", "pending_validation", 10*time.Second)
}
func (s *imageSupplyService) remoteError(task store.ImageTask, err error) {
	code, delay := "reconcile_conflict", time.Minute
	var failure *imageManagementError
	if errors.As(err, &failure) {
		code = failure.code
		if failure.retryAfter > delay {
			delay = failure.retryAfter
		}
	}
	if errors.Is(err, store.ErrImageStale) {
		code = "target_state_regressed"
	}
	switch code {
	case "invalid_payload", "operation_conflict", "stale_revision", "binding_conflict", "terminal_binding":
		// A fixed protocol rejection is definitive. A prior uncertain write
		// was already checked by the point read for this attempt.
		s.settle(task, "review_required", code, 0)
		return
	}
	if code == "integration_auth" || code == "target_instance_mismatch" || code == "target_state_regressed" || code == "reconcile_conflict" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		s.storageError(s.store.SetImageSupplyStatus(ctx, code, nil))
		cancel()
	}
	// Never discard an uncertain PUT payload. Its point receipt resolves it.
	s.settle(task, "retry_wait", code, delay)
}
func (s *imageSupplyService) reconcile() {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	after := int64(0)
	for {
		rows, next, err := s.client.list(ctx, after)
		if err != nil {
			code := "invalid_response"
			var failure *imageManagementError
			if errors.As(err, &failure) {
				code = failure.code
				if code == "integration_auth" || code == "target_instance_mismatch" {
					s.storageError(s.store.SetImageSupplyStatus(ctx, code, nil))
				}
			}
			if ctx.Err() != nil && (code == "transport" || code == "invalid_response") {
				code = storageErrorCode(ctx.Err())
			}
			s.syncError.Store(code)
			return
		}
		for _, row := range rows {
			if err = s.store.ReconcileImageAccount(ctx, s.client.target, row); err != nil {
				if errors.Is(err, store.ErrImageStale) || errors.Is(err, store.ErrImageConflict) {
					s.syncError.Store("reconcile_conflict")
					reason := store.ImageReconcileConflictReason(err)
					log.Printf("生图供应同步未完成 stage=account code=reconcile_conflict reason=%s", reason)
					s.storageError(s.store.SetImageSupplyStatus(ctx, "reconcile_conflict", nil))
				} else {
					code := storageErrorCode(err)
					if errors.Is(err, store.ErrImageInvalid) {
						code = "invalid_response"
					}
					s.syncError.Store(code)
					s.storageError(err)
				}
				return
			}
		}
		if next == nil {
			break
		}
		after = *next
	}
	now := time.Now().UTC()
	if err := s.store.SetImageSupplyStatus(ctx, "", &now); err != nil {
		s.syncError.Store(storageErrorCode(err))
		s.storageError(err)
		return
	}
	s.syncError.Store("")
}

func imageAPIError(w http.ResponseWriter, err error) {
	status, code := 503, "image_supply_unavailable"
	switch {
	case errors.Is(err, store.ErrImageInvalid):
		status, code = 400, "invalid_request"
	case errors.Is(err, store.ErrImageStale):
		status, code = 409, "version_changed"
	case errors.Is(err, store.ErrImageConflict):
		status, code = 409, "action_conflict"
	case errors.Is(err, store.ErrImageUnconfigured):
		status, code = 409, "not_configured"
	case errors.Is(err, store.ErrImagePaused):
		status, code = 409, "supply_paused"
	}
	confirmationError(w, status, code, "生图供应操作未完成，请刷新后核对状态")
}
func imageFields(w http.ResponseWriter, r *http.Request, fields ...string) (map[string]json.RawMessage, bool) {
	values, ok := confirmationBody(w, r, fields...)
	if !ok {
		return nil, false
	}
	for _, key := range fields {
		if len(values[key]) == 0 || string(values[key]) == "null" {
			confirmationError(w, 400, "invalid_request", "请求缺少字段")
			return nil, false
		}
	}
	return values, true
}
func (s *imageSupplyService) handleSettings(w http.ResponseWriter, r *http.Request) {
	var result store.ImageSupplySettings
	var err error
	switch r.Method {
	case http.MethodGet:
		result, err = s.store.ImageSupplySettings(r.Context())
	case http.MethodPut:
		values, ok := imageFields(w, r, "enabled", "expected_revision")
		if !ok {
			return
		}
		var enabled bool
		var revision int64
		if json.Unmarshal(values["enabled"], &enabled) != nil || json.Unmarshal(values["expected_revision"], &revision) != nil || revision < 0 || revision > imageMaxInteger {
			imageAPIError(w, store.ErrImageInvalid)
			return
		}
		result, err = s.store.SetImageSupplyEnabled(r.Context(), enabled, revision)
	default:
		confirmationError(w, 405, "method_not_allowed", "仅支持 GET 或 PUT")
		return
	}
	if err != nil {
		imageAPIError(w, err)
		return
	}
	code, _ := s.syncError.Load().(string)
	confirmationJSON(w, 200, struct {
		store.ImageSupplySettings
		WorkerPaused bool   `json:"worker_paused"`
		SyncError    string `json:"sync_error"`
	}{result, s.storageFailed.Load(), code})
}
func (s *imageSupplyService) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		confirmationError(w, 405, "method_not_allowed", "仅支持 GET")
		return
	}
	if !validQuery(r, "page", "page_size", "q", "view", "sort") {
		imageAPIError(w, store.ErrImageInvalid)
		return
	}
	q := r.URL.Query()
	filter := store.ImageSupplyFilter{View: q.Get("view"), Q: q.Get("q"), Sort: q.Get("sort"), Page: 1, PageSize: 50}
	var err error
	if q.Has("page") {
		filter.Page, err = strconv.Atoi(q.Get("page"))
		if err != nil {
			imageAPIError(w, store.ErrImageInvalid)
			return
		}
	}
	if q.Has("page_size") {
		filter.PageSize, err = strconv.Atoi(q.Get("page_size"))
		if err != nil {
			imageAPIError(w, store.ErrImageInvalid)
			return
		}
	}
	if filter.View == "" {
		filter.View = "bindings"
	}
	if filter.Page < 1 || filter.Page > 1000000 || filter.PageSize < 1 || filter.PageSize > 100 || len(filter.Q) > 200 {
		imageAPIError(w, store.ErrImageInvalid)
		return
	}
	result, err := s.store.ListImageSupplyAccounts(r.Context(), filter)
	if err != nil {
		imageAPIError(w, err)
		return
	}
	confirmationJSON(w, 200, result)
}
func (s *imageSupplyService) handleActions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		confirmationError(w, 405, "method_not_allowed", "仅支持 POST")
		return
	}
	values, ok := imageFields(w, r, "request_key", "account_id", "action", "expected_revision", "expected_source_version")
	if !ok {
		return
	}
	raw, _ := json.Marshal(values)
	var action store.ImageSupplyAction
	if json.Unmarshal(raw, &action) != nil || action.AccountID <= 0 || action.AccountID > imageMaxInteger || action.ExpectedRevision < 0 || action.ExpectedRevision > imageMaxInteger || action.ExpectedSourceVersion < 0 || action.ExpectedSourceVersion > imageMaxInteger || strings.TrimSpace(action.RequestKey) == "" {
		imageAPIError(w, store.ErrImageInvalid)
		return
	}
	result, reused, err := s.store.ApplyImageSupplyAction(r.Context(), action)
	if err != nil {
		imageAPIError(w, err)
		return
	}
	status := 202
	if reused {
		status = 200
	}
	confirmationJSON(w, status, result)
}
