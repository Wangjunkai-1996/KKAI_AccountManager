package main

// Account recovery is deliberately owned by AUTH. The browser submits only an
// AUTH account id; encrypted credentials stay on the server and the existing
// Sub2 admin API updates the already-imported account.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const recoveryClientID = sub2OAuthClientID

const recoveryAuthPageTimeoutMaxFailures = 3
const recoveryWorkerCount = 2

var (
	errRecoveryNotCandidate = errors.New("当前账号没有可继续的恢复任务")
	errRecoveryManualReview = errors.New("上次恢复未能确认结果，Sub2 调度仍处于暂停状态，请先人工核对")
	accountRecoveryService  *sub2RecoveryService
)

type sub2RecoveryService struct {
	store            *store.Store
	loginWithProxies func(context.Context, string, string, string, string, string) (*login.LoginResult, error)
	checkLoginProxy  func(context.Context, string) (login.ProxyCheckResult, error)
	sub2             *sub2ImportService

	timeout                 time.Duration
	ctx                     context.Context
	cancel                  context.CancelFunc
	wg                      sync.WaitGroup
	wake                    chan struct{}
	recoveryWake            chan struct{}
	activeRecoveryTargets   sync.Map
	activationMu            sync.Mutex
	activationInFlight      atomic.Int64
	activationBlocked       atomic.Bool
	activationDenied        atomic.Bool
	activationWake          chan struct{}
	activationNow           func() time.Time
	paused                  atomic.Bool
	autoRecovery            atomic.Bool
	checker                 *accountCheckService
	monitorMu               sync.Mutex
	monitorWake             chan struct{}
	monitorState            sub2MonitorState
	monitorGeneration       uint64
	tempCleanup             tempCleanupQueue
	scanCursor              monitorScanCursor
	retryMaintenanceID      int64
	retryDueTime            int64
	retryDueID              int64
	workspaceMaintenanceID  int64
	inspectionMu            sync.Mutex
	inspectionCursor        *inspectionCursor
	inspectionHealthMu      sync.Mutex
	inspectionStoreReady    atomic.Bool
	inspectionStorageFailed atomic.Bool
}

type sub2RecoveryRequest struct {
	receipt            *store.AccountDelivery // Only server-side retries can supply a receipt.
	AccountID          int64                  `json:"account_id"`
	ManualAttempt      bool                   `json:"manual_attempt"`
	ExpectedTaskID     *int64                 `json:"expected_task_id"`
	ExpectedRetryCount *int                   `json:"expected_retry_count"`
}

type recoveryOAuthCredentials struct {
	AccessTokenExpiresAt *int64 `json:"-"`
	AccessToken          string `json:"access_token"`
	RefreshToken         string `json:"refresh_token"`
	ClientID             string `json:"client_id"`
	Email                string `json:"email"`
	ChatGPTAccountID     string `json:"chatgpt_account_id"`
	OrganizationID       string `json:"organization_id"`
	PlanType             string `json:"plan_type"`
	ExpiresAt            int64  `json:"expires_at"`
	ExpiresIn            int    `json:"expires_in"`
}

type sub2APIError struct {
	Status            int
	Code              int
	Reason            string
	Message           string
	RetryAfterSeconds int
}

func (e *sub2APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("Sub2 请求失败（HTTP %d）", e.Status)
}

func newSub2RecoveryService(history *store.Store, loginService *login.Service, importer *sub2ImportService) *sub2RecoveryService {
	ctx, cancel := context.WithCancel(context.Background())
	service := &sub2RecoveryService{store: history, sub2: importer, timeout: 6 * time.Minute, ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1), recoveryWake: make(chan struct{}, 1), monitorWake: make(chan struct{}, 1)}
	service.activationWake = make(chan struct{}, plusActivationWorkers)
	service.activationNow = time.Now
	service.monitorState.MonitorInstance = rand.Text()
	service.autoRecovery.Store(envBool("AUTH_AUTO_RECOVERY"))
	if history != nil {
		readCtx, readCancel := context.WithTimeout(ctx, 5*time.Second)
		enabled, saved, err := history.AutoRecoveryEnabled(readCtx)
		readCancel()
		if err != nil {
			service.autoRecovery.Store(false)
			service.monitorState.LastError = "自动恢复设置读取失败，请重新保存开关"
		} else if saved {
			service.autoRecovery.Store(enabled)
		}
	}
	if loginService != nil {
		service.loginWithProxies = loginService.LoginWithProxiesContext
		service.checkLoginProxy = loginService.CheckProxy
	}
	return service
}

func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (s *sub2RecoveryService) configured() bool {
	return s != nil && s.store != nil && s.sub2 != nil && s.sub2.configured()
}

func (s *sub2RecoveryService) Start() {
	if s == nil || s.store == nil || (!s.configured() && s.loginWithProxies == nil) {
		return
	}
	s.wg.Add(2 + recoveryWorkerCount)
	go s.worker()
	if s.configured() {
		if s.sub2.vm2 != nil {
			s.wg.Add(1)
			go s.monitorVM2()
		}
		s.wg.Add(plusActivationWorkers)
		for range plusActivationWorkers {
			go s.plusActivationWorker()
		}
	}
	go s.monitor()
	for range recoveryWorkerCount {
		go s.runWorker(s.recoveryWake, s.processNextRecovery)
	}
	s.notify()
}

func (s *sub2RecoveryService) Stop() {
	if s == nil {
		return
	}
	s.cancel()
	s.wg.Wait()
}

func (s *sub2RecoveryService) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
	select {
	case s.recoveryWake <- struct{}{}:
	default:
	}
}

func (s *sub2RecoveryService) worker() {
	next := 0
	s.runWorker(s.wake, func() bool { return s.processNextWork(&next) })
}

func (s *sub2RecoveryService) runWorker(wake <-chan struct{}, work func() bool) {
	defer s.wg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for s.ctx.Err() == nil && !s.paused.Load() {
		if work() {
			continue
		}
		select {
		case <-s.ctx.Done():
			return
		case <-wake:
		case <-ticker.C:
		}
	}
}

// Maintenance rotates serially without blocking the recovery and delivery
// verification workers. A storage pause stops subsequent claims in both.
func (s *sub2RecoveryService) processNextWork(next *int) bool {
	for n := 0; n < 4; n++ {
		if s.ctx.Err() != nil || s.paused.Load() {
			return false
		}
		queue := (*next + n) % 4
		var worked bool
		switch queue {
		case 0:
			worked = s.processNextCredentialRepair()
		case 1:
			worked = s.configured() && s.processNextRecheck()
		case 2:
			worked = s.processNextInspection()
		case 3:
			worked = s.processNextTempCleanup()
		}
		if worked {
			*next = (queue + 1) % 4
			return true
		}
	}
	return false
}

func (s *sub2RecoveryService) processNextRecovery() bool {
	if !s.configured() {
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	tasks, err := s.store.ListAccountRecoveryTasksForDestination(ctx, store.RecoveryQueued, 32, s.sub2.destinationKey)
	cancel()
	if err != nil {
		if !retryStorageRead(s.ctx, err) && s.ctx.Err() == nil {
			s.pauseRecovery(0, err)
		}
		return false
	}
	for _, task := range tasks {
		if s.ctx.Err() != nil || s.paused.Load() {
			return false
		}
		if s.process(task) {
			return true
		}
	}
	return false
}

func (s *sub2RecoveryService) handleCollection(w http.ResponseWriter, r *http.Request) {
	if !s.configured() || s.paused.Load() {
		recoveryAPIError(w, http.StatusServiceUnavailable, "recovery_unavailable", "Sub2 恢复服务未配置")
		return
	}
	switch r.Method {
	case http.MethodPost:
		var req sub2RecoveryRequest
		if !decodeRecoveryJSON(w, r, &req) {
			return
		}
		if req.AccountID <= 0 {
			recoveryAPIError(w, http.StatusBadRequest, "invalid_account_id", "account_id 必须是正整数")
			return
		}
		if req.ManualAttempt && (req.ExpectedTaskID == nil || req.ExpectedRetryCount == nil) {
			recoveryAPIError(w, http.StatusBadRequest, "recovery_snapshot_required", "请刷新账号状态后重试")
			return
		}
		task, created, err := s.enqueueWithIntent(r.Context(), req.AccountID, req.ManualAttempt, req)
		if err != nil {
			status, code := http.StatusInternalServerError, "recovery_failed"
			var failure *recoveryOperationError
			switch {
			case errors.As(err, &failure) && failure.RequiresAction:
				status, code = http.StatusConflict, failure.Code
			case errors.Is(err, store.ErrAccountDiscarded):
				status, code = http.StatusGone, "account_discarded"
			case errors.Is(err, store.ErrAccountBusy):
				status, code = http.StatusConflict, "recovery_busy"
			case errors.Is(err, store.ErrAccountRecoveryVersionChanged):
				status, code = http.StatusConflict, "recovery_version_changed"
			case errors.Is(err, store.ErrAccountRecoveryStale):
				status, code = http.StatusConflict, "recovery_state_changed"
			case errors.Is(err, store.ErrAccountNotFound):
				status, code = http.StatusNotFound, "account_not_found"
			case errors.Is(err, errRecoveryNotCandidate):
				status, code = http.StatusUnprocessableEntity, "not_recoverable"
			case errors.Is(err, store.ErrAccountRecoveryNotFound):
				status, code = http.StatusUnprocessableEntity, "sub2_binding_missing"
			case errors.Is(err, errRecoveryManualReview):
				status, code = http.StatusConflict, "recovery_manual_review"
			}
			recoveryAPIError(w, status, code, safeRecoveryMessage(err))
			return
		}
		status := http.StatusAccepted
		if !created {
			status = http.StatusOK
		}
		respondJSONStatus(w, status, map[string]any{"success": true, "reused": !created, "task": task})
	case http.MethodGet:
		var task store.AccountRecoveryTask
		var err error
		if raw := strings.TrimSpace(r.URL.Query().Get("task_id")); raw != "" {
			id, parseErr := strconv.ParseInt(raw, 10, 64)
			if parseErr != nil || id <= 0 {
				recoveryAPIError(w, http.StatusBadRequest, "invalid_task_id", "恢复任务 ID 无效")
				return
			}
			task, err = s.store.GetAccountRecoveryTaskByIDForDestination(r.Context(), id, s.sub2.destinationKey)
		} else {
			id, parseErr := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("account_id")), 10, 64)
			if parseErr != nil || id <= 0 {
				recoveryAPIError(w, http.StatusBadRequest, "invalid_account_id", "account_id 必须是正整数")
				return
			}
			task, err = s.store.GetLatestAccountRecoveryTaskForDestination(r.Context(), id, s.sub2.destinationKey)
		}
		if errors.Is(err, store.ErrAccountRecoveryNotFound) {
			recoveryAPIError(w, http.StatusNotFound, "recovery_not_found", "恢复任务不存在")
			return
		}
		if err != nil {
			recoveryAPIError(w, http.StatusInternalServerError, "recovery_read_failed", "读取恢复任务失败")
			return
		}
		respondJSON(w, map[string]any{"success": true, "task": task})
	default:
		recoveryAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "请求方法不支持")
	}
}

