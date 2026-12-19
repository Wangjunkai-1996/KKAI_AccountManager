package main

import (
	"context"
	"database/sql"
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
	store            *store.Store
	client           *imageSupplyClient
	checkProxy       func(context.Context, string) (login.ProxyCheckResult, error)
	login            func(context.Context, string, string, string, string, string) (*login.WebImageCredentials, error)
	ctx              context.Context
	cancel           context.CancelFunc
	wg               sync.WaitGroup
	storageFailed    atomic.Bool
	startupSync      atomic.Bool
	syncError        atomic.Value // last incomplete pass, fixed code only
	inventoryRefresh atomic.Bool
	syncMu           sync.Mutex
	syncRound        uint64
	recoveryMu       sync.Mutex
	loginBrowser     atomic.Pointer[imageLoginBrowserTracker]
	loginWake        chan struct{}
	controlWake      chan struct{}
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
		s.startupSync.Store(true)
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
	if client != nil {
		s.syncError.Store("snapshot_incomplete")
		log.Print("生图供应同步初始化 stage=startup reason=first_scan_pending")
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
		if lane == "control" && s.storageFailed.Load() && time.Now().After(nextReconcile) {
			s.inspectPausedStorage()
			nextReconcile = time.Now().Add(time.Minute)
		}
		if !s.storageFailed.Load() {
			reconciledOld := false
			if lane == "control" {
				s.storageError(s.store.ReconcileImageCredentialRepairs(s.ctx))
				if !s.storageFailed.Load() && (s.inventoryRefresh.Swap(false) || time.Now().After(nextReconcile)) {
					s.reconcile()
					nextReconcile = time.Now().Add(time.Minute)
				}
				// Each pass can inspect one old operation and advance one current
				// task, so neither backlog can starve the other.
				if !s.loginAdmissionUnavailable() {
					reconciledOld = s.reconcileSuperseded()
				}
			}
			if !s.loginAdmissionUnavailable() {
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

// A successful read does not resolve an uncertain write.
func (s *imageSupplyService) inspectPausedStorage() {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	pending, err := s.store.InspectImageStorage(ctx)
	if s.ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Printf("生图供应停写核查 code=%s", storageErrorCode(err))
		return
	}
	log.Printf("生图供应停写核查 readable=true pending_write=%t", pending)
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
	var epoch string
	if task.SourceInstance != s.client.source || task.TargetInstance != s.client.target {
		pointErr = &imageManagementError{code: "target_instance_mismatch"}
	} else {
		ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
		row, epoch, pointErr = s.client.pointReceipt(ctx, task.AccountID)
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
	if pointErr == nil {
		pointErr = s.checkImageReceiptEpoch(settleCtx, *task, epoch)
	}
	if errors.Is(pointErr, store.ErrImageInventoryEpochChanged) {
		return false
	}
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
	if pointErr != nil {
		epoch = task.InventoryEpoch
	}
	err = s.store.ReconcileSupersededImageTask(settleCtx, *task, row, time.Now().Add(delay), epoch)
	if !errors.Is(err, store.ErrImageInventoryEpochChanged) && !errors.Is(err, store.ErrImageInventoryRowOutdated) && !errors.Is(err, store.ErrImageInventoryProtocol) {
		s.storageError(err)
	}
	return err == nil
}
func (s *imageSupplyService) storageError(err error) {
	if err == nil || errors.Is(err, store.ErrImageStale) || errors.Is(err, context.Canceled) {
		return
	}
	if !s.storageFailed.Swap(true) {
		log.Print("生图供应存储操作未完成，已暂停 worker；重启后按持久任务恢复")
	}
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
	case errors.Is(err, store.ErrImagePaused), errors.Is(err, store.ErrImageUnconfigured), errors.Is(err, store.ErrImageInventoryEpochChanged):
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
		info := login.DescribeError(err)
		info.Code = classifyRecoveryLoginError(err).Code
		s.loginFailure(task, err, info, "")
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
	loginCtx := login.WithEmailCodeURL(login.WithProgress(login.WithSingleAttempt(ctx), browser.record), credentials.EmailCodeURL)
	result, loginErr := s.login(loginCtx, credentials.Email, credentials.Password, credentials.TOTPSecret, proxy, "")
	// Hold the account lease through persistence, release the shared browser slot now.
	release()
	release = func() {}
	if s.ctx.Err() != nil {
		s.settle(task, "retry_wait", "interrupted", time.Minute)
		return
	}
	if loginErr != nil {
		s.loginFailure(task, loginErr, login.DescribeError(loginErr), credentials.Email, browser.snapshot())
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

func (s *imageSupplyService) loginFailure(task store.ImageTask, failure error, info login.LoginErrorInfo, submittedEmail string, evidence ...store.ImageLoginBrowserObservation) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	detail := store.Failure{Stage: info.Stage, Code: info.Code, HTTPStatus: info.HTTPStatus, Retryable: info.Retryable}
	terminal, httpStatus, official := login.WebImageTerminal(failure, submittedEmail)
	state, reason, next := confirmationFailure(failure, task.Attempts)
	if !official && submittedEmail != "" && info.AccountStatus == "" && info.Code == "username_already_exists" &&
		(info.HTTPStatus == http.StatusBadRequest || info.HTTPStatus == 0 && info.Stage == "oauth") {
		// The upstream signup collision can also surface on a login. Retry once
		// on the same binding and preserve the actual code if it fails again.
		state, reason = store.PlanRetryWait, info.Code
		delay := time.Minute
		var upstream interface{ RetryAfterDuration() time.Duration }
		if errors.As(failure, &upstream) {
			delay = max(delay, upstream.RetryAfterDuration())
		}
		at := time.Now().UTC().Add(delay)
		next = &at
	}
	stopReason := ""
	if !official && (state == store.PlanRequiresAction || task.Attempts >= 2) {
		stopReason = reason
		if stopReason == "" {
			stopReason = "login_failed"
		}
	}
	settled, err := s.store.SettleImageLoginFailure(ctx, task, detail, stopReason, evidence...)
	if err != nil || settled {
		cancel()
		if err != nil {
			s.taskError(task, err)
		} else if detail.Code == "email_verification_required" {
			select {
			case s.controlWake <- struct{}{}:
			default:
			}
		}
		return
	}
	// Only a separately verified official terminal response can retire an account.
	if err := s.store.CheckImageTask(ctx, task); err != nil {
		cancel()
		s.taskError(task, err)
		return
	}
	if official {
		err := s.store.RetireImageLoginAccount(ctx, task, submittedEmail, terminal, httpStatus)
		cancel()
		if err != nil {
			s.taskError(task, err)
		}
		return
	}
	cancel()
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
	row, epoch, err := s.client.pointReceipt(ctx, task.AccountID)
	if err == nil {
		err = s.checkImageReceiptEpoch(ctx, task, epoch)
	}
	if err != nil {
		s.remoteError(task, err)
		return
	}
	if row != nil {
		if err = s.store.ReconcileImageTaskReceipt(ctx, task, *row); err != nil {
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
	} else if err = s.store.CheckImagePointMissing(ctx, task, epoch); err != nil {
		s.remoteError(task, err)
		return
	} else if task.Sent && task.Phase == "verify" && task.EnrollmentSource == store.ImageSourceDirect &&
		task.DesiredState == "removed" && task.Reason == "operator_remove" && !task.Automatic && !task.Permanent {
		// A valid empty point response proves neither removal nor permission to replay.
		s.settle(task, "retry_wait", "removal_unconfirmed", time.Minute)
		return
	}
	// Recheck both intent and the switch before every write. Sent work can
	// still be read back while disabled.
	if err = s.store.MarkImageTaskSent(ctx, task); err != nil {
		if errors.Is(err, store.ErrImageConflict) {
			s.remoteError(task, err)
			return
		}
		if errors.Is(err, store.ErrImageReadOnly) {
			if task.DesiredState == "removed" {
				if task.Sent {
					s.settle(task, "retry_wait", "pending_validation", time.Minute)
				} else {
					s.settle(task, "review_required", "source_changed", 0)
				}
			} else {
				s.settle(task, "retry_wait", "credentials_changed", time.Minute)
			}
		} else {
			s.taskError(task, err)
		}
		return
	}
	task.Sent = true
	row, err = s.client.put(ctx, task)
	var rejected *imageManagementError
	if errors.As(err, &rejected) && rejected.code == "inventory_epoch_changed" {
		// The target fenced this write. A fresh point read can establish
		// the new domain without resending the payload.
		s.requestImageInventoryScan()
		err = store.ErrImageInventoryEpochChanged
		_, actualEpoch, readErr := s.client.pointReceipt(ctx, task.AccountID)
		if readErr == nil {
			if epochErr := s.checkImageReceiptEpoch(ctx, task, actualEpoch); epochErr != nil {
				err = epochErr
			}
		}
	}
	if err == nil {
		err = s.checkImageReceiptEpoch(ctx, task, row.InventoryEpoch)
	}
	if err != nil {
		s.remoteError(task, err)
		return
	}
	if err = s.store.ReconcileImageTaskReceipt(ctx, task, *row); err != nil {
		s.remoteError(task, err)
		return
	}
	s.settle(task, "retry_wait", "pending_validation", 10*time.Second)
}

func (s *imageSupplyService) checkImageReceiptEpoch(ctx context.Context, task store.ImageTask, epoch string) error {
	if epoch == task.InventoryEpoch {
		return nil
	}
	if epoch == "" {
		return &imageManagementError{code: "invalid_response", inventoryInvalid: true}
	}
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if err := s.store.ObserveImageTaskInventoryEpoch(ctx, task, epoch); err != nil {
		if errors.Is(err, store.ErrImageStale) {
			return store.ErrImageInventoryEpochChanged
		}
		return err
	}
	s.syncRound++
	s.requestImageInventoryScan()
	return store.ErrImageInventoryEpochChanged
}

func (s *imageSupplyService) requestImageInventoryScan() {
	// A failed confirmation read leaves the candidate epoch unknown. Keep
	// local admission closed until a full scan establishes the current domain.
	s.startupSync.Store(true)
	s.syncError.Store("snapshot_incomplete")
	s.inventoryRefresh.Store(true)
	select {
	case s.controlWake <- struct{}{}:
	default:
	}
}

func (s *imageSupplyService) remoteError(task store.ImageTask, err error) {
	code, delay := "reconcile_conflict", time.Minute
	var failure *imageManagementError
	switch {
	case errors.Is(err, store.ErrImageInventoryEpochChanged), errors.Is(err, store.ErrImageInventoryDraining),
		errors.Is(err, store.ErrImageInventoryRowOutdated), errors.Is(err, store.ErrImageInventoryProtocol):
		s.syncError.Store("snapshot_incomplete")
		s.settle(task, "retry_wait", "snapshot_incomplete", delay)
		return
	case errors.As(err, &failure):
		code = failure.code
		if failure.retryAfter > delay {
			delay = failure.retryAfter
		}
	case !errors.Is(err, store.ErrImageStale) && !errors.Is(err, store.ErrImageConflict) && !errors.Is(err, store.ErrImageInvalid):
		s.storageError(err)
		return
	}
	if errors.Is(err, store.ErrImageStale) {
		code = "target_state_regressed"
	}
	switch code {
	case "invalid_payload", "operation_conflict", "stale_revision", "binding_conflict", "terminal_binding":
		// A rejected lookup says nothing about an earlier removal write.
		// Keep the sent checkpoint unresolved until a receipt can settle it.
		if task.Sent && task.EnrollmentSource == store.ImageSourceDirect && task.DesiredState == "removed" &&
			task.Reason == "operator_remove" && !task.Automatic && !task.Permanent && (failure == nil || !failure.writeRejection) {
			s.settle(task, "retry_wait", code, delay)
			return
		}
		s.settle(task, "review_required", code, 0)
		return
	}
	if code == "integration_auth" || code == "target_instance_mismatch" || code == "target_state_regressed" || code == "reconcile_conflict" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		s.recordImagePause(ctx, code, err)
		cancel()
		if s.storageFailed.Load() {
			return
		}
	}
	// Never discard an uncertain PUT payload. Its point receipt resolves it.
	if store.ImageReconcileConflictReason(err) == "quota_unreported" {
		code = "quota_unreported"
	}
	s.settle(task, "retry_wait", code, delay)
}
func (s *imageSupplyService) recordImagePause(ctx context.Context, code string, cause error) {
	if code == "reconcile_conflict" || code == "target_state_regressed" {
		event := store.NewImageConflictEvent()
		err := s.store.RecordImageConflict(ctx, code, cause, event)
		if err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrImageInvalid) {
			// A failed commit may already be durable. Re-use the exact event.
			err = s.store.RecordImageConflict(ctx, code, cause, event)
		}
		s.storageError(err)
		return
	}
	s.storageError(s.store.SetImageSupplyStatus(ctx, code, nil))
}

func (s *imageSupplyService) setRecoveryBlock(code string, guard *store.ImageSyncGuard) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	s.storageError(s.store.SetImageRecoveryBlock(ctx, code, guard))
}

func (s *imageSupplyService) reconcile() {
	if s.reconcileImageInventory() {
		s.reconcileImageInventory()
	}
}

// A newly observed epoch gets a separate scan from cursor zero. Limit each
// invocation to one immediate restart so a changing source cannot monopolize the lane.
func (s *imageSupplyService) reconcileImageInventory() (restart bool) {
	started := time.Now()
	// Each page request is already bounded to 15s. Leave room for the
	// one-minute interval before the next pass and the 3m freshness limit.
	ctx, cancel := context.WithTimeout(s.ctx, 90*time.Second)
	defer cancel()
	s.syncMu.Lock()
	s.syncRound++
	round := s.syncRound
	guard, err := s.store.BeginImageSync(ctx)
	if err == nil && guard.InventoryEpochPending {
		candidate := guard.InventoryEpochCandidate
		guard, err = s.store.BeginImageInventoryScan(ctx, s.client.target, s.client.source, candidate, guard)
		if errors.Is(err, store.ErrImageStale) {
			err = store.ErrImageInventoryEpochChanged
		}
	}
	s.syncMu.Unlock()
	result, stage, reason := "incomplete", "begin", "storage_error"
	page, completedPages, completedRows, rejected := 0, 0, 0, 0
	summary := sync.OnceFunc(func() {
		if rejected > 0 {
			log.Printf("生图供应同步逐行核对 round=%d rejected_rows=%d", round, rejected)
		}
		log.Printf("生图供应同步摘要 round=%d result=%s stage=%s page=%d completed_pages=%d completed_rows=%d elapsed_ms=%d reason=%s",
			round, result, stage, page, completedPages, completedRows, time.Since(started).Milliseconds(), reason)
	})
	defer summary()
	// Called with syncMu held before each local write.
	scanStopped := func() bool {
		if round != s.syncRound {
			result, reason = "discarded", "superseded"
			return true
		}
		if s.storageFailed.Load() {
			reason = "worker_paused"
			return true
		}
		return false
	}
	fail := func(atStage string, err error) {
		stage = atStage
		s.syncMu.Lock()
		defer s.syncMu.Unlock()
		if round == s.syncRound {
			code := s.syncFailureGuarded(ctx, stage, err, guard)
			reason = imageSyncSummaryReason(stage, err, code)
			if reason == "canceled" {
				result = "canceled"
			}
		} else {
			result, reason = "discarded", "superseded"
		}
	}
	if err != nil {
		fail("begin", err)
		return
	}
	seen := make(map[int64]string)
	var recoveryBaseline map[int64]store.ImageRemoteAccount
	if guard.IntegrityPaused() {
		recoveryBaseline = make(map[int64]store.ImageRemoteAccount)
	}
	var revision string
	var candidate []store.ImageRemoteAccount
	var legacy bool
	after := int64(0)
	for {
		stage = "list"
		page++
		rows, next, version, pageErr := s.client.inventoryPage(ctx, after)
		s.syncMu.Lock()
		if scanStopped() {
			s.syncMu.Unlock()
			return
		}
		expectedEpoch := guard.InventoryEpoch
		if guard.InventoryEpochPending {
			expectedEpoch = guard.InventoryEpochCandidate
		}
		if version.epoch != "" && version.epoch != expectedEpoch {
			err = s.store.BeginImageInventoryEpoch(ctx, s.client.target, s.client.source, version.epoch, guard)
			if errors.Is(err, store.ErrImageInventoryEpochChanged) || errors.Is(err, store.ErrImageStale) {
				reason = "inventory_changed"
				s.syncError.Store("snapshot_incomplete")
				s.syncMu.Unlock()
				return
			}
			if err != nil {
				s.storageError(err)
				s.syncMu.Unlock()
				fail("epoch", err)
				return
			}
			reason = "inventory_epoch_changed"
			s.syncError.Store("snapshot_incomplete")
			s.syncMu.Unlock()
			return true
		}
		var remote *imageManagementError
		invalidInventory := errors.As(pageErr, &remote) && remote.inventoryInvalid
		legacyPageWithoutCoverage := pageErr == nil && version.inventory == "" &&
			(after != 0 || next != nil || expectedEpoch != "")
		if invalidInventory || legacyPageWithoutCoverage {
			reason = "inventory_revision_unavailable"
			s.syncError.Store("snapshot_incomplete")
			s.setRecoveryBlock("snapshot_unavailable", guard)
			s.syncMu.Unlock()
			return
		}
		if pageErr != nil {
			s.syncMu.Unlock()
			fail("list", pageErr)
			return
		}
		if after == 0 {
			revision = version.inventory
			legacy = revision == ""
		} else if revision != version.inventory {
			reason = "inventory_changed"
			s.syncError.Store("snapshot_incomplete")
			s.setRecoveryBlock("snapshot_changed", guard)
			s.syncMu.Unlock()
			return
		}
		s.syncMu.Unlock()
		beforePage := rejected
		for _, row := range rows {
			stage = "account"
			seen[row.AccountID] = row.OperationID
			if recoveryBaseline != nil {
				recoveryBaseline[row.AccountID] = row
			}
			s.syncMu.Lock()
			if scanStopped() {
				s.syncMu.Unlock()
				return
			}
			if guard.InventoryEpochPending {
				candidate = append(candidate, row)
			} else {
				err = s.store.ReconcileImageInventoryRow(ctx, s.client.target, row, guard)
			}
			// Only row-local errors allow another transaction. Keep the
			// integrity pause and never publish coverage for a partial scan.
			conflict := store.ImageReconcileConflictReason(err)
			if (conflict != "" && conflict != "configuration_mismatch") || errors.Is(err, store.ErrImageInventoryProtocol) {
				rejected++
				code := s.syncFailureGuarded(ctx, stage, err, guard)
				if scanStopped() {
					s.syncMu.Unlock()
					return
				}
				if code == "reconcile_conflict" {
					guard = guard.AfterReconcileConflict()
				}
				reason = imageSyncSummaryReason(stage, err, code)
				s.syncMu.Unlock()
				continue
			}
			s.syncMu.Unlock()
			if errors.Is(err, store.ErrImageInventoryRowOutdated) {
				continue
			}
			if err != nil {
				fail("account", err)
				return
			}
			completedRows++
		}
		if rejected == beforePage {
			completedPages++
		}
		if next == nil {
			break
		}
		after = *next
	}
	if rejected > 0 {
		stage = "account"
		return
	}
	stage = "complete"
	s.syncMu.Lock()
	if scanStopped() {
		s.syncMu.Unlock()
		return
	}
	now := time.Now().UTC()
	switch {
	case guard.InventoryEpochPending:
		err = s.store.CompleteImageInventoryEpoch(ctx, now, guard.InventoryEpochCandidate, candidate, guard)
	case legacy:
		if guard.InventoryEpoch != "" {
			result, reason = "incomplete", "inventory_revision_unavailable"
			s.syncError.Store("snapshot_incomplete")
			s.syncMu.Unlock()
			return
		}
		err = s.store.CompleteImageSupplySync(ctx, now, seen, "", guard)
	default:
		err = s.store.CompleteImageSupplySync(ctx, now, seen, "", guard)
	}
	if errors.Is(err, store.ErrImageStale) || errors.Is(err, store.ErrImageInventoryEpochChanged) || errors.Is(err, store.ErrImageInventoryDraining) {
		reason = "local_state_changed"
		if errors.Is(err, store.ErrImageInventoryDraining) {
			reason = "inventory_epoch_draining"
		}
		s.syncError.Store("snapshot_incomplete")
	} else if err != nil {
		code := s.syncFailureGuarded(ctx, "complete", err, guard)
		reason = imageSyncSummaryReason(stage, err, code)
		if reason == "canceled" {
			result = "canceled"
		}
	} else {
		result, reason = "complete", "none"
		s.syncError.Store("")
		s.startupSync.Store(false)
		s.notifyLogin()
	}
	s.syncMu.Unlock()
	// This summary describes the ordinary scan, not its independent recovery check.
	summary()
	if err == nil && len(seen) > 0 && guard.IntegrityPaused() {
		s.checkRecovery(round, now, recoveryBaseline, revision)
	}
	return false
}

func imageSyncSummaryReason(stage string, err error, code string) string {
	var remote *imageManagementError
	errors.As(err, &remote)
	switch {
	case code == "canceled":
		return "canceled"
	case code == "reconcile_conflict":
		return "reconcile_conflict"
	case errors.Is(err, store.ErrImageInventoryProtocol):
		return "inventory_row_conflict"
	case code == "snapshot_incomplete":
		return "inventory_changed"
	case remote != nil && remote.cursorInvalid:
		return "cursor_invalid"
	case remote != nil && remote.snapshotInvalid:
		return "snapshot_unavailable"
	case code == "deadline_exceeded" || remote != nil && remote.timedOut:
		return "check_timeout"
	case stage == "complete":
		return "commit_failed"
	}
	switch code {
	case "integration_auth", "target_instance_mismatch", "transport", "invalid_response", "target_unavailable", "rate_limit", "invalid_payload":
		return code
	default:
		return "storage_error"
	}
}

func (s *imageSupplyService) checkRecovery(round uint64, at time.Time, baseline map[int64]store.ImageRemoteAccount, revision string) {
	if !s.recoveryMu.TryLock() {
		return
	}
	defer s.recoveryMu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, 90*time.Second)
	defer cancel()
	check, err := s.store.BeginImageRecoveryCheck(ctx, at)
	if err != nil || check == nil {
		s.storageError(err)
		return
	}
	rows, block := s.client.recoverySnapshot(ctx, baseline, revision)
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	if s.ctx.Err() != nil || s.storageFailed.Load() || round != s.syncRound {
		return
	}
	saveCtx, stop := context.WithTimeout(s.ctx, 10*time.Second)
	defer stop()
	if ctx.Err() != nil {
		block = "check_timeout"
	}
	s.storageError(s.store.FinishImageRecoveryCheck(saveCtx, check, rows, block))
}

func (s *imageSupplyService) syncFailure(ctx context.Context, stage string, err error) {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	s.syncRound++
	s.syncFailureGuarded(ctx, stage, err, nil)
}

func (s *imageSupplyService) syncFailureGuarded(ctx context.Context, stage string, err error, guard *store.ImageSyncGuard) string {
	code := storageErrorCode(err)
	var remote *imageManagementError
	switch {
	case errors.As(err, &remote):
		code = remote.code
		if ctx.Err() != nil && (code == "transport" || code == "invalid_response") {
			code = storageErrorCode(ctx.Err())
		}
	case errors.Is(err, store.ErrImageStale), errors.Is(err, store.ErrImageConflict):
		code = "reconcile_conflict"
	case errors.Is(err, store.ErrImageInvalid):
		code = "invalid_response"
	case errors.Is(err, store.ErrImageInventoryEpochChanged), errors.Is(err, store.ErrImageInventoryProtocol):
		code = "snapshot_incomplete"
	case ctx.Err() != nil && (errors.Is(err, ctx.Err()) || errors.Is(err, sql.ErrTxDone) || code == "sqlite_9"):
		// database/sql may already have rolled back, or SQLite may report
		// SQLITE_INTERRUPT. This pass only reads remote receipts and uses
		// replayable local transactions. Keep task write failures fail-closed.
		code = storageErrorCode(ctx.Err())
	default:
		s.storageError(err)
	}
	if code == "canceled" && ctx.Err() != nil {
		return code
	}
	s.syncError.Store(code)
	if remote != nil && remote.cursorInvalid {
		s.setRecoveryBlock("cursor_invalid", guard)
	} else if remote != nil && remote.snapshotInvalid {
		s.setRecoveryBlock("snapshot_unavailable", guard)
	} else if code == "deadline_exceeded" || remote != nil && remote.timedOut {
		s.setRecoveryBlock("check_timeout", guard)
	}
	if reason := store.ImageReconcileConflictReason(err); reason != "" {
		log.Printf("生图供应同步未完成 stage=%s code=%s reason=%s", stage, code, reason)
	} else {
		log.Printf("生图供应同步未完成 stage=%s code=%s", stage, code)
	}
	switch code {
	case "integration_auth", "target_instance_mismatch", "reconcile_conflict":
		// Persist integrity pauses even if the listing budget has expired.
		pauseCtx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
		defer cancel()
		s.recordImagePause(pauseCtx, code, err)
	}
	return code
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
	if result.InventoryEpochPending {
		code = "snapshot_incomplete"
	}
	confirmationJSON(w, 200, struct {
		store.ImageSupplySettings
		WorkerPaused bool   `json:"worker_paused"`
		SyncError    string `json:"sync_error"`
	}{result, s.storageFailed.Load(), code})
}
func (s *imageSupplyService) snapshotUnavailable() bool {
	code, _ := s.syncError.Load().(string)
	return code != "" || s.loginAdmissionUnavailable()
}

func invalidateImageSnapshot(status *store.ImageSupplyStatus) {
	if status != nil {
		status.Stale = true
		status.Schedulable = false
	}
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
	if s.snapshotUnavailable() {
		if result.OverviewStale != nil {
			*result.OverviewStale = true
		}
		for _, row := range result.Rows {
			invalidateImageSnapshot(row.ImageSupply)
		}
	}
	confirmationJSON(w, 200, result)
}
func (s *imageSupplyService) handleActions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		confirmationError(w, 405, "method_not_allowed", "仅支持 POST")
		return
	}
	if s.loginAdmissionUnavailable() {
		imageAPIError(w, store.ErrImagePaused)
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
	if s.snapshotUnavailable() {
		invalidateImageSnapshot(result.ImageSupply)
	}
	confirmationJSON(w, status, result)
}
