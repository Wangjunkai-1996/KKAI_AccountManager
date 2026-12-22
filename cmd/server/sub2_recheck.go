package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func (s *sub2RecoveryService) handleRecheckRetry(w http.ResponseWriter, r *http.Request, taskID int64) {
	if r.Method != http.MethodPost {
		recoveryAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "请求方法不支持")
		return
	}
	if !s.configured() || s.paused.Load() || s.ctx.Err() != nil {
		recoveryAPIError(w, http.StatusServiceUnavailable, "recovery_unavailable", "恢复服务暂不可用")
		return
	}
	task, err := s.store.GetAccountRecoveryTaskByIDForDestination(r.Context(), taskID, s.sub2.destinationKey)
	if errors.Is(err, store.ErrAccountRecoveryNotFound) {
		recoveryAPIError(w, http.StatusNotFound, "recovery_not_found", "恢复任务不存在")
		return
	}
	if err != nil {
		recoveryAPIError(w, http.StatusInternalServerError, "recovery_read_failed", "读取恢复任务失败")
		return
	}
	if _, _, err := s.validateRecheckOwnership(r.Context(), task); err != nil {
		recoveryAPIError(w, http.StatusConflict, "recheck_not_resumable", safeRecoveryMessage(err))
		return
	}
	resumed, err := s.store.RetryAccountRecoveryRecheck(r.Context(), taskID, s.sub2.destinationKey)
	if err != nil {
		recoveryAPIError(w, http.StatusInternalServerError, "recheck_retry_failed", "复检提交失败，请刷新后重试")
		return
	}
	if !resumed {
		recoveryAPIError(w, http.StatusConflict, "recheck_not_resumable", "复检状态已变化，请刷新后重试")
		return
	}
	s.notify()
	respondJSONStatus(w, http.StatusAccepted, map[string]any{"success": true, "task_id": taskID})
}

// The existing recovery worker runs one persisted follow-up when its login
// queue is empty. Closing the page or restarting does not discard the probe.
func (s *sub2RecoveryService) processNextRecheck() bool {
	ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
	check, err := s.store.ClaimAccountRecoveryRecheckForDestination(ctx, time.Now(), s.sub2.destinationKey)
	cancel()
	if err != nil {
		if !errors.Is(err, store.ErrQueueDeferred) || !retryStorageRead(s.ctx, err) {
			s.pauseRecovery(0, err)
		}
		return false
	}
	if check == nil {
		return false
	}
	s.processRecheck(*check)
	return true
}

func (s *sub2RecoveryService) finishRecheck(check store.AccountRecoveryRecheck, state, message string, next *time.Time) {
	if err := s.persistRecoveryState(func(ctx context.Context) error {
		return s.store.FinishAccountRecoveryRecheck(ctx, check.TaskID, state, message, next)
	}); err != nil {
		s.pauseRecovery(check.TaskID, err)
	}
}

func (s *sub2RecoveryService) advanceSchedulingRechecks(ctx context.Context, statuses map[int64]sub2AccountStatus, generation uint64) error {
	dest := s.sub2.destinationKey
	checks, err := s.store.SchedulingRechecks(ctx, dest)
	if err != nil {
		return err
	}
	for id, check := range checks {
		st := statuses[id]
		if !st.Imported || st.Stale || st.Unknown || st.readyRecheckID != check.TaskID || st.CheckedAt.Sub(check.UpdatedAt) < time.Minute {
			continue
		}
		s.monitorMu.Lock()
		if s.monitorGeneration != generation || !s.autoRecovery.Load() || s.paused.Load() || s.ctx.Err() != nil {
			s.monitorMu.Unlock()
			return nil
		}
		moved, err := s.store.AdvanceSchedulingRecheck(ctx, dest, check, st.Sub2AccountID, st.CheckedAt)
		s.monitorMu.Unlock()
		if err != nil {
			return err
		}
		if moved {
			s.notify()
		}
	}
	return nil
}

func (s *sub2RecoveryService) recheckFailure(check store.AccountRecoveryRecheck, err error) {
	failure := classifyRecoveryError(err)
	var localRead *recoveryStorageReadError
	if errors.As(err, &localRead) {
		if !temporaryStorageRead(localRead) {
			s.pauseRecovery(check.TaskID, localRead)
			return
		}
		failure = &recoveryOperationError{Code: "storage_read_deferred"}
	}
	if failure.Code == "manual_pause" || failure.Code == "version_changed" || failure.Code == "sub2_account_missing" {
		s.finishRecheck(check, "canceled", failure.Error(), nil)
	} else if failure.RequiresAction {
		s.finishRecheck(check, "requires_action", failure.Error(), nil)
	} else {
		next := time.Now().UTC().Add(recoveryRetryDelay(failure, check.RetryCount))
		s.finishRecheck(check, "pending", failure.Error(), &next)
	}
}