func (s *sub2RecoveryService) handleAction(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/account-recovery/"), "/")
	if path == "inspection" || path == "inspection/scope" {
		s.handleInspection(w, r, path == "inspection/scope")
		return
	}
	if path == "check" {
		s.handleRecoveryCheck(w, r)
		return
	}
	if path == "settings" {
		if s == nil || s.store == nil {
			recoveryAPIError(w, http.StatusServiceUnavailable, "recovery_unavailable", "恢复服务不可用")
			return
		}
		switch r.Method {
		case http.MethodGet:
			respondJSON(w, s.recoverySettings())
		case http.MethodPut:
			var req struct {
				Enabled            *bool `json:"enabled"`
				AutoRecoveryEnable *bool `json:"auto_recovery_enabled"`
			}
			if !decodeRecoveryJSON(w, r, &req) {
				return
			}
			enabled := req.Enabled
			if enabled == nil {
				enabled = req.AutoRecoveryEnable
			}
			if enabled == nil {
				recoveryAPIError(w, http.StatusBadRequest, "invalid_request", "enabled 必须是布尔值")
				return
			}
			if err := s.saveRecoverySetting(r.Context(), *enabled); err != nil {
				recoveryAPIError(w, http.StatusServiceUnavailable, "settings_save_failed", "自动恢复设置保存失败")
				return
			}
			s.notifyMonitor()
			respondJSON(w, s.recoverySettings())
		default:
			recoveryAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "请求方法不支持")
		}
		return
	}
	if strings.HasSuffix(path, "/recheck") {
		id, err := strconv.ParseInt(strings.TrimSuffix(path, "/recheck"), 10, 64)
		if err != nil || id <= 0 {
			recoveryAPIError(w, http.StatusBadRequest, "invalid_task_id", "恢复任务 ID 无效")
			return
		}
		s.handleRecheckRetry(w, r, id)
		return
	}
	if strings.HasSuffix(path, "/groups") {
		rawID := strings.TrimSuffix(path, "/groups")
		id, err := strconv.ParseInt(strings.Trim(rawID, "/"), 10, 64)
		if err != nil || id <= 0 {
			recoveryAPIError(w, http.StatusBadRequest, "invalid_task_id", "恢复任务 ID 无效")
			return
		}
		s.handleRecoveryGroupAction(w, r, id)
		return
	}
	if r.Method != http.MethodGet {
		recoveryAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "请求方法不支持")
		return
	}
	id, err := strconv.ParseInt(path, 10, 64)
	if err != nil || id <= 0 {
		recoveryAPIError(w, http.StatusBadRequest, "invalid_task_id", "恢复任务 ID 无效")
		return
	}
	task, err := s.store.GetAccountRecoveryTaskByIDForDestination(r.Context(), id, s.sub2.destinationKey)
	if errors.Is(err, store.ErrAccountRecoveryNotFound) {
		recoveryAPIError(w, http.StatusNotFound, "recovery_not_found", "恢复任务不存在")
		return
	}
	if err != nil {
		recoveryAPIError(w, http.StatusInternalServerError, "recovery_read_failed", "读取恢复任务失败")
		return
	}
	respondJSON(w, map[string]any{"success": true, "task": task})
}

func (s *sub2RecoveryService) enqueue(ctx context.Context, accountID int64) (store.AccountRecoveryTask, bool, error) {
	return s.enqueueWithIntent(ctx, accountID, false)
}

func (s *sub2RecoveryService) enqueueWithIntent(ctx context.Context, accountID int64, manual bool, expected ...sub2RecoveryRequest) (store.AccountRecoveryTask, bool, error) {
	if s.sub2 != nil && s.sub2.vm2.managed(accountID) {
		return store.AccountRecoveryTask{}, false, errVM2
	}
	receiptRetry := len(expected) == 1 && expected[0].receipt != nil
	matchesReceipt := func(task store.AccountRecoveryTask) bool {
		return !receiptRetry || expected[0].ExpectedTaskID != nil && task.ID == *expected[0].ExpectedTaskID &&
			task.DeliveryID == expected[0].receipt.ID && task.AccountID == accountID && task.Purpose == "delivery"
	}
	if failure, err := s.automationFailure(ctx, accountID); err != nil {
		return store.AccountRecoveryTask{}, false, err
	} else if failure != nil && !(manual && manualLoginRetryAllowed(failure.Code)) {
		if failure.Code == "account_discarded" {
			return store.AccountRecoveryTask{}, false, store.ErrAccountDiscarded
		}
		return store.AccountRecoveryTask{}, false, failure
	}
	account, err := s.store.GetAccountByID(ctx, accountID)
	if err != nil {
		return store.AccountRecoveryTask{}, false, err
	}
	if task, found, err := s.store.GetActiveAccountRecoveryTaskForDestination(ctx, accountID, s.sub2.destinationKey); err != nil {
		return task, false, err
	} else if found {
		if !matchesReceipt(task) {
			return task, false, store.ErrAccountRecoveryStale
		}
		if err := s.validateRecoveryCheck(ctx, task); err != nil {
			return task, false, err
		}
		if receiptRetry {
			return task, false, nil
		}
		return task, false, s.store.AttachInspectionRecovery(ctx, task.ID)
	}
	binding, err := s.sub2.store.GetSub2Import(ctx, s.sub2.destinationKey, accountID)
	if err != nil && !errors.Is(err, store.ErrSub2ImportNotFound) {
		return store.AccountRecoveryTask{}, false, &recoveryStorageReadError{err}
	}
	if err != nil || binding.State != "imported" || binding.Sub2AccountID <= 0 {
		return store.AccountRecoveryTask{}, false, store.ErrAccountRecoveryNotFound
	}
	detail, err := s.sub2Account(ctx, binding.Sub2AccountID)
	if err != nil {
		return store.AccountRecoveryTask{}, false, errors.New("Sub2 账号状态暂时无法核对")
	}
	if err := verifyBoundRecoveryIdentity(detail, account, binding); err != nil {
		return store.AccountRecoveryTask{}, false, classifyRecoveryError(err)
	}
	if recoveryAccountDisabled(detail) {
		return store.AccountRecoveryTask{}, false, errors.New("Sub2 账号已被禁用，请先在 Sub2 启用后恢复")
	}
	previous, previousErr := s.store.GetLatestAccountRecoveryTaskForDestination(ctx, accountID, s.sub2.destinationKey)
	if previousErr != nil && !errors.Is(previousErr, store.ErrAccountRecoveryNotFound) {
		return previous, false, previousErr
	}
	if !matchesReceipt(previous) {
		return previous, false, store.ErrAccountRecoveryStale
	}
	if manual && len(expected) > 0 && (expected[0].ExpectedTaskID == nil || expected[0].ExpectedRetryCount == nil || *expected[0].ExpectedTaskID != previous.ID || *expected[0].ExpectedRetryCount != previous.RetryCount) {
		return previous, false, store.ErrAccountRecoveryStale
	}
	superseded, err := s.successfulLoginSupersedesFailure(ctx, previous)
	if err != nil {
		return previous, false, err
	}
	if previousErr == nil && previous.Sub2AccountID == binding.Sub2AccountID &&
		!superseded && (previous.Resumable || previous.RetryAction == "relogin" || manual && manualLoginRetryAllowed(previous.ErrorCode)) && (previous.State == store.RecoveryFailed || previous.State == store.RecoveryUnknown) {
		// Resume is independent of the original 401 and current Sub2 error flag:
		// the successful apply may already have made the account active/paused.
		retryTask := previous
		if previous.ResultCredentialAttemptID == 0 {
			retryTask.RetryAction = "relogin"
		} else if retryTask.RetryAction != "relogin" {
			retryTask.RetryAction = "resume"
		}
		if err := s.verifyRecoveryRetry(ctx, retryTask, detail, account, binding); err != nil {
			return previous, false, err
		}
		var task store.AccountRecoveryTask
		if receiptRetry {
			task, err = s.store.RetryAccountRecoveryTaskForReceipt(ctx, previous, *expected[0].receipt, retryTask.RetryAction == "relogin")
		} else if manual {
			task, err = s.store.RetryManualAccountRecoveryTask(ctx, previous, retryTask.RetryAction == "relogin")
		} else {
			task, err = s.store.RetryAccountRecoveryTask(ctx, previous.ID, retryTask.RetryAction == "relogin")
		}
		if err == nil {
			task.RequeuedByCaller = true
			s.notify()
		} else if !receiptRetry && errors.Is(err, store.ErrAccountRecoveryNotResumable) {
			// Another enqueue may have won the same failed/unknown task between
			// validation and the CAS update. Reuse its active task instead of
			// turning an expected loser into an HTTP 500.
			if active, found, readErr := s.store.GetActiveAccountRecoveryTaskForDestination(ctx, accountID, s.sub2.destinationKey); readErr == nil && found {
				return active, false, nil
			}
		}
		return task, false, err
	}
	if receiptRetry {
		return previous, false, store.ErrAccountRecoveryStale
	}
	if previousErr == nil && previous.RetryAction == "manual" && !superseded {
		return previous, false, errRecoveryManualReview
	}
	original, ok := boolField(detail, "schedulable")
	if !ok {
		return store.AccountRecoveryTask{}, false, errors.New("Sub2 未返回账号调度状态")
	}
	if !original {
		status, _ := detail["status"].(string)
		if !strings.EqualFold(strings.TrimSpace(status), "error") {
			return store.AccountRecoveryTask{}, false, &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
		}
		// Sub2 pauses upstream authentication failures automatically.
		original = true
	}
	checkID, err := s.validateCandidate(ctx, accountID)
	if err != nil {
		return store.AccountRecoveryTask{}, false, err
	}
	if previousErr == nil && previous.CheckID == checkID && previous.State == store.RecoveryCompleted {
		return previous, false, nil
	}
	observed, ok := observedImportOperation(detail, account.ID)
	if !ok {
		return store.AccountRecoveryTask{}, false, store.ErrRecoveryBindingChanged
	}
	binding.ObservedRemoteOperation = &observed
	task, created, err := s.store.CreateBoundAccountRecoveryTask(ctx, binding, checkID, original, manual, previous.ID)
	if err == nil && created {
		s.notify()
	}
	return task, created, err
}

func (s *sub2RecoveryService) validateCandidate(ctx context.Context, accountID int64) (int64, error) {
	check, err := s.store.LatestFinishedAccountCheck(ctx, accountID, s.sub2.destinationKey)
	if err != nil {
		return 0, err
	}
	if !accountCheckRecoveryCandidate(check) {
		return 0, errRecoveryNotCandidate
	}
	return check.ID, nil
}

