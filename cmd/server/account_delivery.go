package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// The outbox only resolves/imports the destination. Credential updates, probes
// and enabling reuse the recovery worker and its durable checkpoints.
type accountDeliveryService struct {
	store    *store.Store
	importer *sub2ImportService
	recovery *sub2RecoveryService
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

var deliveryService *accountDeliveryService

func newAccountDeliveryService(history *store.Store, importer *sub2ImportService, recovery *sub2RecoveryService) *accountDeliveryService {
	ctx, cancel := context.WithCancel(context.Background())
	s := &accountDeliveryService{store: history, importer: importer, recovery: recovery, ctx: ctx, cancel: cancel}
	if importer != nil {
		importer.delivery = s
	}
	return s
}
func (s *accountDeliveryService) Start() {
	if s.importer != nil {
		s.importer.Start()
	}
}
func (s *accountDeliveryService) Stop() {
	s.cancel()
	if s.importer != nil {
		s.importer.Stop()
	}
	s.wg.Wait()
}
func (s *accountDeliveryService) runOnce() {
	if s.ctx.Err() != nil || s.importer == nil || s.recovery == nil || s.recovery.paused.Load() {
		return
	}
	if !s.importer.workerMu.TryLock() {
		return
	}
	defer s.importer.workerMu.Unlock()
	_, err := s.importer.deliveryTurn(s.ctx, 0, s.process)
	if err != nil {
		s.recovery.stopRecoveryRead(0, err)
	}
}
func (s *accountDeliveryService) update(task store.AccountDelivery, state, message, manual string, next *time.Time, recoveryID int64) bool {
	write := func(ctx context.Context) error {
		_, err := s.store.UpdateAccountDeliveryForOperation(ctx, task, state, message, manual, next, recoveryID)
		return err
	}
	var err error
	if s.recovery != nil {
		err = s.recovery.persistRecoveryState(write)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = write(ctx)
		cancel()
	}
	if err != nil {
		if s.recovery != nil && !errors.Is(err, store.ErrAccountNotFound) && !errors.Is(err, store.ErrAccountDeliveryNotFound) && !errors.Is(err, store.ErrAccountDeliverySettled) {
			s.recovery.pauseRecovery(task.RecoveryTaskID, err)
		}
		return false
	}
	return true
}
func (s *accountDeliveryService) failed(task store.AccountDelivery, err error) {
	if errors.Is(err, store.ErrAccountDeliverySettled) {
		return
	}
	if errors.Is(err, store.ErrSub2AccountMissing) {
		task.ErrorCode = "sub2_account_missing"
		s.update(task, "canceled", store.Sub2MissingMessage, "", nil, 0)
		return
	}
	failure := classifyRecoveryError(err)
	var localRead *recoveryStorageReadError
	switch {
	case errors.As(err, &localRead):
		if !temporaryStorageRead(localRead.cause) {
			task.ErrorCode = "storage_read_failed"
			const message = "交付所需的本地记录读取失败，请核对存储后重试"
			s.update(task, "requires_action", message, message, nil, 0)
			if s.recovery != nil {
				s.recovery.pauseRecovery(task.RecoveryTaskID, localRead.cause)
			}
			return
		}
		if !errors.Is(err, context.Canceled) {
			failure = &recoveryOperationError{Code: "storage_read_deferred"}
		}
	case errors.Is(err, store.ErrSub2ImportNotFound):
		task.ErrorCode = "binding_not_found"
		const message = "没有找到本次交付对应的本地 Sub2 绑定，请核对导入记录"
		s.update(task, "requires_action", message, message, nil, 0)
		return
	case errors.Is(err, errSub2AmbiguousMatch), errors.Is(err, errSub2IdentityConflict), errors.Is(err, store.ErrAccountRecoveryStale):
		failure = &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	task.ErrorCode = failure.Code
	if failure.RequiresAction {
		s.update(task, "requires_action", failure.Error(), failure.Error(), nil, 0)
	} else {
		next := time.Now().Add(recoveryRetryDelay(failure, task.RetryCount))
		s.update(task, "retry_wait", failure.Error(), "", &next, 0)
	}
}
func (s *accountDeliveryService) process(ctx context.Context, task store.AccountDelivery) bool {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := s.store.ClaimAccountDelivery(ctx, task); err != nil {
		if !errors.Is(err, store.ErrAccountDeliverySettled) {
			s.failed(task, &recoveryStorageReadError{err})
		}
		return false
	}
	if !s.importer.configured() || task.DestinationKey != s.importer.destinationKey {
		s.failed(task, &recoveryOperationError{Code: "configuration", RequiresAction: true})
		return true
	}
	lease, err := s.store.AcquireAccountRecovery(ctx, task.AccountID)
	if err != nil {
		// A login can commit its delivery just before releasing the account
		// lease. Yield until the next tick so other due deliveries can advance.
		if errors.Is(err, store.ErrAccountBusy) {
			next := time.Now().Add(2 * time.Second)
			task.ErrorCode = "account_busy"
			s.update(task, "queued", "", "", &next, 0)
			return false
		} else {
			s.failed(task, recoveryVersionError(err))
		}
		return true
	}
	defer lease.Release()
	current, err := s.store.GetAccountDelivery(ctx, task.ID)
	if err != nil {
		if !errors.Is(err, store.ErrAccountDeliveryNotFound) {
			s.failed(task, &recoveryStorageReadError{err})
		}
		return true
	}
	if !task.SameIntent(current) || current.State == "canceled" || current.State == "completed" || current.RecoveryTaskID != 0 {
		return true
	}
	var binding store.Sub2Import
	if task.ImportOperationID != "" || task.OriginalBindingID != 0 {
		binding, err = s.store.GetSub2Import(ctx, task.DestinationKey, task.AccountID)
		if err != nil {
			s.failBindingRead(task, err)
			return true
		}
		if task.ReconcileOnly && (binding.OperationID != task.ImportOperationID || binding.CredentialVersion != task.ImportCredentialVersion) ||
			!task.ReconcileOnly && !task.AllowCreate && !task.MatchesOriginalBinding(binding) ||
			task.AllowCreate && binding.OperationID != task.ImportOperationID {
			s.failed(task, &recoveryOperationError{Code: "identity_changed", RequiresAction: true})
			return true
		}
	}
	account, err := s.store.GetAccountByID(ctx, task.AccountID)
	if err != nil {
		s.failed(task, recoveryVersionError(err))
		return true
	}
	if err := account.Sub2EligibilityError(); err != nil && !errors.Is(err, store.ErrSub2PlanIneligible) {
		s.failed(task, err)
		return true
	}
	if s.importer.vm2.managed(task.AccountID) {
		s.deliverVM2(ctx, task, account, binding)
		return true
	}
	if err := s.importer.importMissing(ctx, task.AccountID); err != nil {
		if errors.Is(err, store.ErrSub2AccountMissing) {
			s.failed(task, err)
		} else {
			s.failed(task, &recoveryStorageReadError{err})
		}
		return true
	}
	// A crash can occur after the recovery task commits but before its link does.
	// Reattach that exact task even when its automatic re-login advanced version.
	prior, priorErr := s.store.GetAccountRecoveryTaskForDelivery(ctx, task.ID)
	if priorErr == nil {
		if binding.ID == 0 {
			binding, err = s.store.GetSub2Import(ctx, task.DestinationKey, task.AccountID)
			if err != nil {
				s.failBindingRead(task, err)
				return true
			}
			if !task.MatchesOriginalBinding(binding) {
				s.failed(task, store.ErrRecoveryBindingChanged)
				return true
			}
		}
		if prior.AccountID != task.AccountID || prior.DestinationKey != task.DestinationKey || prior.Sub2AccountID != binding.Sub2AccountID {
			s.failed(task, store.ErrRecoveryBindingChanged)
		} else if prior.State == store.RecoveryCanceled {
			s.update(task, "canceled", "交付对应的恢复任务已取消", "", nil, 0)
		} else {
			s.update(task, "verifying", "", "", nil, prior.ID)
		}
		return true
	}
	if !errors.Is(priorErr, store.ErrAccountRecoveryNotFound) {
		s.failed(task, &recoveryStorageReadError{priorErr})
		return true
	}
	if account.CredentialVersion != task.CredentialVersion {
		task.ErrorCode = "version_changed"
		s.update(task, "canceled", "已有更新的登录结果，旧交付已取消", "", nil, 0)
		return true
	}
	if err := s.importer.checkImportPlan(ctx, account); err != nil {
		var policy *recoveryOperationError
		if errors.As(err, &policy) {
			s.failed(task, err)
		} else {
			s.failed(task, &recoveryStorageReadError{err})
		}
		return true
	}
	if _, active, err := s.store.GetActiveAccountRecoveryTaskForDestination(ctx, task.AccountID, task.DestinationKey); err != nil {
		s.failed(task, &recoveryStorageReadError{err})
		return true
	} else if active {
		s.failed(task, &recoveryOperationError{Code: "account_busy"})
		return true
	}
	if !s.update(task, "checking", "", "", nil, 0) {
		return true
	}
	if !task.ReconcileOnly && !task.AllowCreate && binding.State != "imported" {
		binding, err = s.store.GetSub2Import(ctx, task.DestinationKey, task.AccountID)
		if err != nil {
			s.failBindingRead(task, err)
			return true
		}
		if !task.MatchesOriginalBinding(binding) {
			s.failed(task, &recoveryOperationError{Code: "identity_changed", RequiresAction: true})
			return true
		}
	}
	if task.ReconcileOnly {
		// A new login must not resend a request whose old response was lost.
		err = s.importer.reconcile(ctx, binding.ID)
		if err == nil {
			binding, err = s.store.GetSub2ImportByID(ctx, binding.ID)
		}
	} else if binding.State != "imported" {
		binding, err = s.importer.ensureDeliveryTask(ctx, task.AccountID, task.AllowCreate, task.Options)
	}
	if err != nil {
		s.failed(task, err)
		return true
	}
	if task.AllowCreate && task.ImportOperationID == "" {
		if err := s.store.PinDeliveryImportOperation(ctx, task, binding); err != nil {
			s.failed(task, err)
			return true
		}
		task.ImportOperationID = binding.OperationID
	}
	if binding.State != "imported" {
		if !s.update(task, "importing", "", "", nil, 0) {
			return true
		}
		if binding.State == "queued" {
			err = s.importer.processQueued(ctx, binding)
		} else {
			// Never blindly replay a POST whose outcome is uncertain. Confirmation is
			// itself retried automatically with backoff, using the existing marker.
			err = s.importer.reconcile(ctx, binding.ID)
		}
		if err != nil {
			s.failed(task, err)
			return true
		}
		binding, err = s.store.GetSub2ImportByID(ctx, binding.ID)
		if err != nil {
			s.failBindingRead(task, err)
			return true
		}
	}
	if binding.State != "imported" || binding.Sub2AccountID <= 0 {
		s.failed(task, &recoveryOperationError{Code: "protocol_error"})
		return true
	}
	if !task.ReconcileOnly && !task.AllowCreate && !task.MatchesOriginalBinding(binding) {
		s.failed(task, &recoveryOperationError{Code: "identity_changed", RequiresAction: true})
		return true
	}
	account, err = s.store.GetAccountByID(ctx, task.AccountID)
	if err != nil {
		s.failed(task, recoveryVersionError(err))
		return true
	}
	detail, err := s.recovery.sub2Account(ctx, binding.Sub2AccountID)
	if err != nil {
		s.failed(task, err)
		return true
	}
	if (task.OriginalBindingID > 0 || task.ReconcileOnly) && !boundImportMarkerMatches(detail, binding) {
		s.failed(task, store.ErrRecoveryBindingChanged)
		return true
	}
	if err := verifyBoundRecoveryIdentity(detail, account, binding); err != nil {
		s.failed(task, err)
		return true
	}
	if task.AllowCreate || task.ReconcileOnly {
		if err := verifySub2AccountIdentity(detail, binding.Sub2AccountID, account.ID, account); err != nil {
			s.failed(task, store.ErrRecoveryBindingChanged)
			return true
		}
	}
	if task.ReconcileOnly {
		task, err = s.store.PromoteReconciledDelivery(ctx, task, binding)
		if err != nil {
			s.failed(current, err)
			return true
		}
	}
	scheduled, known := boolField(detail, "schedulable")
	status, _ := detail["status"].(string)
	if !known || recoveryAccountDisabled(detail) || !scheduled && task.AllowCreate && !strings.EqualFold(status, "error") {
		s.failed(task, &recoveryOperationError{Code: "manual_pause", RequiresAction: true})
		return true
	}
	message, _ := detail["error_message"].(string)
	restoreSchedule := scheduled || strings.EqualFold(status, "error") && strings.Contains(message, "401")
	observed, ok := observedImportOperation(detail, account.ID)
	if !ok {
		s.failed(task, store.ErrRecoveryBindingChanged)
		return true
	}
	binding.ObservedRemoteOperation = &observed
	recovery, _, err := s.store.CreateAccountDeliveryRecoveryTaskForIntent(ctx, task, binding, restoreSchedule)
	if err != nil {
		s.failed(task, err)
		return true
	}
	if !s.update(task, "verifying", "", "", nil, recovery.ID) {
		return true
	}
	// Release before waking; the recovery worker uses the same account lease.
	lease.Release()
	s.recovery.notify()
	return true
}

func (s *accountDeliveryService) failBindingRead(task store.AccountDelivery, err error) {
	if !errors.Is(err, store.ErrSub2ImportNotFound) {
		err = &recoveryStorageReadError{err}
	}
	s.failed(task, err)
}

func listDeliveryStatuses(ctx context.Context, history *store.Store, destinations ...string) (map[int64]store.AccountDelivery, error) {
	tasks, err := history.ListLatestAccountDeliveries(ctx, destinations...)
	if err != nil {
		return nil, err
	}
	result := make(map[int64]store.AccountDelivery, len(tasks))
	for _, task := range tasks {
		task, err = deliveryStatus(ctx, history, task)
		if err != nil {
			return nil, err
		}
		result[task.AccountID] = task
	}
	return result, nil
}

type deliveryReceipt struct {
	store.AccountDelivery
	CredentialVersion int64 `json:"credential_version"`
}

func newDeliveryReceipt(task store.AccountDelivery) deliveryReceipt {
	return deliveryReceipt{AccountDelivery: task, CredentialVersion: task.CredentialVersion}
}

func deliveryStatus(ctx context.Context, history *store.Store, task store.AccountDelivery) (store.AccountDelivery, error) {
	task.ReceiptCredentialVersion = task.CredentialVersion
	if task.State == "canceled" && task.LastError == store.Sub2MissingMessage {
		task.ErrorCode = "sub2_account_missing"
	}
	if task.RecoveryTaskID == 0 {
		// The recovery can commit before the worker writes its ID back to this delivery.
		recovery, err := history.GetAccountRecoveryTaskForDelivery(ctx, task.ID)
		if err == nil {
			task.RecoveryTaskID = recovery.ID
		} else if !errors.Is(err, store.ErrAccountRecoveryNotFound) {
			return store.AccountDelivery{}, err
		}
	}
	if task.RecoveryTaskID > 0 {
		recovery, err := history.GetAccountRecoveryTaskByIDForDestination(ctx, task.RecoveryTaskID, task.DestinationKey)
		if err != nil {
			return store.AccountDelivery{}, err
		}
		if recovery.AccountID != task.AccountID || recovery.DeliveryID != task.ID || recovery.Purpose != "delivery" {
			return store.AccountDelivery{}, store.ErrRecoveryBindingChanged
		}
		task.SourceCredentialAttemptID, task.ResultCredentialAttemptID = recovery.SourceCredentialAttemptID, recovery.ResultCredentialAttemptID
		task.LastError, task.ManualAction, task.RequiresAction = recovery.LastError, recovery.ManualAction, recovery.RequiresAction
		task.FailureStage, task.ErrorCode, task.HTTPStatus, task.Diagnostic = recovery.FailureStage, recovery.ErrorCode, recovery.HTTPStatus, recovery.Diagnostic
		task.NextRetryAt, task.RetryCount, task.UpdatedAt = recovery.NextRetryAt, recovery.RetryCount, recovery.UpdatedAt
		switch {
		case recovery.State == store.RecoveryCompleted:
			task.State = "completed"
		case recovery.State == store.RecoveryCanceled:
			task.State = "canceled"
		case recovery.RequiresAction:
			task.State = "requires_action"
		case recovery.NextRetryAt != nil:
			task.State = "retry_wait"
		default:
			task.State = "verifying"
		}
	}
	if accountRecoveryService != nil && accountRecoveryService.paused.Load() && task.State != "completed" && task.State != "canceled" {
		task.BlockedReason = "后台服务已暂停，需要恢复服务后继续"
	}
	return task, nil
}

// Retry rechecks the existing durable operation. An unknown create outcome is
// reconciled by its original marker, never converted into another create.
func (s *accountDeliveryService) handleAction(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/account-deliveries/"), "/"), "/")
	read := len(parts) == 1
	if !read && (len(parts) != 2 || parts[1] != "retry") {
		respondJSONStatus(w, 404, LoginResponse{Message: "交付操作不存在"})
		return
	}
	if (read && r.Method != http.MethodGet) || (!read && r.Method != http.MethodPost) {
		respondJSONStatus(w, 405, LoginResponse{Message: "Method not allowed"})
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		respondJSONStatus(w, 400, LoginResponse{Message: "交付任务 ID 无效"})
		return
	}
	if !s.importer.configured() {
		respondJSONStatus(w, 503, LoginResponse{Message: "Sub2 未配置"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	task, err := s.store.GetAccountDelivery(ctx, id)
	if errors.Is(err, store.ErrAccountDeliveryNotFound) || (err == nil && task.DestinationKey != s.importer.destinationKey) {
		respondJSONStatus(w, 404, LoginResponse{Message: "交付任务不存在"})
		return
	}
	if err != nil {
		respondJSONStatus(w, 503, LoginResponse{Message: "交付状态读取失败"})
		return
	}
	if read {
		task, err = deliveryStatus(ctx, s.store, task)
		if err != nil {
			respondJSONStatus(w, 503, LoginResponse{Message: "交付状态读取失败"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		respondJSON(w, map[string]any{"success": true, "delivery": newDeliveryReceipt(task)})
		return
	}
	var expected struct {
		CredentialVersion *int64 `json:"credential_version"`
		IntentRevision    *int64 `json:"intent_revision"`
	}
	if r.Body != nil {
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&expected); err != io.EOF {
			if err != nil || expected.CredentialVersion == nil || *expected.CredentialVersion <= 0 ||
				expected.IntentRevision == nil || *expected.IntentRevision < 0 || decoder.Decode(new(any)) != io.EOF {
				respondJSONStatus(w, 400, LoginResponse{Message: "任务版本参数无效"})
				return
			}
		}
	}
	if !s.importer.workerMu.TryLock() {
		respondJSONStatus(w, 409, LoginResponse{Message: "正在处理导入，请稍后重试"})
		return
	}
	defer func() { s.importer.workerMu.Unlock(); s.importer.notifyDelivery() }()
	lease, err := s.store.AcquireAccountRecovery(ctx, task.AccountID)
	if err != nil {
		respondJSONStatus(w, 409, LoginResponse{Message: "账号正在处理"})
		return
	}
	defer lease.Release()
	locked, err := s.store.GetAccountDelivery(ctx, id)
	if err != nil {
		respondJSONStatus(w, 503, LoginResponse{Message: "交付状态读取失败"})
		return
	}
	if (expected.IntentRevision == nil && locked.IntentRevision != 0) || !locked.SameIntent(task) ||
		locked.SupersededBy != 0 || locked.State == "canceled" || locked.State == "completed" ||
		expected.CredentialVersion != nil && (*expected.CredentialVersion != locked.CredentialVersion || *expected.IntentRevision != locked.IntentRevision) {
		respondJSONStatus(w, 409, LoginResponse{Code: "delivery_stale", Message: "任务已变化，请刷新后核对"})
		return
	}
	latest, err := s.store.GetLatestAccountDelivery(ctx, locked.AccountID, locked.DestinationKey)
	if err != nil {
		respondJSONStatus(w, 503, LoginResponse{Message: "交付状态读取失败"})
		return
	}
	if !latest.SameIntent(locked) {
		respondJSONStatus(w, 409, LoginResponse{Code: "delivery_stale", Message: "交付任务已被替代"})
		return
	}
	if locked.RecoveryTaskID == 0 {
		prior, readErr := s.store.GetAccountRecoveryTaskForDelivery(ctx, locked.ID)
		if readErr == nil {
			b, readErr := s.store.GetSub2Import(ctx, locked.DestinationKey, locked.AccountID)
			if readErr != nil && !errors.Is(readErr, store.ErrSub2ImportNotFound) {
				respondJSONStatus(w, 503, LoginResponse{Message: "交付绑定读取失败"})
				return
			}
			if readErr != nil || prior.AccountID != locked.AccountID || prior.DestinationKey != locked.DestinationKey ||
				prior.DeliveryID != locked.ID || prior.Sub2AccountID != b.Sub2AccountID || !locked.MatchesOriginalBinding(b) ||
				prior.State == store.RecoveryCompleted || prior.State == store.RecoveryCanceled {
				respondJSONStatus(w, 409, LoginResponse{Code: "delivery_stale", Message: "恢复任务或绑定已变化，请刷新后核对"})
				return
			}
			if readErr = s.store.ValidateRecoveryBinding(ctx, prior, b); readErr != nil {
				failure := recoveryVersionError(readErr)
				if errors.Is(readErr, store.ErrRecoveryBindingChanged) || errors.Is(readErr, store.ErrRecoveryBindingUnconfirmed) || errors.Is(readErr, store.ErrAccountRecoveryVersionChanged) {
					respondJSONStatus(w, 409, LoginResponse{Code: "delivery_stale", Message: "恢复任务或绑定已变化，请刷新后核对"})
				} else {
					respondJSONStatus(w, 503, LoginResponse{Message: failure.Error()})
				}
				return
			}
			locked, err = s.store.UpdateAccountDeliveryForOperation(ctx, locked, "verifying", "", "", nil, prior.ID)
			if err != nil {
				if errors.Is(err, store.ErrAccountDeliverySettled) {
					respondJSONStatus(w, 409, LoginResponse{Code: "delivery_stale", Message: "交付任务已变化，请刷新后核对"})
				} else {
					respondJSONStatus(w, 503, LoginResponse{Message: "恢复任务交接信息写入失败，请刷新后核对"})
				}
				return
			}
		} else if !errors.Is(readErr, store.ErrAccountRecoveryNotFound) {
			respondJSONStatus(w, 503, LoginResponse{Message: "恢复状态读取失败"})
			return
		}
	}
	if locked.RecoveryTaskID > 0 {
		// A recovery may have advanced independently. Never redirect a receipt's retry to another task.
		_, _, err = s.recovery.enqueueWithIntent(ctx, locked.AccountID, false, sub2RecoveryRequest{receipt: &locked, ExpectedTaskID: &locked.RecoveryTaskID})
	} else {
		err = s.store.WakeAccountDeliveryForIntent(ctx, locked)
	}
	if err != nil {
		if errors.Is(err, store.ErrFirstImportAuthorizationRequired) {
			respondJSONStatus(w, 409, LoginResponse{Code: store.FirstImportAuthorizationRequiredCode, Message: err.Error()})
		} else if errors.Is(err, store.ErrAccountDeliverySettled) || errors.Is(err, store.ErrAccountRecoveryStale) {
			respondJSONStatus(w, 409, LoginResponse{Code: "delivery_stale", Message: "任务已变化，请刷新后核对"})
		} else {
			respondJSONStatus(w, 409, LoginResponse{Message: classifyRecoveryError(err).Error()})
		}
		return
	}
	respondJSONStatus(w, 202, map[string]any{"success": true, "queued": true})
}