func (s *sub2RecoveryService) processRecheck(check store.AccountRecoveryRecheck) {
	if s.sub2 != nil && s.sub2.vm2.managed(check.AccountID) {
		s.finishRecheck(check, "canceled", "账号已由 vm2 接管", nil)
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, recoveryProbeTimeout+30*time.Second)
	defer cancel()
	lease, err := s.store.AcquireAccountRecovery(ctx, check.AccountID)
	if err != nil {
		if errors.Is(err, store.ErrAccountBusy) {
			err = &recoveryOperationError{Code: "account_busy"}
		}
		s.recheckFailure(check, err)
		return
	}
	defer lease.Release()
	task, err := s.store.GetAccountRecoveryTaskByID(ctx, check.TaskID)
	if err != nil {
		s.recheckFailure(check, err)
		return
	}
	binding, beforeProbe, err := s.validateRecheckOwnership(ctx, task)
	if err != nil {
		s.recheckFailure(check, err)
		return
	}
	s.monitorMu.Lock()
	generation := s.monitorGeneration
	s.monitorMu.Unlock()
	scope, err := s.store.GetInspectionScope(ctx, s.sub2.destinationKey)
	if err != nil {
		s.recheckFailure(check, &recoveryStorageReadError{err})
		return
	}
	validateAutomaticContext := func(readCtx context.Context) error {
		if !s.scanGenerationCurrent(generation) {
			return &recoveryOperationError{Code: "inspection_scope_paused"}
		}
		currentScope, err := s.store.GetInspectionScope(readCtx, s.sub2.destinationKey)
		if err != nil {
			return &recoveryStorageReadError{err}
		}
		if currentScope != scope {
			return &recoveryOperationError{Code: "inspection_scope_paused"}
		}
		return nil
	}
	if check.LastError == store.SchedulingRecheckMessage {
		// The limit can return between monitor observation and worker claim.
		if err := verifySub2Scheduling(beforeProbe, true); err != nil {
			s.recheckFailure(check, err)
			return
		}
	}
	err = s.verifySub2AccountProbe(ctx, task.Sub2AccountID)
	// The probe preserves concurrent failures. Re-read ownership and runtime
	// state: a successful request cannot clear or supersede another request's 401.
	current, detail, ownershipErr := s.validateRecheckOwnership(ctx, task)
	if ownershipErr == nil && !sameTempCleanupBinding(current, binding) {
		ownershipErr = &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	if ownershipErr != nil {
		s.recheckFailure(check, ownershipErr)
		return
	}
	if err == nil {
		readCleanupDetail := func(readCtx context.Context) (map[string]any, error) {
			current, latest, err := s.validateRecheckOwnership(readCtx, task)
			if err != nil {
				return nil, err
			}
			if !sameTempCleanupBinding(current, binding) {
				return nil, &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
			}
			if err := verifySub2RecoveryRuntime(latest); err != nil {
				return nil, err
			}
			if scheduled, known := boolField(latest, "schedulable"); !known || !scheduled {
				return nil, &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
			}
			active, err := activeTempUnschedulable(latest)
			if err != nil {
				return nil, err
			}
			if active {
				if err := validateAutomaticContext(readCtx); err != nil {
					return nil, err
				}
			}
			return latest, nil
		}
		detail, err = s.clearTempAfterProbe(ctx, task.Sub2AccountID, beforeProbe, readCleanupDetail)
		if err != nil {
			s.recheckFailure(check, err)
			return
		}
		if schedulingErr := verifySub2Scheduling(detail, true); schedulingErr != nil {
			s.recheckFailure(check, schedulingErr)
			return
		}
		s.finishRecheck(check, "passed", tempCleanupSummary(detail), nil)
		return
	}
	failure := classifyRecoveryError(err)
	if workspaceIssue(failure.Code) {
		if err := s.store.RecordWorkspaceProbe(ctx, task, binding, failure.Code, fmt.Sprintf("workspace:sub2:%d:%d:recheck:%d", task.ID, task.ResultCredentialAttemptID, check.Round)); err != nil {
			s.recheckFailure(check, err)
			return
		}
		s.finishRecheck(check, "requires_action", failure.Error(), nil)
		return
	}
	if accountDeactivationConfirmed(failure.Code) {
		if err := s.handleOfficialSub2Probe(ctx, lease, binding, task.ResultCredentialAttemptID, failure); err != nil {
			s.recheckFailure(check, err)
		}
		return
	}
	if !failure.CredentialInvalid {
		s.recheckFailure(check, failure)
		return
	}
	if !s.autoRecovery.Load() {
		next := time.Now().UTC().Add(5 * time.Minute)
		s.finishRecheck(check, "pending", "Sub2 凭据已失效；自动恢复关闭，启用后继续处理", &next)
		return
	}
	if err := validateAutomaticContext(ctx); err != nil {
		s.recheckFailure(check, err)
		return
	}
	if _, err := s.store.QueueAccountRecoveryFromRecheck(ctx, task.ID); err != nil {
		if errors.Is(err, store.ErrAccountBusy) || errors.Is(err, store.ErrAccountRecoveryVersionChanged) {
			err = &recoveryOperationError{Code: "version_changed"}
		}
		s.recheckFailure(check, err)
		return
	}
	s.notify()
}

func (s *sub2RecoveryService) validateRecheckOwnership(ctx context.Context, task store.AccountRecoveryTask) (store.Sub2Import, map[string]any, error) {
	if failure, err := s.automationFailure(ctx, task.AccountID); err != nil {
		return store.Sub2Import{}, nil, err
	} else if failure != nil {
		return store.Sub2Import{}, nil, failure
	}
	latest, err := s.store.GetLatestAccountRecoveryTaskForDestination(ctx, task.AccountID, s.sub2.destinationKey)
	if err != nil {
		return store.Sub2Import{}, nil, err
	}
	if latest.ID != task.ID || latest.State != store.RecoveryCompleted || !task.OriginalSchedulable {
		return store.Sub2Import{}, nil, &recoveryOperationError{Code: "version_changed", RequiresAction: true}
	}
	if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(ctx, task.ID)); err != nil {
		return store.Sub2Import{}, nil, err
	}
	account, err := s.store.GetAccountByID(ctx, task.AccountID)
	if err != nil {
		return store.Sub2Import{}, nil, err
	}
	binding, err := s.sub2.store.GetSub2Import(ctx, s.sub2.destinationKey, task.AccountID)
	if err != nil && !errors.Is(err, store.ErrSub2ImportNotFound) {
		return store.Sub2Import{}, nil, err
	}
	if err != nil || binding.State != "imported" || binding.Sub2AccountID != task.Sub2AccountID {
		return store.Sub2Import{}, nil, &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	detail, err := s.sub2Account(withSub2StatusFresh(ctx), task.Sub2AccountID)
	if err != nil {
		return store.Sub2Import{}, nil, err
	}
	if err := s.verifyTaskBinding(ctx, task, account, binding, detail); err != nil {
		return store.Sub2Import{}, nil, err
	}
	if err := s.verifyRecheckCheckpoint(ctx, task, detail, binding); err != nil {
		return store.Sub2Import{}, nil, err
	}
	scheduled, ok := boolField(detail, "schedulable")
	if !ok {
		return store.Sub2Import{}, nil, &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
	}
	status, _ := detail["status"].(string)
	if recoveryAccountDisabled(detail) || strings.EqualFold(status, "active") && !scheduled {
		return store.Sub2Import{}, nil, &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
	}
	return binding, detail, nil
}

func (s *sub2RecoveryService) verifyRecheckCheckpoint(ctx context.Context, task store.AccountRecoveryTask, detail map[string]any, binding store.Sub2Import) error {
	changed := &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	if task.Purpose == "delivery" && task.DeliveryID > 0 {
		delivery, err := s.store.GetAccountDelivery(ctx, task.DeliveryID)
		if err != nil {
			return err
		}
		if delivery.OriginalBindingID > 0 {
			if !delivery.MatchesOriginalBinding(binding) || delivery.RecoveryTaskID != task.ID ||
				delivery.CredentialVersion != task.ResultCredentialAttemptID || task.ResultCredentialAttemptID <= 0 ||
				delivery.State == "canceled" || !boundImportMarkerMatches(detail, binding) {
				return changed
			}
		}
	}
	if !recoveryMarkerMatches(detail, task) {
		return changed
	}
	return nil
}

func (s *sub2RecoveryService) delayedRecheckRetryOwned(ctx context.Context, task store.AccountRecoveryTask, detail map[string]any) bool {
	if task.RetryAction != "relogin" && task.RetryAction != "resume" {
		return false
	}
	parent, err := s.store.GetAccountRecoveryRecheckParent(ctx, task.ID)
	if err != nil || parent.State != store.RecoveryCompleted || parent.AccountID != task.AccountID || parent.Sub2AccountID != task.Sub2AccountID || parent.ResultCredentialAttemptID != task.SourceCredentialAttemptID {
		return false
	}
	binding, err := s.store.GetSub2Import(ctx, s.sub2.destinationKey, task.AccountID)
	if err != nil || binding.State != "imported" || binding.Sub2AccountID != task.Sub2AccountID || s.verifyRecheckCheckpoint(ctx, parent, detail, binding) != nil {
		return false
	}
	scheduled, ok := boolField(detail, "schedulable")
	status, _ := detail["status"].(string)
	if !ok || recoveryAccountDisabled(detail) {
		return false
	}
	// A saved phase after disabling confirms that this worker owns the pause;
	// validating/disabling alone cannot distinguish an operator's intervention.
	pauseConfirmed := task.FailureStage == store.RecoveryLoggingIn || task.FailureStage == store.RecoveryLoginSucceeded ||
		task.FailureStage == store.RecoveryIdentityVerified || task.FailureStage == store.RecoveryApplyingCredentials
	beforeApply := task.FailureStage == "delayed_recheck" || task.FailureStage == store.RecoveryValidating ||
		task.FailureStage == store.RecoveryDisablingSchedule || pauseConfirmed
	if !beforeApply {
		return false
	}
	return scheduled || strings.EqualFold(status, "error") || pauseConfirmed
}