func (s *sub2RecoveryService) process(task store.AccountRecoveryTask) bool {
	// Older bindings can point at the same Sub2 ID. The account lease alone
	// would not serialize those tasks if their local account IDs differ.
	if _, busy := s.activeRecoveryTargets.LoadOrStore(task.Sub2AccountID, struct{}{}); busy {
		return false
	}
	defer s.activeRecoveryTargets.Delete(task.Sub2AccountID)

	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	claimCtx, cancelClaim := context.WithTimeout(ctx, 5*time.Second)
	defer cancelClaim()
	lease, err := s.store.AcquireAccountRecovery(claimCtx, task.AccountID)
	if err != nil {
		switch {
		case task.State == store.RecoveryQueued:
			// Another owner may still be committing the delivery handoff.
			// Leave its task queued without counting a retry.
			if !errors.Is(err, store.ErrAccountBusy) && !recoveryTaskGone(err) && s.ctx.Err() == nil {
				s.stopRecoveryRead(task.ID, err)
			}
		case errors.Is(err, store.ErrAccountNotFound):
			s.recordRecoveryFailure(task, store.RecoveryValidating, &recoveryOperationError{Code: "account_missing", RequiresAction: true})
		case errors.Is(err, store.ErrAccountBusy):
			s.recordRecoveryFailure(task, store.RecoveryValidating, &recoveryOperationError{Code: "account_busy"})
		default:
			s.recordRecoveryFailure(task, store.RecoveryValidating, &recoveryStorageReadError{err})
		}
		return false
	}
	defer lease.Release()
	if task.State == store.RecoveryQueued {
		if s.paused.Load() || claimCtx.Err() != nil {
			return false
		}
		claimed, err := s.store.ClaimAccountRecoveryTask(claimCtx, task.ID)
		if err != nil {
			if !recoveryTaskGone(err) && !errors.Is(err, store.ErrAccountRecoveryNotQueued) &&
				!(errors.Is(err, store.ErrQueueDeferred) && retryStorageRead(s.ctx, err)) {
				s.pauseRecovery(task.ID, err)
			}
			return false
		}
		task = claimed
	}
	cancelClaim()
	if s.paused.Load() || s.ctx.Err() != nil {
		return false
	}
	s.processClaimed(ctx, task, lease)
	return true
}

func (s *sub2RecoveryService) processClaimed(ctx context.Context, task store.AccountRecoveryTask, lease *store.AccountRecoveryLease) {
	if s.sub2 != nil && s.sub2.vm2.managed(task.AccountID) {
		s.fail(task.ID, store.RecoveryCanceled, "账号已由 vm2 接管")
		return
	}
	if task.ManualAttempt() {
		ctx = login.WithSingleAttempt(ctx)
		task.RetryAction = task.ExecutionRetryAction()
	}
	fail := func(stage string, err error) { s.recordRecoveryFailure(task, stage, err) }
	require := func(stage, code string) { fail(stage, &recoveryOperationError{Code: code, RequiresAction: true}) }
	currentTask, err := s.store.GetAccountRecoveryTaskByID(ctx, task.ID)
	if err != nil {
		if !recoveryTaskGone(err) {
			fail(store.RecoveryValidating, &recoveryStorageReadError{err})
		}
		return
	}
	if currentTask.State == store.RecoveryCompleted || currentTask.State == store.RecoveryCanceled || currentTask.ErrorCode == store.RecoveryPlanUnconfirmed {
		return
	}
	workspacePaused := func() bool {
		if s.paused.Load() || s.ctx.Err() != nil {
			return true
		}
		paused, err := s.store.PauseWorkspaceRecoveryIfDisabled(ctx, task.ID)
		if err != nil {
			s.pauseRecovery(task.ID, err)
		}
		return paused || err != nil
	}
	if workspacePaused() {
		return
	}

	if failure, err := s.recoveryAutomationFailure(ctx, task.AccountID, task.ID); err != nil {
		fail(store.RecoveryValidating, &recoveryStorageReadError{err})
		return
	} else if failure != nil {
		fail(store.RecoveryValidating, failure)
		return
	}
	account, err := s.store.GetAccountByID(ctx, task.AccountID)
	if err != nil {
		if errors.Is(err, store.ErrAccountNotFound) {
			require(store.RecoveryValidating, "account_missing")
		} else {
			fail(store.RecoveryValidating, &recoveryStorageReadError{err})
		}
		return
	}
	if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(ctx, task.ID)); err != nil {
		fail(store.RecoveryValidating, err)
		return
	}
	var checkpointPlan string
	if currentTask.ResultCredentialAttemptID > 0 {
		checkpointPlan, err = s.store.ObservedCredentialPlan(ctx, task.AccountID, currentTask.ResultCredentialAttemptID)
		if err != nil {
			fail(store.RecoveryValidating, &recoveryStorageReadError{err})
			return
		}
		if !store.IsSub2PaidPlan(checkpointPlan) {
			require(store.RecoveryLoginSucceeded, store.RecoveryPlanUnconfirmed)
			return
		}
	}
	binding, err := s.sub2.store.GetSub2Import(ctx, s.sub2.destinationKey, task.AccountID)
	if err != nil && !errors.Is(err, store.ErrSub2ImportNotFound) {
		fail(store.RecoveryValidating, &recoveryStorageReadError{err})
		return
	}
	if err != nil || binding.State != "imported" || binding.Sub2AccountID != task.Sub2AccountID {
		require(store.RecoveryValidating, "identity_changed")
		return
	}
	var frozenBinding, initialGroupsPending bool
	boundGroupID := int64(0)
	if task.Purpose == "delivery" && task.DeliveryID > 0 {
		delivery, err := s.store.GetAccountDelivery(ctx, task.DeliveryID)
		if err != nil {
			fail(store.RecoveryValidating, err)
			return
		}
		frozenBinding = delivery.OriginalBindingID > 0
		if !delivery.MatchesOriginalBinding(binding) {
			require(store.RecoveryValidating, "identity_changed")
			return
		}
		if delivery.State == "canceled" || frozenBinding && delivery.CredentialVersion != task.ResultCredentialAttemptID {
			require(store.RecoveryValidating, "version_changed")
			return
		}
		if frozenBinding && !delivery.AllowCreate && delivery.ImportCredentialVersion == 0 {
			initialGroupsPending, err = s.store.InitialGroupsPending(ctx, delivery)
			if err != nil {
				fail(store.RecoveryValidating, &recoveryStorageReadError{err})
				return
			}
		}
	}
	// An existing binding alone is not proof of a finished first delivery.
	// A later update may finish the original group assignment, but an
	// ungrouped import must not be declared ready.
	unconfirmedGroups := func(detail map[string]any) bool {
		if !initialGroupsPending {
			return false
		}
		groups, valid := sub2GroupIDs(detail)
		return !valid || len(groups) == 0
	}
	if !s.setState(task.ID, store.RecoveryValidating, "正在核对账号绑定和调度状态") {
		return
	}
	detail, err := s.sub2Account(ctx, task.Sub2AccountID)
	if err != nil {
		fail(store.RecoveryValidating, err)
		return
	}
	if err := s.verifyTaskBinding(ctx, task, account, binding, detail); err != nil {
		fail(store.RecoveryValidating, err)
		return
	}
	if frozenBinding && !boundImportMarkerMatches(detail, binding) {
		require(store.RecoveryValidating, "identity_changed")
		return
	}
	if recoveryAccountDisabled(detail) {
		require(store.RecoveryValidating, "account_unavailable")
		return
	}
	if s.stopInspectionPaidRecoveryOnHealthy(ctx, currentTask, detail) {
		return
	}
	scheduled, ok := boolField(detail, "schedulable")
	if !ok {
		require(store.RecoveryValidating, "checkpoint_unconfirmed")
		return
	}
	// A standard probe can change remote status. Leave an operator-paused
	// binding untouched when the delivery has no intent to restore scheduling.
	if frozenBinding && !task.OriginalSchedulable {
		require(store.RecoveryValidating, "manual_pause")
		return
	}
	if initialGroupsPending {
		if _, valid := sub2GroupIDs(detail); !valid {
			require(store.RecoveryValidating, "initial_groups_unconfirmed")
			return
		}
	}
	if task.RetryAction != "" {
		if err := s.verifyRecoveryRetry(ctx, task, detail, account, binding); err != nil {
			fail(task.FailureStage, err)
			return
		}
	} else if status, _ := detail["status"].(string); strings.EqualFold(status, "active") && !scheduled && task.OriginalSchedulable &&
		(task.ResultCredentialAttemptID == 0 || task.Purpose == "delivery" || task.BindingSnapshot != nil && task.BindingSnapshot.InspectionPlanItemID > 0) {
		require(store.RecoveryValidating, "manual_pause")
		return
	}
	if task.ResultCredentialAttemptID == 0 && !task.OriginalSchedulable && scheduled {
		require(store.RecoveryValidating, "manual_pause")
		return
	}
	if task.RetryAction == "" {
		if err := s.validateRecoveryCheck(ctx, task); err != nil {
			fail(store.RecoveryValidating, err)
			return
		}
	}
	var pauseStamp string
	if scheduled {
		if !s.setState(task.ID, store.RecoveryDisablingSchedule, "正在暂时关闭 Sub2 调度") {
			return
		}
		detail, err = s.checkedTaskDetail(ctx, task, account, binding)
		if err != nil {
			fail(store.RecoveryDisablingSchedule, err)
			return
		}
		if s.stopInspectionPaidRecoveryOnHealthy(ctx, currentTask, detail) {
			return
		}
		if now, known := boolField(detail, "schedulable"); !known || !now || recoveryAccountDisabled(detail) {
			require(store.RecoveryDisablingSchedule, "manual_pause")
			return
		}
		var pause map[string]any
		if s.paused.Load() {
			return
		}
		if err := s.setSchedulableReceipt(ctx, task.Sub2AccountID, false, &pause); err != nil {
			fail(store.RecoveryDisablingSchedule, err)
			return
		}
		pauseStamp = sub2PauseReceiptStamp(detail, pause, task.Sub2AccountID)
	}
	var oauth recoveryOAuthCredentials
	if currentTask.ResultCredentialAttemptID > 0 {
		_, saved, readErr := s.store.GetOAuthResultByID(ctx, task.AccountID)
		if readErr != nil {
			fail(store.RecoveryLoginSucceeded, readErr)
			return
		}
		oauth = recoveryOAuthCredentials{AccessToken: saved.AccessToken, RefreshToken: saved.RefreshToken,
			ClientID: recoveryClientID, Email: account.Email, ChatGPTAccountID: saved.ChatGPTAccountID,
			OrganizationID: saved.OrganizationID, PlanType: checkpointPlan, ExpiresAt: saved.ExpiresAt, ExpiresIn: saved.ExpiresIn}
	} else {
		if !s.setState(task.ID, store.RecoveryLoggingIn, "正在重新登录 AUTH 取得新凭据") {
			return
		}
		oauth, err = s.loginAgain(ctx, task, account, binding, lease)
		if err != nil {
			var observation *workspaceLoginObservation
			if errors.As(err, &observation) && task.OriginalSchedulable && pauseStamp != "" {
				latest, readErr := s.sub2Account(withSub2StatusFresh(ctx), task.Sub2AccountID)
				currentStamp, _ := latest["updated_at"].(string)
				scheduled, known := boolField(latest, "schedulable")
				extra, _ := latest["extra"].(map[string]any)
				_, hasMarker := extra["kkai_auth_recovery"]
				if readErr == nil && known && !scheduled && !hasMarker && currentStamp == pauseStamp &&
					verifySub2AccountIdentity(latest, task.Sub2AccountID, task.AccountID, account) == nil && boundImportMarkerMatches(latest, binding) {
					key := fmt.Sprintf("workspace:login:%d", observation.attemptID)
					held, holdErr := s.store.HoldWorkspaceRecovery(ctx, task.AccountID, task.SourceCredentialAttemptID, binding, key, store.WorkspaceRecoveryCheckpoint{TaskID: task.ID, RemoteUpdatedAt: pauseStamp})
					if holdErr != nil {
						fail(store.RecoveryLoggingIn, holdErr)
						return
					}
					if held {
						return
					}
				}
			}
			if observation != nil {
				require(store.RecoveryLoggingIn, describeLoginError(observation.error).Code)
				return
			}
			if !s.paused.Load() {
				fail(store.RecoveryLoggingIn, classifyRecoveryLoginError(err))
			}
			return
		}
	}
	if verifyOAuthIdentity(oauth, account) != nil {
		require(store.RecoveryIdentityVerified, "identity_changed")
		return
	}
	// The login transaction already settled Free and unconfirmed plans.
	if !store.IsSub2PaidPlan(oauth.PlanType) {
		return
	}
	account.ChatGPTAccountID = oauth.ChatGPTAccountID
	account.OrganizationID, account.ExpiresAt = oauth.OrganizationID, oauth.ExpiresAt
	if strings.TrimSpace(oauth.PlanType) != "" {
		account.PlanType = oauth.PlanType
	}
	savedTask, err := s.store.GetAccountRecoveryTaskByID(ctx, task.ID)
	if err != nil {
		fail(store.RecoveryIdentityVerified, &recoveryStorageReadError{err})
		return
	}
	task = savedTask
	if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(ctx, task.ID)); err != nil {
		fail(store.RecoveryIdentityVerified, err)
		return
	}
	if !s.setState(task.ID, store.RecoveryIdentityVerified, "新凭据身份已核对") {
		return
	}
	// Login can take minutes. Re-read the binding and remote ownership before
	// writing; the earlier snapshot cannot authorize overwriting an operator's
	// changes. The API has no conditional write, so retain the post-write gates.
	currentBinding, err := s.sub2.store.GetSub2Import(ctx, s.sub2.destinationKey, task.AccountID)
	if err != nil && !errors.Is(err, store.ErrSub2ImportNotFound) {
		fail(store.RecoveryIdentityVerified, &recoveryStorageReadError{err})
		return
	}
	if err != nil || currentBinding.State != "imported" || currentBinding.ID != binding.ID ||
		currentBinding.Sub2AccountID != binding.Sub2AccountID || currentBinding.OperationID != binding.OperationID || currentBinding.CredentialVersion != binding.CredentialVersion {
		require(store.RecoveryIdentityVerified, "identity_changed")
		return
	}
	beforeApply, err := s.sub2Account(withSub2StatusFresh(ctx), task.Sub2AccountID)
	if err != nil {
		fail(store.RecoveryIdentityVerified, err)
		return
	}
	if err := s.verifyTaskBinding(ctx, task, account, currentBinding, beforeApply); err != nil {
		fail(store.RecoveryIdentityVerified, err)
		return
	}
	if recoveryAccountDisabled(beforeApply) {
		require(store.RecoveryIdentityVerified, "account_unavailable")
		return
	}
	if s.stopInspectionPaidRecoveryOnHealthy(ctx, task, beforeApply) {
		return
	}
	if value, ok := boolField(beforeApply, "schedulable"); !ok || value {
		require(store.RecoveryIdentityVerified, "manual_pause")
		return
	}
	previousExtra, _ := detail["extra"].(map[string]any)
	currentExtra, _ := beforeApply["extra"].(map[string]any)
	if !reflect.DeepEqual(previousExtra["kkai_auth_import"], currentExtra["kkai_auth_import"]) ||
		!recoveryMarkerMatches(beforeApply, task) && !reflect.DeepEqual(previousExtra["kkai_auth_recovery"], currentExtra["kkai_auth_recovery"]) {
		require(store.RecoveryIdentityVerified, "identity_changed")
		return
	}
	if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(ctx, task.ID)); err != nil {
		fail(store.RecoveryIdentityVerified, err)
		return
	}
	// A verified remote checkpoint already contains this version. Re-probe it
	// without rewriting credentials or clearing an error raised by Sub2.
	alreadyApplied := recoveryMarkerMatches(beforeApply, task)
	if alreadyApplied && verifySub2RecoveryMetadata(beforeApply, task.Sub2AccountID, task.AccountID, account, binding) != nil {
		require(store.RecoveryIdentityVerified, "identity_changed")
		return
	}
	if !alreadyApplied {
		special, _, _, fenceErr := s.store.WorkspaceRecoveryFence(ctx, task, currentBinding)
		if fenceErr != nil {
			fail(store.RecoveryIdentityVerified, workspaceFenceReadError(fenceErr))
			return
		}
		if special {
			if err := s.verifyRecoveryRetry(ctx, task, beforeApply, account, currentBinding); err != nil {
				fail(store.RecoveryIdentityVerified, err)
				return
			}
		}
		if !s.setState(task.ID, store.RecoveryApplyingCredentials, "正在写回原 Sub2 账号") {
			return
		}
		if frozenBinding {
			started, err := s.store.StartBoundDeliveryApply(ctx, task)
			if err != nil {
				s.pauseRecovery(task.ID, err)
				return
			}
			if !started {
				require(store.RecoveryApplyingCredentials, "checkpoint_unconfirmed")
				return
			}
		}
		if workspacePaused() {
			return
		}
		if err := s.applyCredentials(ctx, task, binding, oauth); err != nil {
			var checkpoint *recoveryApplyCheckpointError
			if errors.As(err, &checkpoint) {
				s.pauseRecovery(task.ID, checkpoint)
			} else {
				fail(store.RecoveryApplyingCredentials, err)
			}
			return
		}
	}
	after, err := s.checkedTaskDetail(ctx, task, account, binding)
	if err != nil {
		fail(store.RecoveryCredentialsApplied, err)
		return
	}
	if verifySub2RecoveryMetadata(after, task.Sub2AccountID, task.AccountID, account, binding) != nil || !recoveryMarkerMatches(after, task) {
		require(store.RecoveryCredentialsApplied, "identity_changed")
		return
	}
	if recoveryAccountDisabled(after) {
		require(store.RecoveryCredentialsApplied, "account_unavailable")
		return
	}
	if value, ok := boolField(after, "schedulable"); !ok || value {
		require(store.RecoveryCredentialsApplied, "manual_pause")
		return
	}
	if !s.setState(task.ID, store.RecoveryCredentialsApplied, "凭据已写回，正在通过 Sub2 检测可用性") {
		return
	}
	if workspacePaused() {
		return
	}
	if err := s.verifySub2AccountProbe(ctx, task.Sub2AccountID); err != nil {
		failure := classifyRecoveryError(err)
		if workspaceIssue(failure.Code) {
			key := fmt.Sprintf("workspace:sub2:%d:%d:writeback:0", task.ID, task.ResultCredentialAttemptID)
			if err := s.store.RecordWorkspaceProbe(ctx, task, binding, failure.Code, key); err != nil {
				fail(store.RecoveryCredentialsApplied, err)
				return
			}
			// Confirm the same paused revision on both sides of the probe.
			latest, readErr := s.sub2Account(withSub2StatusFresh(ctx), task.Sub2AccountID)
			oldStamp, _ := after["updated_at"].(string)
			newStamp, _ := latest["updated_at"].(string)
			paused, known := boolField(latest, "schedulable")
			if readErr == nil && known && !paused && oldStamp != "" && oldStamp == newStamp && recoveryMarkerMatches(latest, task) && verifySub2RecoveryMetadata(latest, task.Sub2AccountID, task.AccountID, account, binding) == nil {
				held, holdErr := s.store.HoldWorkspaceRecovery(ctx, task.AccountID, task.ResultCredentialAttemptID, binding, key, store.WorkspaceRecoveryCheckpoint{TaskID: task.ID, RemoteUpdatedAt: newStamp})
				if holdErr != nil {
					fail(store.RecoveryCredentialsApplied, holdErr)
					return
				}
				if held {
					return
				}
			}
			require(store.RecoveryCredentialsApplied, failure.Code)
			return
		}
		if accountDeactivationConfirmed(failure.Code) {
			latest, readErr := s.checkedTaskDetail(ctx, task, account, binding)
			if readErr != nil {
				fail(store.RecoveryCredentialsApplied, readErr)
				return
			}
			if !recoveryMarkerMatches(latest, task) {
				require(store.RecoveryCredentialsApplied, "checkpoint_unconfirmed")
				return
			}
			if err := s.handleOfficialSub2Probe(ctx, lease, binding, task.ResultCredentialAttemptID, failure); err != nil {
				fail(store.RecoveryCredentialsApplied, err)
			}
			return
		}
		fail(store.RecoveryCredentialsApplied, err)
		return
	}
	beforeEnable, err := s.checkedTaskDetail(ctx, task, account, binding)
	if err != nil {
		fail(store.RecoveryEnablingSchedule, err)
		return
	}
	if verifySub2RecoveryMetadata(beforeEnable, task.Sub2AccountID, task.AccountID, account, binding) != nil || !recoveryMarkerMatches(beforeEnable, task) {
		require(store.RecoveryEnablingSchedule, "identity_changed")
		return
	}
	if err := verifySub2RecoveryRuntime(beforeEnable); err != nil {
		fail(store.RecoveryEnablingSchedule, err)
		return
	}
	if task.OriginalSchedulable {
		readCleanupDetail := func(readCtx context.Context) (map[string]any, error) {
			if s.paused.Load() || s.ctx.Err() != nil {
				return nil, &recoveryOperationError{Code: "interrupted"}
			}
			if failure, err := s.automationFailure(readCtx, task.AccountID); err != nil {
				return nil, &recoveryStorageReadError{err}
			} else if failure != nil {
				return nil, failure
			}
			if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(readCtx, task.ID)); err != nil {
				return nil, err
			}
			latest, err := s.checkedTaskDetail(readCtx, task, account, binding)
			if err != nil {
				return nil, err
			}
			if !recoveryMarkerMatches(latest, task) || verifySub2RecoveryMetadata(latest, task.Sub2AccountID, task.AccountID, account, binding) != nil {
				return nil, &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
			}
			if err := verifySub2RecoveryRuntime(latest); err != nil {
				return nil, err
			}
			if scheduled, known := boolField(latest, "schedulable"); !known || scheduled {
				return nil, &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
			}
			return latest, nil
		}
		// The active task already owns this pause and its saved credentials.
		// Cleanup failures resume this checkpoint without another login/apply.
		beforeEnable, err = s.clearTempAfterProbe(ctx, task.Sub2AccountID, after, readCleanupDetail)
		if err != nil {
			fail(store.RecoveryEnablingSchedule, err)
			return
		}
	}
	if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(ctx, task.ID)); err != nil {
		fail(store.RecoveryEnablingSchedule, err)
		return
	}
	if task.Purpose == "delivery" && task.DeliveryID > 0 {
		delivery, err := s.store.GetAccountDelivery(ctx, task.DeliveryID)
		if err != nil {
			fail(store.RecoveryEnablingSchedule, err)
			return
		}
		latestBinding, err := s.store.GetSub2Import(ctx, s.sub2.destinationKey, task.AccountID)
		if err != nil || latestBinding.ID != binding.ID || latestBinding.Sub2AccountID != binding.Sub2AccountID ||
			latestBinding.OperationID != binding.OperationID || !delivery.MatchesOriginalBinding(latestBinding) {
			require(store.RecoveryEnablingSchedule, "identity_changed")
			return
		}
		boundGroupID = delivery.Options.BoundGroupID
		if boundGroupID > 0 {
			if err := s.sub2.applyBoundDeliveryGroup(ctx, task, latestBinding, delivery); err != nil {
				fail(store.RecoveryEnablingSchedule, err)
				return
			}
		} else if delivery.AllowCreate || delivery.ImportCredentialVersion > 0 || initialGroupsPending {
			if err := s.sub2.applyDeliveryGroups(ctx, task, binding, beforeEnable, initialGroupsPending); err != nil {
				fail(store.RecoveryEnablingSchedule, err)
				return
			}
		}
	}
	if !task.OriginalSchedulable {
		if !s.setState(task.ID, store.RecoveryCompleted, "凭据已更新，Sub2 检测通过并保持原调度状态") {
			s.pauseRecoverySchedule(task, account, binding)
		}
		return
	}
	if !s.setState(task.ID, store.RecoveryEnablingSchedule, "检测成功，正在开启 Sub2 调度") {
		return
	}
	if workspacePaused() {
		return
	}
	if failure, err := s.automationFailure(ctx, task.AccountID); err != nil {
		fail(store.RecoveryEnablingSchedule, err)
		return
	} else if failure != nil {
		fail(store.RecoveryEnablingSchedule, failure)
		return
	}
	finalDetail, readErr := s.checkedTaskDetail(ctx, task, account, binding)
	if readErr != nil {
		fail(store.RecoveryEnablingSchedule, readErr)
		return
	}
	if !recoveryMarkerMatches(finalDetail, task) || verifySub2RecoveryMetadata(finalDetail, task.Sub2AccountID, task.AccountID, account, binding) != nil {
		require(store.RecoveryEnablingSchedule, "checkpoint_unconfirmed")
		return
	}
	if err := verifySub2RecoveryRuntime(finalDetail); err != nil {
		fail(store.RecoveryEnablingSchedule, err)
		return
	}
	if unconfirmedGroups(finalDetail) {
		require(store.RecoveryEnablingSchedule, "initial_groups_unconfirmed")
		return
	}
	if !matchesBoundDeliveryGroup(finalDetail, boundGroupID) {
		require(store.RecoveryEnablingSchedule, "group_conflict")
		return
	}
	if s.paused.Load() {
		return
	}
	if err := s.setSchedulable(ctx, task.Sub2AccountID, true); err != nil {
		s.pauseRecoverySchedule(task, account, binding)
		fail(store.RecoveryEnablingSchedule, err)
		return
	}
	enabled, err := s.checkedTaskDetail(ctx, task, account, binding)
	if err != nil {
		s.pauseRecoverySchedule(task, account, binding)
		fail(store.RecoveryEnablingSchedule, err)
		return
	}
	if verifySub2RecoveryMetadata(enabled, task.Sub2AccountID, task.AccountID, account, binding) != nil || !recoveryMarkerMatches(enabled, task) {
		s.pauseRecoverySchedule(task, account, binding)
		require(store.RecoveryEnablingSchedule, "checkpoint_unconfirmed")
		return
	}
	if err := verifySub2RecoveryRuntime(enabled); err != nil {
		s.pauseRecoverySchedule(task, account, binding)
		fail(store.RecoveryEnablingSchedule, err)
		return
	}
	if unconfirmedGroups(enabled) {
		s.pauseRecoverySchedule(task, account, binding)
		require(store.RecoveryEnablingSchedule, "initial_groups_unconfirmed")
		return
	}
	if !matchesBoundDeliveryGroup(enabled, boundGroupID) {
		s.pauseRecoverySchedule(task, account, binding)
		require(store.RecoveryEnablingSchedule, "group_conflict")
		return
	}
	value, ok := boolField(enabled, "schedulable")
	if !ok || !value {
		s.pauseRecoverySchedule(task, account, binding)
		require(store.RecoveryEnablingSchedule, "checkpoint_unconfirmed")
		return
	}
	completion := "凭据已更新，Sub2 检测通过并已开启调度"
	if schedulingErr := verifySub2Scheduling(enabled, true); schedulingErr != nil {
		completion = "凭据已更新，调度开关已开启；" + safeRecoveryMessage(schedulingErr)
	}
	if summary := tempCleanupSummary(enabled); summary != "" {
		completion += "；" + summary
	}
	if !s.setState(task.ID, store.RecoveryCompleted, completion) {
		s.pauseRecoverySchedule(task, account, binding)
	}
}

func (s *sub2RecoveryService) handleOfficialSub2Probe(ctx context.Context, lease *store.AccountRecoveryLease, binding store.Sub2Import, version int64, failure *recoveryOperationError) error {
	event := store.LifecycleEvent{
		Source: "official", Status: "deleted_or_deactivated", Code: failure.Code, HTTPStatus: failure.HTTPStatus,
		Reason: failure.Error(), DedupeKey: binding.OfficialCleanupEvidenceKey(version),
	}
	if err := s.store.MarkOfficialUnavailable(ctx, binding.AccountID, version, binding, event); err != nil {
		return err
	}
	binding.State = "cleanup_pending"
	binding.CredentialVersion = version
	if err := s.sub2.deleteDeletedAccountWithLease(ctx, lease, binding.AccountID, version, binding); err != nil {
		log.Printf("官方终态清理未确认: account_id=%d", binding.AccountID)
	}
	return nil
}

// An unconfirmed enable can only be compensated on the same owned checkpoint.
func (s *sub2RecoveryService) pauseRecoverySchedule(task store.AccountRecoveryTask, account store.Account, binding store.Sub2Import) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	current, err := s.store.GetLatestAccountRecoveryTaskForDestination(ctx, task.AccountID, s.sub2.destinationKey)
	if err != nil || current.ID != task.ID || current.State != store.RecoveryEnablingSchedule || current.ResultCredentialAttemptID != task.ResultCredentialAttemptID || s.store.ValidateAccountRecoveryVersion(ctx, task.ID) != nil {
		return
	}
	detail, err := s.checkedTaskDetail(ctx, task, account, binding)
	if err != nil || !recoveryMarkerMatches(detail, task) || verifySub2RecoveryMetadata(detail, task.Sub2AccountID, task.AccountID, account, binding) != nil {
		return
	}
	scheduled, known := boolField(detail, "schedulable")
	if !known || !scheduled || recoveryAccountDisabled(detail) {
		return
	}
	if err := s.setSchedulable(ctx, task.Sub2AccountID, false); err != nil {
		log.Printf("恢复任务无法确认暂停调度：sub2_account_id=%d", task.Sub2AccountID)
	}
}

type workspaceLoginObservation struct {
	error
	attemptID int64
}

func (e *workspaceLoginObservation) Unwrap() error { return e.error }

func (s *sub2RecoveryService) loginAgain(ctx context.Context, task store.AccountRecoveryTask, account store.Account, binding store.Sub2Import, lease *store.AccountRecoveryLease) (recoveryOAuthCredentials, error) {
	var out recoveryOAuthCredentials
	taskID := task.ID
	if failure, err := s.recoveryAutomationFailure(ctx, account.ID, taskID); err != nil {
		return out, err
	} else if failure != nil {
		return out, failure
	}
	if s.loginWithProxies == nil {
		return out, &recoveryOperationError{Code: "configuration", RequiresAction: true}
	}
	credentials, err := s.store.GetCredentialsByID(ctx, account.ID)
	if err != nil {
		return out, err
	}
	if strings.TrimSpace(credentials.Password) == "" {
		return out, &recoveryOperationError{Code: "login_required", RequiresAction: true}
	}
	credentials.Proxy, err = s.recoveryLoginProxy(ctx, account, taskID, credentials.Proxy)
	if err != nil {
		return out, err
	}
	expectedCredentialVersion, err := s.store.GetAccountCredentialVersion(ctx, account.ID)
	if err != nil {
		return out, err
	}
	release, err := acquireRecoveryLoginSlot(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	loginDetail, err := s.checkedTaskDetail(ctx, task, account, binding)
	if err != nil {
		return out, classifyRecoveryError(err)
	}
	if value, known := boolField(loginDetail, "schedulable"); !known || value || recoveryAccountDisabled(loginDetail) {
		return out, &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
	}
	if s.paused.Load() {
		return out, &recoveryOperationError{Code: "interrupted"}
	}
	persistCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, attempt, err := lease.BeginAttempt(persistCtx, store.Credentials{Email: credentials.Email, Password: credentials.Password, TOTPSecret: credentials.TOTPSecret, EmailCodeURL: credentials.EmailCodeURL, Proxy: credentials.Proxy, ExistingAccountID: account.ID, SingleAttempt: login.IsSingleAttempt(ctx)})
	cancel()
	if err != nil {
		return out, err
	}
	defer attempt.Release()
	result, loginErr := s.loginWithProxies(login.WithEmailCodeURL(ctx, credentials.EmailCodeURL), credentials.Email, credentials.Password, credentials.TOTPSecret, credentials.Proxy, "")
	finishCtx, finishCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer finishCancel()
	if loginErr == nil && result != nil {
		loginErr = verifyStoredOAuthSubject(finishCtx, s.store, account.ID, result.AccessToken)
	}
	if loginErr != nil {
		info := describeLoginError(loginErr)
		if err := lease.FinishAttempt(finishCtx, taskID, attempt.ID, false, nil, &store.Failure{Stage: info.Stage, Code: info.Code, HTTPStatus: info.HTTPStatus, Retryable: info.Retryable, Message: info.Message, AccountStatus: info.AccountStatus}); err != nil {
			if !recoveryTaskGone(err) {
				s.pauseRecovery(taskID, err)
			}
			return out, errors.New("AUTH 登录结果保存失败")
		}
		if accountDeactivationConfirmed(info.Code) {
			if err := s.sub2.deleteDeletedAccountWithLease(finishCtx, lease, account.ID, expectedCredentialVersion); err != nil {
				log.Printf("检测确认账号已停用，但清理 Sub2 账号失败: account_id=%d", account.ID)
			}
		}
		if workspaceIssue(info.Code) {
			return out, &workspaceLoginObservation{error: loginErr, attemptID: attempt.ID}
		}
		return out, loginErr
	}
	if result == nil || strings.TrimSpace(result.AccessToken) == "" || strings.TrimSpace(result.RefreshToken) == "" {
		if err := lease.FinishAttempt(finishCtx, taskID, attempt.ID, false, nil, &store.Failure{Stage: login.LoginStageUnknown, Code: login.LoginErrorUnknown, Message: "登录未返回完整凭据"}); err != nil {
			if !recoveryTaskGone(err) {
				s.pauseRecovery(taskID, err)
			}
			return out, errors.New("AUTH 登录结果保存失败")
		}
		return out, errors.New("login returned incomplete credentials")
	}
	out = recoveryOAuthCredentials{AccessToken: result.AccessToken, RefreshToken: result.RefreshToken, ClientID: recoveryClientID, Email: result.Email, ChatGPTAccountID: result.ChatGPTAccountID, OrganizationID: result.OrganizationID, PlanType: result.PlanType, ExpiresAt: result.ExpiresAt, ExpiresIn: result.ExpiresIn, AccessTokenExpiresAt: result.AccessTokenExpiresAt}
	if err := verifyOAuthIdentity(out, account); err != nil {
		if err := lease.FinishAttempt(finishCtx, taskID, attempt.ID, false, nil, &store.Failure{Stage: login.LoginStageToken, Code: "identity_mismatch", Message: "新登录账号身份与原账号不一致"}); err != nil {
			if !recoveryTaskGone(err) {
				s.pauseRecovery(taskID, err)
			}
			return out, errors.New("AUTH 登录结果保存失败")
		}
		return recoveryOAuthCredentials{}, &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	stored := &store.Result{AccessToken: out.AccessToken, RefreshToken: out.RefreshToken, ChatGPTAccountID: out.ChatGPTAccountID, OrganizationID: out.OrganizationID, PlanType: out.PlanType, ExpiresAt: out.ExpiresAt, ExpiresIn: out.ExpiresIn, AccessTokenExpiresAt: out.AccessTokenExpiresAt}
	if err := lease.FinishAttempt(finishCtx, taskID, attempt.ID, true, stored, nil); err != nil {
		if errors.Is(err, store.ErrRecoveryBindingChanged) {
			// The success transaction was rolled back. Close the login attempt
			// without adopting credentials from a different workspace.
			if closeErr := lease.FinishAttempt(finishCtx, taskID, attempt.ID, false, nil, &store.Failure{Stage: login.LoginStageToken, Code: "workspace_target_changed", Message: "授权结果与原绑定工作区不一致"}); closeErr != nil {
				s.pauseRecovery(taskID, closeErr)
				return recoveryOAuthCredentials{}, closeErr
			}
			return recoveryOAuthCredentials{}, classifyRecoveryError(err)
		}
		if !recoveryTaskGone(err) {
			s.pauseRecovery(taskID, err)
		}
		return recoveryOAuthCredentials{}, errors.New("AUTH 登录结果保存失败")
	}
	return out, nil
}

func acquireRecoveryLoginSlot(ctx context.Context) (func(), error) {
	if loginSlots == nil {
		return func() {}, nil
	}
	select {
	case loginSlots <- struct{}{}:
		return func() { <-loginSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// A queued local check must still describe the current credential version.
// Remote recovery tasks and saved credential checkpoints have their own fences.
func (s *sub2RecoveryService) validateRecoveryCheck(ctx context.Context, task store.AccountRecoveryTask) error {
	if task.CheckID == 0 || task.Purpose == "delivery" || task.ResultCredentialAttemptID > 0 {
		return nil
	}
	check, err := s.store.LatestFinishedAccountCheck(ctx, task.AccountID, s.sub2.destinationKey)
	if err != nil {
		return &recoveryStorageReadError{err}
	}
	if accountCheckRecoveryCandidate(check) && check.ID == task.CheckID &&
		check.CredentialAttemptID != nil && *check.CredentialAttemptID == task.SourceCredentialAttemptID {
		return nil
	}
	// A new credential rejected by Sub2 after an earlier successful login has
	// independent remote evidence. Its old AUTH observation is superseded.
	if check != nil && check.ID == task.CheckID && check.CredentialAttemptID != nil &&
		*check.CredentialAttemptID < task.SourceCredentialAttemptID && task.ExecutionRetryAction() == "relogin" {
		return nil
	}
	return &recoveryOperationError{Code: "version_changed", RequiresAction: true}
}

func (s *sub2RecoveryService) sub2Account(ctx context.Context, id int64) (map[string]any, error) {
	// Capture ownership before the request: a late 404 cannot retire a new
	// operation which happens to reuse the same remote ID.
	bindings, err := s.store.ListSub2ImportsForRemoteID(ctx, s.sub2.destinationKey, id)
	if err != nil {
		return nil, err
	}
	if len(bindings) > 1 {
		return nil, &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	var snapshot *store.Sub2Import
	for _, binding := range bindings {
		if binding.DestinationKey == s.sub2.destinationKey && binding.Sub2AccountID == id {
			if binding.State == store.Sub2RemoteMissing {
				return nil, &recoveryOperationError{Code: "sub2_account_missing", RequiresAction: true}
			}
			if binding.State == "imported" {
				snapshot = &binding
			}
		}
	}
	var detail map[string]any
	status, err := s.sub2.apiJSONStatus(ctx, http.MethodGet, "/admin/accounts/"+strconv.FormatInt(id, 10), nil, &detail)
	if isSub2NotFound(err) && snapshot != nil {
		if markErr := s.sub2.markBindingRemoteMissing(ctx, *snapshot); markErr != nil {
			return nil, markErr
		}
		return nil, &recoveryOperationError{Code: "sub2_account_missing", HTTPStatus: http.StatusNotFound, RequiresAction: true}
	}
	if err != nil && status > 0 {
		var classified *recoveryOperationError
		if !errors.As(err, &classified) {
			err = recoveryHTTPError(status, 0)
		}
	}
	return detail, err
}

func (s *sub2RecoveryService) setSchedulable(ctx context.Context, id int64, enabled bool) error {
	return s.setSchedulableReceipt(ctx, id, enabled, nil)
}

func (s *sub2RecoveryService) setSchedulableReceipt(ctx context.Context, id int64, enabled bool, out *map[string]any) error {
	bindings, err := s.store.ListSub2ImportsForRemoteID(ctx, s.sub2.destinationKey, id)
	if err != nil {
		return err
	}
	for _, binding := range bindings {
		if err := s.inspectionBindingGate(ctx, binding); err != nil {
			return err
		}
		if binding.State == store.Sub2CleanupQuarantined {
			return store.ErrSub2CleanupQuarantined
		}
		if binding.State == store.Sub2RemoteMissing {
			return &recoveryOperationError{Code: "sub2_account_missing", RequiresAction: true}
		}
	}
	var response any
	if out != nil {
		response = out
	}
	return s.sub2JSONBody(ctx, http.MethodPost, "/admin/accounts/"+strconv.FormatInt(id, 10)+"/schedulable", map[string]any{"schedulable": enabled}, response)
}

type recoveryApplyCheckpointError struct{ error }

func (s *sub2RecoveryService) applyCredentials(ctx context.Context, task store.AccountRecoveryTask, binding store.Sub2Import, credentials recoveryOAuthCredentials) error {
	if s.paused.Load() {
		return &recoveryOperationError{Code: "interrupted"}
	}
	if failure, err := s.automationFailure(ctx, task.AccountID); err != nil {
		return err
	} else if failure != nil {
		return failure
	}
	dispatched, err := s.store.StartRecoveryApply(ctx, task, binding)
	if errors.Is(err, store.ErrInspectionStale) {
		return &recoveryOperationError{Code: "inspection_scope_paused"}
	}
	if err != nil {
		if errors.Is(err, store.ErrRecoveryBindingChanged) || errors.Is(err, store.ErrRecoveryBindingUnconfirmed) {
			return err
		}
		return &recoveryApplyCheckpointError{err}
	}
	if !dispatched {
		return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
	}
	values := map[string]any{"access_token": credentials.AccessToken, "refresh_token": credentials.RefreshToken, "client_id": recoveryClientID,
		"organization_id": credentials.OrganizationID}
	if strings.TrimSpace(credentials.PlanType) != "" {
		values["plan_type"] = credentials.PlanType
	}
	if credentials.Email != "" {
		values["email"] = credentials.Email
	}
	if credentials.ChatGPTAccountID != "" {
		values["chatgpt_account_id"] = credentials.ChatGPTAccountID
	}
	if credentials.ExpiresAt > 0 {
		values["expires_at"] = credentials.ExpiresAt
	}
	return s.sub2JSONBody(ctx, http.MethodPost, "/admin/accounts/"+strconv.FormatInt(task.Sub2AccountID, 10)+"/apply-oauth-credentials", map[string]any{"type": "oauth", "credentials": values, "extra": map[string]any{"kkai_auth_recovery": map[string]any{"task_id": task.ID, "credential_attempt_id": task.ResultCredentialAttemptID}}}, nil)
}

func (s *sub2RecoveryService) setState(id int64, state, message string) bool {
	err := s.persistRecoveryState(func(ctx context.Context) error {
		_, err := s.store.UpdateAccountRecoveryTask(ctx, id, state, message)
		return err
	})
	if err != nil {
		// Account deletion cascades the recovery task. Its worker is already
		// obsolete; do not turn that expected race into a global storage pause.
		if recoveryTaskGone(err) {
			return false
		}
		s.pauseRecovery(id, err)
		return false
	}
	return true
}

func (s *sub2RecoveryService) fail(id int64, state, message string) { s.setState(id, state, message) }

func recoveryTaskRetryDelay(task store.AccountRecoveryTask, failure *recoveryOperationError) time.Duration {
	previousFailures := task.RetryCount
	if task.Purpose == "delivery" && failure.Code == "probe_failed" && failure.RetryAfterSeconds <= 0 {
		// Fresh credentials can take time to work through Sub2. Try two short
		// rechecks before the normal five-minute exponential backoff.
		if previousFailures < 2 {
			return time.Duration(previousFailures+1) * 30 * time.Second
		}
		previousFailures -= 2
	}
	return recoveryRetryDelay(failure, previousFailures)
}

func recoveryRetryDelay(failure *recoveryOperationError, previousFailures int) time.Duration {
	delay := time.Minute
	switch failure.Code {
	case "rate_limited", "probe_failed", "protocol_error", "login_failed", "auth_page_timeout", login.LoginErrorBrowserRuntimePermission:
		delay = 5 * time.Minute
	case "upstream_error":
		delay = 2 * time.Minute
	case "challenge":
		delay = 15 * time.Minute
	}
	for i := 0; i < previousFailures && delay < time.Hour; i++ {
		delay *= 2
	}
	if delay > time.Hour {
		delay = time.Hour
	}
	if retryAfter := recoveryRetryAfterDuration(failure.RetryAfterSeconds); retryAfter > delay {
		delay = retryAfter
	}
	return delay
}

func recoveryRetryAfterDuration(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	const maxDuration = time.Duration(1<<63 - 1)
	maxSeconds := int64(maxDuration / time.Second)
	value := int64(seconds)
	if value >= maxSeconds {
		return maxDuration
	}
	return time.Duration(value) * time.Second
}

func classifyRecoveryLoginError(err error) *recoveryOperationError {
	var classified *recoveryOperationError
	if errors.As(err, &classified) {
		return classified
	}
	info := describeLoginError(err)
	// The overall login deadline is joined with its last attempt error. Keep
	// the page-wait classification so repeated waits cannot escape its budget.
	if errors.Is(err, login.ErrAuthPageTimeout) && !errors.Is(err, context.Canceled) &&
		info.AccountStatus == "" && info.HTTPStatus == 0 && info.Retryable &&
		(info.Code == login.LoginErrorTimeout || info.Code == login.LoginErrorUnexpectedPage) {
		info.Code = login.LoginErrorUnexpectedPage
	}
	retryAfter := 0
	var retry interface{ RetryAfterDuration() time.Duration }
	if errors.As(err, &retry) {
		retryAfter = int(retry.RetryAfterDuration().Seconds())
	}
	return classifyRecoveryLoginInfo(info, retryAfter)
}

func classifyRecoveryLoginInfo(info login.LoginErrorInfo, retryAfter int) *recoveryOperationError {
	info = login.NormalizeErrorInfo(info)
	if accountDeactivationConfirmed(info.Code) || accountDeactivationConfirmed(info.AccountStatus) {
		return &recoveryOperationError{Code: "account_unavailable", HTTPStatus: info.HTTPStatus, RequiresAction: true}
	}
	if login.IsDeterministicFailure(info) {
		return &recoveryOperationError{Code: info.Code, HTTPStatus: info.HTTPStatus, RequiresAction: true}
	}
	if info.Code == login.EmailCodeWaitTimeout && info.Stage == login.LoginStageEmail && info.HTTPStatus == 0 {
		return &recoveryOperationError{Code: login.EmailCodeWaitTimeout, mailboxHint: login.SafeMailboxTimeoutMessage(info.Message), RequiresAction: true}
	}
	isChallenge := info.Code == login.LoginErrorCloudflareChallenge
	if info.HTTPStatus == http.StatusRequestTimeout {
		return &recoveryOperationError{Code: "timeout", HTTPStatus: info.HTTPStatus, RetryAfterSeconds: retryAfter}
	}
	if !isChallenge && (info.HTTPStatus == http.StatusTooManyRequests || info.HTTPStatus >= 500) {
		return recoveryHTTPError(info.HTTPStatus, retryAfter)
	}
	if !isChallenge && info.HTTPStatus >= 400 && info.HTTPStatus < 500 {
		return &recoveryOperationError{Code: "login_required", HTTPStatus: info.HTTPStatus, RequiresAction: true}
	}
	switch info.Code {
	case login.LoginErrorBrowserRuntimePermission:
		return &recoveryOperationError{Code: login.LoginErrorBrowserRuntimePermission}
	case login.LoginErrorTimeout:
		return &recoveryOperationError{Code: "timeout"}
	case login.LoginErrorCanceled:
		return &recoveryOperationError{Code: "interrupted"}
	case login.LoginErrorConnectionReset:
		return &recoveryOperationError{Code: "network_error"}
	case login.LoginErrorCloudflareChallenge:
		return &recoveryOperationError{Code: "challenge", HTTPStatus: info.HTTPStatus, RetryAfterSeconds: retryAfter}
	case login.LoginErrorUnexpectedPage:
		if info.Retryable && info.HTTPStatus == 0 {
			return &recoveryOperationError{Code: "auth_page_timeout"}
		}
		return &recoveryOperationError{Code: "login_required", HTTPStatus: info.HTTPStatus, RequiresAction: true}
	case login.LoginErrorUnsupportedRegion, login.LoginErrorConfiguration, login.LoginErrorIdentity,
		login.LoginErrorOAuth, login.LoginErrorTokenExchange,
		"invalid_password", "incorrect_password", "invalid_otp", "invalid_totp", "invalid_mfa", "mfa_required", "identity_mismatch", "invalid_credentials":
		return &recoveryOperationError{Code: "login_required", HTTPStatus: info.HTTPStatus, RequiresAction: true}
	}
	if info.Stage == "oauth" && info.HTTPStatus == 0 {
		return &recoveryOperationError{Code: "login_required", RequiresAction: true}
	}
	if !info.Retryable {
		// Login already exhausted its local retry policy. Do not turn a
		// deterministic OAuth/page/token failure into an endless durable retry.
		return &recoveryOperationError{Code: "login_required", HTTPStatus: info.HTTPStatus, RequiresAction: true}
	}
	return &recoveryOperationError{Code: "login_failed", HTTPStatus: info.HTTPStatus}
}

func recoveryTaskGone(err error) bool {
	return errors.Is(err, store.ErrAccountRecoveryNotFound) || errors.Is(err, store.ErrAccountNotFound) || errors.Is(err, store.ErrAccountRecoveryNotResumable)
}

func (s *sub2RecoveryService) recordRecoveryFailure(task store.AccountRecoveryTask, stage string, err error) {
	if errors.Is(err, store.ErrAccountRecoveryNotFound) {
		return
	}
	var localRead *recoveryStorageReadError
	if errors.As(err, &localRead) {
		if !temporaryStorageRead(localRead) {
			s.pauseRecovery(task.ID, localRead)
			return
		}
		if task.State == store.RecoveryFailed || task.State == store.RecoveryUnknown {
			// A scan hasn't claimed this task. Leave its original policy and deadline intact.
			return
		}
	}
	var current store.AccountRecoveryTask
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var readErr error
		current, readErr = s.store.GetAccountRecoveryTaskByID(ctx, task.ID)
		cancel()
		if readErr == nil {
			break
		}
		if recoveryTaskGone(readErr) {
			return
		}
		// Preserve this round until the failure can be fenced against a fresh
		// snapshot. Retrying this read must not latch the global storage pause.
		if !retryStorageRead(s.ctx, readErr) {
			s.pauseRecovery(task.ID, readErr)
			return
		}
		if s.ctx.Err() != nil {
			return
		}
	}
	// A retry worker may have spent time in a remote request while an operator
	// manually requeued the same task. Never let that old response classify the
	// new round. Active workers are allowed to advance through states locally,
	// so only failed/unknown snapshots get this early stale check.
	if (task.State == store.RecoveryFailed || task.State == store.RecoveryUnknown) &&
		(current.State != task.State || current.UpdatedAt.UnixMilli() != task.UpdatedAt.UnixMilli() || current.RetryCount != task.RetryCount) {
		return
	}
	failure := classifyRecoveryError(err)
	if localRead != nil {
		// A failed read may defer preflight or an already saved credential
		// checkpoint. A mutation with no known result needs reconciliation.
		failure = &recoveryOperationError{Code: "storage_read_deferred", RequiresAction: true}
		if current.FailureStage != "" && current.State == store.RecoveryValidating {
			stage = current.FailureStage
		}
		switch current.State {
		case store.RecoveryValidating:
			failure.RequiresAction = current.FailureStage != ""
		case store.RecoveryLoginSucceeded, store.RecoveryIdentityVerified, store.RecoveryCredentialsApplied:
			failure.RequiresAction = current.ResultCredentialAttemptID <= 0
		}
	}
	if failure.Code == "auth_page_timeout" && current.RetryCount >= recoveryAuthPageTimeoutMaxFailures-1 {
		failure = &recoveryOperationError{Code: "auth_page_timeout_exhausted", RequiresAction: true}
	}
	if current.ManualAttempt() {
		failure.RequiresAction = true
	}
	record := store.RecoveryFailure{State: store.RecoveryUnknown, Stage: stage, Code: failure.Code, Message: failure.Error(), HTTPStatus: failure.HTTPStatus, Diagnostic: failure.Diagnostic}
	if failure.RequiresAction {
		record.RetryAction, record.ManualAction = "manual", failure.Error()
		if current.ResultCredentialAttemptID == 0 {
			record.State = store.RecoveryFailed
		}
	} else {
		record.RetryAction = "resume"
		if current.ResultCredentialAttemptID == 0 || failure.CredentialInvalid {
			record.RetryAction = "relogin"
		}
		next := time.Now().UTC().Add(recoveryTaskRetryDelay(current, failure))
		record.NextRetryAt = &next
	}
	if failure.Code == "manual_pause" {
		record.State = store.RecoveryCanceled
	}
	if failure.Code == "account_discarded" {
		record.State, record.RetryAction, record.ManualAction, record.NextRetryAt = store.RecoveryCanceled, "", "", nil
	}
	record.ExpectedState = current.State
	record.ExpectedUpdatedAt = current.UpdatedAt.UnixMilli()
	record.ExpectedRetryCount = current.RetryCount
	if err := s.persistRecoveryState(func(ctx context.Context) error {
		_, err := s.store.RecordAccountRecoveryFailure(ctx, task.ID, record)
		return err
	}); err != nil {
		// A late result losing the CAS is expected during a manual requeue or
		// completion. It is not a storage failure and must not globally pause
		// recovery dispatch.
		if !errors.Is(err, store.ErrAccountRecoveryStale) && !errors.Is(err, store.ErrAccountRecoveryNotResumable) {
			s.pauseRecovery(task.ID, err)
		}
	}
}

// This fence is shared by automatic requeue and execution, so changes between
// scanning and claiming cannot turn an unrelated pause into a resume request.
func (s *sub2RecoveryService) verifyRecoveryRetry(ctx context.Context, task store.AccountRecoveryTask, detail map[string]any, account store.Account, binding store.Sub2Import) error {
	if task.RetryAction != "resume" && task.RetryAction != "relogin" {
		return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
	}
	if err := s.validateRecoveryCheck(ctx, task); err != nil {
		return err
	}
	if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(ctx, task.ID)); err != nil {
		return err
	}
	if task.ResultCredentialAttemptID > 0 && task.ApplyDispatchedVersion == task.ResultCredentialAttemptID && !recoveryMarkerMatches(detail, task) {
		return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
	}
	if task.Purpose == "delivery" && task.DeliveryID > 0 {
		delivery, err := s.store.GetAccountDelivery(ctx, task.DeliveryID)
		if err != nil {
			return err
		}
		if !delivery.MatchesOriginalBinding(binding) {
			return &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
		}
		if delivery.State == "canceled" || delivery.OriginalBindingID > 0 && delivery.CredentialVersion != task.ResultCredentialAttemptID {
			return &recoveryOperationError{Code: "version_changed", RequiresAction: true}
		}
		// The standard endpoint can write credentials before its marker. An
		// ambiguous apply on a frozen binding must never be sent a second time.
		if delivery.BoundApplyStarted && !recoveryMarkerMatches(detail, task) {
			return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
		}
	}
	if !task.OriginalSchedulable || recoveryAccountDisabled(detail) {
		return &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
	}
	if err := s.verifyTaskBinding(ctx, task, account, binding, detail); err != nil {
		return err
	}
	scheduled, ok := boolField(detail, "schedulable")
	if !ok {
		return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
	}
	if special, previous, stamp, err := s.store.WorkspaceRecoveryFence(ctx, task, binding); err != nil {
		return workspaceFenceReadError(err)
	} else if special {
		if scheduled || !boundImportMarkerMatches(detail, binding) {
			return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
		}
		if recoveryMarkerMatches(detail, task) {
			return verifySub2RecoveryMetadata(detail, task.Sub2AccountID, task.AccountID, account, binding)
		}
		old := task
		old.ResultCredentialAttemptID = previous
		remoteStamp, _ := detail["updated_at"].(string)
		extra, _ := detail["extra"].(map[string]any)
		_, hasMarker := extra["kkai_auth_recovery"]
		if remoteStamp == stamp && (previous == 0 && !hasMarker || recoveryMarkerMatches(detail, old)) {
			return nil
		}
		return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
	}
	if s.delayedRecheckRetryOwned(ctx, task, detail) {
		return nil
	}
	markerTask := task
	if markerTask.ResultCredentialAttemptID == 0 && task.RetryAction == "relogin" {
		markerTask.ResultCredentialAttemptID = task.SourceCredentialAttemptID
	}
	if recoveryMarkerMatches(detail, markerTask) {
		if verifySub2RecoveryMetadata(detail, task.Sub2AccountID, task.AccountID, account, binding) != nil {
			return &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
		}
		return nil
	}
	// A retry before the first successful apply has no remote checkpoint yet.
	// It may continue only while Sub2 is still in the original error state.
	status, _ := detail["status"].(string)
	extra, _ := detail["extra"].(map[string]any)
	_, hasMarker := extra["kkai_auth_recovery"]
	priorMarker, _ := extra["kkai_auth_recovery"].(map[string]any)
	priorVersion := int64(toFloat(priorMarker["credential_attempt_id"]))
	priorTask := int64(toFloat(priorMarker["task_id"]))
	originalSource := task.SourceCredentialAttemptID
	if task.BindingSnapshot != nil && task.BindingSnapshot.InspectionPlanItemID > 0 {
		var err error
		originalSource, err = s.store.InspectionPaidRecoverySourceVersion(ctx, task)
		if err != nil {
			return &recoveryStorageReadError{err}
		}
	}
	originalMarker := !hasMarker || (priorTask > 0 && priorTask < task.ID && priorVersion == originalSource)
	if task.Purpose == "delivery" && priorTask > 0 && priorTask < task.ID && priorVersion > 0 && priorVersion <= task.SourceCredentialAttemptID {
		originalMarker = true
	}
	beforeApply := task.FailureStage == store.RecoveryValidating || task.FailureStage == store.RecoveryDisablingSchedule ||
		task.FailureStage == store.RecoveryLoggingIn || task.FailureStage == store.RecoveryLoginSucceeded ||
		task.FailureStage == store.RecoveryIdentityVerified || task.FailureStage == store.RecoveryApplyingCredentials
	if beforeApply && originalMarker && strings.EqualFold(status, "error") {
		return nil
	}
	// Validation and the first attempt to disable scheduling have no durable
	// remote write yet. If the account is still active and scheduled, a
	// transient failure can be retried idempotently; the later login/apply
	// stages still require the worker-owned pause proof below.
	if beforeApply && originalMarker && scheduled && strings.EqualFold(status, "active") &&
		(task.FailureStage == store.RecoveryValidating || task.FailureStage == store.RecoveryDisablingSchedule) {
		return nil
	}
	// Delivery begins with saved fresh credentials on a healthy account. A
	// successful pause precedes these persisted stages, so an interrupted apply
	// can continue without another login. A timeout in the pause itself has no
	// such proof and is deliberately excluded.
	if task.Purpose == "delivery" && beforeApply && originalMarker && strings.EqualFold(status, "active") {
		pauseConfirmed := task.FailureStage == store.RecoveryIdentityVerified || task.FailureStage == store.RecoveryApplyingCredentials
		if scheduled || pauseConfirmed {
			return nil
		}
	}
	// logging_in is written only after this worker successfully disabled the
	// schedule. It is therefore the durable proof that an unscheduled active
	// account is our pause after a transient login failure. A queued claim is
	// validating and deliberately does not provide this proof.
	workerPauseConfirmed := task.FailureStage == store.RecoveryLoggingIn ||
		task.FailureStage == store.RecoveryLoginSucceeded ||
		task.FailureStage == store.RecoveryIdentityVerified ||
		task.FailureStage == store.RecoveryApplyingCredentials
	if !scheduled && strings.EqualFold(status, "active") {
		// A saved checkpoint must still prove the same remote identity. If a
		// marker was present and no longer matches, treat it as ownership loss;
		// the worker's old pause does not authorize retrying another account.
		if beforeApply && workerPauseConfirmed && originalMarker {
			return nil
		}
		return &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
	}
	return &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
}

func (s *sub2RecoveryService) pauseRecovery(id int64, err error) {
	if s.ctx != nil && s.ctx.Err() != nil && errors.Is(err, store.ErrStorageNotStarted) && temporaryStorageRead(err) {
		return
	}
	s.paused.Store(true)
	log.Printf("恢复任务存储故障：已停止后续派发，修复存储后重启服务核对 task_id=%d code=%s", id, storageErrorCode(err))
}

// The caller stops this round. A short read deadline leaves the saved task untouched.
func (s *sub2RecoveryService) stopRecoveryRead(id int64, err error) {
	if !temporaryStorageRead(err) {
		s.pauseRecovery(id, err)
	}
}

func verifyOAuthIdentity(credentials recoveryOAuthCredentials, account store.Account) error {
	if strings.TrimSpace(credentials.AccessToken) == "" || strings.TrimSpace(credentials.RefreshToken) == "" {
		return errors.New("OAuth credentials incomplete")
	}
	if strings.TrimSpace(credentials.Email) == "" || !strings.EqualFold(strings.TrimSpace(credentials.Email), strings.TrimSpace(account.Email)) {
		return errors.New("email mismatch")
	}
	if strings.TrimSpace(credentials.ChatGPTAccountID) == "" {
		return errors.New("chatgpt account id missing")
	}
	return nil
}

func boolField(value map[string]any, key string) (bool, bool) {
	v, ok := value[key]
	b, valid := v.(bool)
	return b, ok && valid
}

func (s *sub2RecoveryService) sub2JSONBody(ctx context.Context, method, path string, input, out any) error {
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, s.sub2.baseURL+path, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", s.sub2.adminAPIKey)
	resp, err := s.sub2.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return recoveryHTTPError(resp.StatusCode, recoveryRetryAfter(resp.Header.Get("Retry-After")))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	var envelope struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Reason  string          `json:"reason"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return &recoveryOperationError{Code: "protocol_error", HTTPStatus: resp.StatusCode}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || envelope.Code != 0 {
		return &sub2APIError{Status: resp.StatusCode, Code: envelope.Code, Message: "Sub2 请求未成功"}
	}
	if out != nil && len(envelope.Data) != 0 && string(envelope.Data) != "null" {
		if account, ok := out.(*map[string]any); ok && isSub2AccountDetailPath(strings.TrimSuffix(path, "/schedulable")) {
			err = unmarshalSub2Account(envelope.Data, account)
		} else {
			err = json.Unmarshal(envelope.Data, out)
		}
		if err != nil {
			return &recoveryOperationError{Code: "protocol_error", HTTPStatus: resp.StatusCode}
		}
	}
	return nil
}

func recoveryMarkerMatches(detail map[string]any, task store.AccountRecoveryTask) bool {
	extra, _ := detail["extra"].(map[string]any)
	marker, _ := extra["kkai_auth_recovery"].(map[string]any)
	return task.ResultCredentialAttemptID > 0 && toFloat(marker["task_id"]) == float64(task.ID) && toFloat(marker["credential_attempt_id"]) == float64(task.ResultCredentialAttemptID)
}

func recoveryStageMessage(err error) string {
	return "认证恢复失败，Sub2 保持停止调度"
}

func safeRecoveryMessage(err error) string {
	var failure *recoveryOperationError
	if errors.As(err, &failure) {
		return failure.Error()
	}
	if errors.Is(err, store.ErrAccountDiscarded) {
		return (&recoveryOperationError{Code: "account_discarded"}).Error()
	}
	if errors.Is(err, store.ErrAccountBusy) {
		return "账号已有登录或恢复任务，请稍后重试"
	}
	if errors.Is(err, store.ErrAccountRecoveryVersionChanged) {
		return "账号凭据已更新，请重新检测后恢复"
	}
	if errors.Is(err, errRecoveryNotCandidate) {
		return "当前账号没有可继续的恢复任务"
	}
	if errors.Is(err, store.ErrAccountRecoveryNotFound) {
		return "账号尚未成功导入 Sub2"
	}
	switch err.Error() {
	case "Sub2 账号状态暂时无法核对", "Sub2 账号身份与 AUTH 绑定不一致", "Sub2 未返回账号调度状态":
		return err.Error()
	case errRecoveryManualReview.Error():
		return errRecoveryManualReview.Error()
	default:
		return "恢复任务无法创建，请稍后重试"
	}
}

func decodeRecoveryJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		recoveryAPIError(w, http.StatusUnsupportedMediaType, "invalid_content_type", "请求必须使用 application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		recoveryAPIError(w, http.StatusBadRequest, "invalid_request", "请求格式错误")
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		recoveryAPIError(w, http.StatusBadRequest, "invalid_request", "请求只能包含一个 JSON 对象")
		return false
	}
	return true
}

func recoveryAPIError(w http.ResponseWriter, status int, code, message string) {
	respondJSONStatus(w, status, map[string]any{"success": false, "code": code, "message": message})
}
