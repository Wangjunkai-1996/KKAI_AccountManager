package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/probe"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const sub2MonitorInterval = time.Minute

// Counts are nullable until the local inventory has been enumerated successfully.
type monitorScanResult struct {
	cycle *monitorScanCycle

	Outcome             string `json:"outcome"`
	Targets             *int   `json:"targets"`
	Fresh               *int   `json:"fresh"`
	Unknown             *int   `json:"unknown"`
	Unattempted         *int   `json:"unattempted"`
	Changed             *int   `json:"changed"`
	ChecksSubmitted     int    `json:"checks_submitted"`
	ChecksDeferredBusy  int    `json:"checks_deferred_busy"`
	TempCleanupQueued   int    `json:"temp_cleanup_queued"`
	TempCleanupDeferred int    `json:"temp_cleanup_deferred"`
	RecoveriesCreated   int    `json:"recoveries_created"`
	RecoveriesReused    int    `json:"recoveries_reused"`
	RecoveriesRequeued  int    `json:"recoveries_requeued"`
}

func (r monitorScanResult) classify(interrupted, failed bool) (outcome string, effective bool) {
	switch {
	case interrupted:
		return "interrupted", false
	case failed || r.Targets == nil:
		return "failed", false
	case *r.Targets == 0:
		return "empty", true
	case *r.Fresh == *r.Targets:
		return "complete", true
	default:
		return "partial", *r.Fresh > 0
	}
}

func (s *sub2RecoveryService) enqueueForScan(ctx context.Context, accountID int64, result *monitorScanResult) error {
	// Count a successful state transition separately from a reused task.
	task, created, err := s.enqueue(ctx, accountID)
	if err != nil {
		return err
	}
	switch {
	case created:
		result.RecoveriesCreated++
	case task.RequeuedByCaller:
		result.RecoveriesRequeued++
	default:
		result.RecoveriesReused++
	}
	return nil
}

type sub2MonitorState struct {
	VM2              map[int64]sub2AccountStatus `json:"vm2,omitempty"`
	VM2Enabled       bool                        `json:"vm2_enabled,omitempty"`
	ScanCycle        *monitorScanCycle           `json:"scan_cycle,omitempty"`
	MonitorInstance  string                      `json:"monitor_instance"`
	ScanSeq          uint64                      `json:"scan_seq"`
	LastScan         *monitorScanResult          `json:"last_scan"`
	LastEffectiveSeq uint64                      `json:"last_effective_seq"`
	LastEffectiveAt  *time.Time                  `json:"last_effective_at"`

	LastScanAt       *time.Time `json:"last_scan_at"`
	NextScanAt       *time.Time `json:"next_scan_at"`
	Scanning         bool       `json:"scanning"`
	LastError        string     `json:"last_error"`
	AutoCheckBatchID string     `json:"auto_check_batch_id"`
	Summary          string     `json:"summary"`
}

func (s *sub2RecoveryService) recoverySettings() any {
	inspection := s.inspectionSummary()
	var overdue *int64
	if s.configured() {
		readCtx, cancel := context.WithTimeout(s.ctx, time.Second)
		seconds, err := s.store.RecheckOverdueSeconds(readCtx, time.Now(), s.sub2.destinationKey)
		cancel()
		if err == nil {
			overdue = &seconds
		}
	}
	s.monitorMu.Lock()
	defer s.monitorMu.Unlock()
	state := s.monitorState
	if s.sub2 != nil {
		state.VM2 = s.sub2.vm2.snapshot()
		state.VM2Enabled = s.sub2.vm2.enabled()
	}
	enabled := s.autoRecovery.Load()
	blockedReason := ""
	switch {
	case s.paused.Load():
		blockedReason = "恢复任务存储故障，已停止派发；修复存储后需重启服务"
	case s.ctx.Err() != nil:
		blockedReason = "恢复服务已停止"
	case !s.configured():
		blockedReason = "Sub2 恢复服务未配置"
	case s.checker == nil:
		blockedReason = "账号检测服务未配置"
	case s.checker.paused.Load():
		blockedReason = "账号检测服务已暂停，请重启服务"
	case s.checker.ctx.Err() != nil:
		blockedReason = "账号检测服务已停止"
	}
	running := enabled && blockedReason == ""
	if !running {
		state.NextScanAt = nil
		state.Scanning = false
	}
	return struct {
		Success               bool             `json:"success"`
		Enabled               bool             `json:"enabled"`
		AutoRecoveryEnabled   bool             `json:"auto_recovery_enabled"`
		Running               bool             `json:"running"`
		BlockedReason         string           `json:"blocked_reason"`
		IntervalSeconds       int              `json:"interval_seconds"`
		RecheckOverdueSeconds *int64           `json:"recheck_overdue_seconds"`
		Inspection            inspectionReport `json:"inspection"`
		sub2MonitorState
	}{true, enabled, enabled, running, blockedReason, int(sub2MonitorInterval.Seconds()), overdue, inspection, state}
}

func (s *sub2RecoveryService) notifyMonitor() {
	select {
	case s.monitorWake <- struct{}{}:
	default:
	}
}

func (s *sub2RecoveryService) saveRecoverySetting(ctx context.Context, enabled bool) error {
	// Serialize concurrent settings writes so the database and running monitor
	// always agree about the user's last saved choice.
	s.monitorMu.Lock()
	defer s.monitorMu.Unlock()
	if err := s.store.SetAutoRecoveryEnabled(ctx, enabled); err != nil {
		return err
	}
	if s.autoRecovery.Swap(enabled) != enabled {
		s.monitorGeneration++
	}
	return nil
}

func (s *sub2RecoveryService) monitor() {
	defer s.wg.Done()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
		case <-s.monitorWake:
		}
		if !s.paused.Load() {
			if s.configured() {
				if err := s.store.SyncPlusActivation(s.ctx, s.sub2.destinationKey, s.activationTime()); err != nil {
					if s.ctx.Err() == nil {
						s.activationBlocked.Store(true)
					}
				} else {
					s.wakePlusActivation()
				}
				_ = s.observeInspection(s.ctx) // Remote and local persistence budgets are independent of the recovery switch.
				s.notify()
			}
			s.retryDueRecoveries()
			if s.autoRecovery.Load() {
				s.scanSub2Accounts()
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(sub2MonitorInterval)
	}
}

func recoveryAccountDisabled(detail map[string]any) bool {
	status, _ := detail["status"].(string)
	return !strings.EqualFold(status, "active") && !strings.EqualFold(status, "error")
}

func sub2RecoverySuspect(status sub2AccountStatus) bool {
	// Active + schedulable=false has no reliable pause provenance. Do not infer
	// operator intent or turn it back on from a local expired token alone.
	return status.Imported && status.Exists && !status.Unknown && !status.Stale && strings.EqualFold(status.Status, "error") && status.Schedulable != nil
}

func sub2RecoveryPoolCandidate(status sub2AccountStatus) bool {
	if !status.Imported || !status.Exists || status.Unknown || status.Stale || status.Schedulable == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(status.Status), "error") {
		return true
	}
	// An active, scheduled account also qualifies when a current AUTH check
	// confirms invalid credentials. Remote active status alone is insufficient.
	return strings.EqualFold(strings.TrimSpace(status.Status), "active") && *status.Schedulable
}

// Use the shared classification so explicit terminal codes take precedence
// over a generic HTTP/SSE 401, and stale or canceled checks never qualify.
func accountCheckRecoveryCandidate(check *store.AccountCheck) bool {
	return check != nil && check.State == "finished" && check.Freshness == "current" &&
		(check.RequiredAction == "reauthorize" || check.RequiredAction == "verify_remote_refresh")
}

func (s *sub2RecoveryService) scanSub2Accounts() {
	if !s.configured() || !s.autoRecovery.Load() || s.paused.Load() || s.ctx.Err() != nil {
		return
	}
	s.monitorMu.Lock()
	if s.monitorState.Scanning {
		s.monitorMu.Unlock()
		return
	}
	s.monitorState.Scanning = true
	generation := s.monitorGeneration
	scanSeq := s.monitorState.ScanSeq + 1
	s.monitorMu.Unlock()
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	result := monitorScanResult{}
	summary, lastError, batchID := "", "", ""
	var discoveryIncomplete bool
	defer func() {
		now := time.Now().UTC()
		next := now.Add(sub2MonitorInterval)
		s.monitorMu.Lock()
		defer s.monitorMu.Unlock()
		interrupted := generation != s.monitorGeneration || !s.autoRecovery.Load() || s.ctx.Err() != nil
		if discoveryIncomplete && lastError == "" {
			lastError = errMonitorDiscoveryIncomplete.Error()
		}
		if !interrupted && ctx.Err() != nil && lastError == "" {
			lastError = "本轮巡检已超时"
		}
		if s.paused.Load() && lastError == "" {
			lastError = "恢复服务已暂停"
		}
		outcome, effective := result.classify(interrupted, lastError != "")
		result.Outcome = outcome
		s.monitorState.ScanSeq++
		if effective {
			s.monitorState.LastEffectiveSeq = s.monitorState.ScanSeq
			s.monitorState.LastEffectiveAt = &now
		}
		if result.cycle != nil {
			s.monitorState.ScanCycle = result.cycle
		}
		s.monitorState.LastScan = &result
		s.monitorState.Scanning = false
		s.monitorState.LastScanAt, s.monitorState.NextScanAt = &now, &next
		s.monitorState.Summary, s.monitorState.LastError = summary, lastError
		if batchID != "" {
			s.monitorState.AutoCheckBatchID = batchID
		}
	}()
	statuses, err := s.readMonitorStatuses(ctx, &result)
	if !s.scanGenerationCurrent(generation) {
		return
	}
	discoveryIncomplete = errors.Is(err, errMonitorDiscoveryIncomplete)
	if err != nil && !discoveryIncomplete {
		lastError = "Sub2 状态同步失败，下次扫描重试"
		return
	}
	if err := s.advanceSchedulingRechecks(ctx, statuses, generation); err != nil {
		lastError = "更新调度限制解除后的复检时间失败"
		return
	}
	result.TempCleanupQueued, result.TempCleanupDeferred = s.enqueueTempCleanups(statuses, generation, scanSeq)
	checks, err := s.store.ListAccountCheckSummaries(ctx, s.sub2.destinationKey)
	if err != nil {
		lastError = "读取检测记录失败"
		return
	}
	ids := make([]int64, 0, len(statuses))
	direct := make([]int64, 0)
	unknown := *result.Unknown
	for id, status := range statuses {
		if sub2RecoverySuspect(status) {
			ids = append(ids, id)
		} else if sub2RecoveryPoolCandidate(status) && accountCheckRecoveryCandidate(checks[id].LastResult) {
			direct = append(direct, id)
		}
	}
	// Use the persisted latest check ID as the scan cursor. Accounts with no
	// prior check go first, then the least recently queued item, with account ID
	// as a stable tie breaker. This keeps the existing 100-item limit fair.
	sort.Slice(ids, func(i, j int) bool {
		left, right := checks[ids[i]].LatestTask, checks[ids[j]].LatestTask
		switch {
		case left == nil && right != nil:
			return true
		case left != nil && right == nil:
			return false
		case left != nil && right != nil && left.ID != right.ID:
			return left.ID < right.ID
		default:
			return ids[i] < ids[j]
		}
	})
	sort.Slice(direct, func(i, j int) bool { return direct[i] < direct[j] })
	candidateCount := len(ids) + len(direct)
	waiting, submitted, toCheck := 0, 0, make([]int64, 0)
	for _, id := range ids {
		if !s.scanGenerationCurrent(generation) || ctx.Err() != nil {
			return
		}
		allowed, err := s.automaticRecoveryAllowed(ctx, id)
		if err != nil {
			lastError = "读取恢复记录失败"
			return
		}
		if !allowed {
			waiting++
			continue
		}
		check := checks[id]
		if check.LastResult != nil && check.LastResult.FinishedAt != nil && time.Since(time.UnixMilli(*check.LastResult.FinishedAt)) <= 5*time.Minute {
			if _, err := s.validateCandidate(ctx, id); err == nil {
				direct = append(direct, id)
				continue
			} else if !errors.Is(err, errRecoveryNotCandidate) {
				lastError = "读取检测记录失败"
				return
			}
		}
		if !check.Eligible || check.CooldownRemainingSeconds > 0 || (check.LatestTask != nil && (check.LatestTask.State == "queued" || check.LatestTask.State == "running")) {
			waiting++
			continue
		}
		toCheck = append(toCheck, id)
		if len(toCheck) == 100 {
			break
		}
	}
	if len(toCheck) > 0 && s.scanGenerationCurrent(generation) {
		batch, err := s.queueRecoveryChecks(ctx, toCheck, false)
		if err != nil {
			var checkErr *store.AccountCheckError
			if errors.As(err, &checkErr) && checkErr.Code == "batch_active" {
				result.ChecksDeferredBusy = len(toCheck)
				summary = "已有检测批次运行，下一轮继续检查 Sub2 异常账号"
			} else if checkErr != nil {
				lastError = checkErr.Message
			} else {
				lastError = "自动检测入队失败，下次扫描重试"
			}
		} else {
			submitted = len(toCheck)
			result.ChecksSubmitted = submitted
			batchID = batch.ID
		}
	}
	// Persist selected checks before any slow direct recovery lookup.
	for _, id := range direct {
		if !s.scanGenerationCurrent(generation) || ctx.Err() != nil {
			return
		}
		allowed, err := s.automaticRecoveryAllowed(ctx, id)
		if err != nil {
			lastError = "读取恢复记录失败"
			return
		}
		if !allowed {
			waiting++
			continue
		}
		if err := s.enqueueForScan(ctx, id, &result); err != nil {
			waiting++
			lastError = "部分账号恢复入队失败，请查看账号检测和恢复详情"
		}
	}
	summary = fmt.Sprintf("待恢复账号 %d 个，提交检测 %d 个，新建恢复 %d 个，重新入队 %d 个，复用 %d 个，等待或冷却 %d 个", candidateCount, submitted, result.RecoveriesCreated, result.RecoveriesRequeued, result.RecoveriesReused, waiting)
	if result.TempCleanupQueued+result.TempCleanupDeferred > 0 {
		summary += fmt.Sprintf("；临时禁调度待清理 %d 个，延期 %d 个", result.TempCleanupQueued, result.TempCleanupDeferred)
	}
	if unknown > 0 {
		summary += fmt.Sprintf("；%d 个状态暂时未知", unknown)
	}
}

func (s *sub2RecoveryService) scanGenerationCurrent(generation uint64) bool {
	s.monitorMu.Lock()
	defer s.monitorMu.Unlock()
	return s.monitorGeneration == generation && s.autoRecovery.Load() && !s.paused.Load() && s.ctx.Err() == nil
}

func (s *sub2RecoveryService) automaticRecoveryAllowed(ctx context.Context, id int64) (bool, error) {
	if failure, err := s.automationFailure(ctx, id); err != nil || failure != nil {
		return false, err
	}
	return s.recoveryTaskAllowsCheck(ctx, id)
}

// Shared task exclusions do not imply that automatic recovery is enabled.
func (s *sub2RecoveryService) recoveryTaskAllowsCheck(ctx context.Context, id int64) (bool, error) {
	if _, active, err := s.store.GetActiveAccountRecoveryTaskForDestination(ctx, id, s.sub2.destinationKey); err != nil || active {
		return false, err
	}
	previous, err := s.store.GetLatestAccountRecoveryTaskForDestination(ctx, id, s.sub2.destinationKey)
	if errors.Is(err, store.ErrAccountRecoveryNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// Structured failures are owned by the durable retry path. A fresh scan
	// must not bypass its deadline or restart a terminal failure.
	if previous.RetryAction != "" {
		return s.successfulLoginSupersedesFailure(ctx, previous)
	}
	// A completed operation does not delay a new check of a remote error.
	if previous.State != store.RecoveryCompleted && time.Since(previous.UpdatedAt) < 30*time.Minute {
		return false, nil
	}
	return true, nil
}

// Delivery is an explicit batch intent and continues after the automatic
// recovery switch is turned off. Automatic recovery itself still obeys it.
func (s *sub2RecoveryService) retryDueRecoveries() {
	if !s.configured() || s.paused.Load() || s.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	if s.autoRecovery.Load() {
		workspaceCtx, workspaceCancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.store.ResumePendingWorkspaceRecoveries(workspaceCtx, &s.workspaceMaintenanceID)
		workspaceCancel()
		if err != nil {
			s.stopRecoveryRead(0, err)
			if s.paused.Load() {
				return
			}
		}
	}
	s.maintainRecoveryRetries(ctx)
	tasks, err := s.store.ListDueRecoveryWindow(ctx, time.Now(), 100, s.sub2.destinationKey, s.autoRecovery.Load(), s.retryDueTime, s.retryDueID)
	if err != nil {
		s.stopRecoveryRead(0, err)
		return
	}
	for _, task := range tasks {
		if ctx.Err() != nil || s.paused.Load() {
			return
		}
		if task.Purpose != "delivery" && !s.autoRecovery.Load() {
			continue
		}
		s.retryDueTime, s.retryDueID = task.NextRetryAt.UnixMilli(), task.ID
		s.retryDueRecovery(ctx, task)
	}
}

func (s *sub2RecoveryService) maintainRecoveryRetries(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	tasks, err := s.store.ListRecoveryMaintenanceTasks(ctx, s.sub2.destinationKey, s.retryMaintenanceID, s.autoRecovery.Load())
	if err != nil {
		s.stopRecoveryRead(0, err)
		return
	}
	for _, task := range tasks {
		if ctx.Err() != nil || s.paused.Load() {
			return
		}
		s.retryMaintenanceID = task.ID
		if task.Purpose != "delivery" && !s.autoRecovery.Load() {
			continue
		}
		if failure, err := s.recoveryAutomationFailure(ctx, task.AccountID, task.ID); err != nil {
			if !errors.Is(err, store.ErrAccountNotFound) {
				s.stopRecoveryRead(task.ID, err)
				return
			}
			continue
		} else if failure != nil {
			if task.NextRetryAt != nil || task.RetryAction == "relogin" || task.RetryAction == "resume" || task.ErrorCode == "binding_evidence_missing" {
				s.recordRecoveryFailure(task, task.FailureStage, failure)
			}
			continue
		}
		if task.RetryAction == "" || task.ErrorCode == "binding_evidence_missing" {
			s.classifyLegacyRecovery(ctx, task)
		}
	}
}

func (s *sub2RecoveryService) retryDueRecovery(parent context.Context, task store.AccountRecoveryTask) {
	// One slow detail read cannot consume the entire retry round.
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	if failure, err := s.recoveryAutomationFailure(ctx, task.AccountID, task.ID); err != nil {
		if !errors.Is(err, store.ErrAccountNotFound) {
			s.stopRecoveryRead(task.ID, err)
		}
		return
	} else if failure != nil {
		s.recordRecoveryFailure(task, task.FailureStage, failure)
		return
	}
	account, err := s.store.GetAccountByID(ctx, task.AccountID)
	if err != nil {
		if !errors.Is(err, store.ErrAccountNotFound) {
			s.stopRecoveryRead(task.ID, err)
			return
		}
		s.recordRecoveryFailure(task, task.FailureStage, &recoveryOperationError{Code: "account_missing", RequiresAction: true})
		return
	}
	binding, err := s.sub2.store.GetSub2Import(ctx, s.sub2.destinationKey, task.AccountID)
	if err != nil && !errors.Is(err, store.ErrSub2ImportNotFound) {
		s.stopRecoveryRead(task.ID, err)
		return
	}
	if err != nil || binding.State != "imported" || binding.Sub2AccountID != task.Sub2AccountID {
		s.recordRecoveryFailure(task, task.FailureStage, &recoveryOperationError{Code: "identity_changed", RequiresAction: true})
		return
	}
	detail, err := s.sub2Account(ctx, task.Sub2AccountID)
	if err == nil {
		err = s.verifyRecoveryRetry(ctx, task, detail, account, binding)
	}
	if err != nil {
		if parent.Err() != nil {
			return
		}
		s.recordRecoveryFailure(task, task.FailureStage, err)
		return
	}
	if _, err := s.store.RetryDueAccountRecoveryTask(ctx, task, s.autoRecovery.Load()); err != nil {
		if errors.Is(err, store.ErrQueueDeferred) && retryStorageRead(s.ctx, err) {
			return
		}
		if errors.Is(err, store.ErrAccountBusy) || errors.Is(err, store.ErrAccountRecoveryNotResumable) || errors.Is(err, store.ErrAccountRecoveryStale) {
			return
		}
		if errors.Is(err, store.ErrAccountRecoveryVersionChanged) {
			s.recordRecoveryFailure(task, task.FailureStage, &recoveryOperationError{Code: "version_changed", RequiresAction: true})
			return
		}
		s.pauseRecovery(task.ID, err)
		return
	}
	s.notify()
}

func (s *sub2RecoveryService) enqueueAutomatic(accountID int64) {
	if !s.configured() || !s.autoRecovery.Load() || s.paused.Load() || s.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	allowed, err := s.automaticRecoveryAllowed(ctx, accountID)
	if err != nil || !allowed {
		return
	}
	if !s.remoteRecoverySuspect(ctx, accountID) {
		return
	}
	if _, _, err := s.enqueue(ctx, accountID); err != nil {
		s.monitorMu.Lock()
		s.monitorState.LastError = "部分账号自动恢复入队失败，请查看检测与恢复详情"
		s.monitorMu.Unlock()
	}
}

func (s *sub2RecoveryService) remoteRecoverySuspect(ctx context.Context, accountID int64) bool {
	binding, err := s.store.GetSub2Import(ctx, s.sub2.destinationKey, accountID)
	if err != nil || binding.State != "imported" {
		return false
	}
	status := s.sub2.sub2AccountStatus(ctx, binding.Sub2AccountID, time.Now().UTC())
	status.Imported = true
	return sub2RecoveryPoolCandidate(status)
}

func (s *sub2RecoveryService) recordRecoveryEnqueueFailure(accountID int64) {
	s.monitorMu.Lock()
	defer s.monitorMu.Unlock()
	s.monitorState.LastError = fmt.Sprintf("账号 %d 的认证失败已确认，但恢复未能入队；请刷新历史后查看账号绑定与恢复详情", accountID)
}

func (s *sub2RecoveryService) queueRecoveryChecks(ctx context.Context, ids []int64, manual bool, singleAttempt ...bool) (store.AccountCheckBatch, error) {
	checker := s.checker
	switch {
	case checker == nil:
		return store.AccountCheckBatch{}, &store.AccountCheckError{Code: "checker_unconfigured", Message: "账号检测服务未配置"}
	case checker.paused.Load():
		return store.AccountCheckBatch{}, &store.AccountCheckError{Code: "checker_paused", Message: "账号检测服务已暂停，请重启服务"}
	case checker.ctx.Err() != nil:
		return store.AccountCheckBatch{}, &store.AccountCheckError{Code: "checker_stopped", Message: "账号检测服务已停止，请重启服务"}
	}
	prefix := "recovery-auto-"
	if manual {
		prefix = "recovery-manual-"
		if len(singleAttempt) > 0 && singleAttempt[0] {
			prefix = "recovery-manual-once-"
		}
	}
	var key [16]byte
	if _, err := rand.Read(key[:]); err != nil {
		return store.AccountCheckBatch{}, err
	}
	input := store.AccountCheckInput{RequestKey: prefix + hex.EncodeToString(key[:]), AccountIDs: ids, Concurrency: 2, ProxyMode: "direct", DestinationKey: s.sub2.destinationKey}
	if checker.proxy != "" {
		if checker.upstreamProxy != "" {
			return store.AccountCheckBatch{}, &store.AccountCheckError{Code: "upstream_proxy_unsupported", Message: "检测暂不支持前置代理"}
		}
		client, err := probe.NewClient(checker.proxy)
		if err != nil {
			return store.AccountCheckBatch{}, &store.AccountCheckError{Code: "invalid_proxy", Message: "检测代理配置无效"}
		}
		client.Close()
		input.ProxyMode, input.Proxy = "default", checker.proxy
	}
	batch, _, err := s.store.CreateAccountCheckBatch(ctx, input)
	if err == nil {
		checker.notify()
	}
	return batch, err
}

func (s *sub2RecoveryService) handleRecoveryCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		recoveryAPIError(w, 405, "method_not_allowed", "请求方法不支持")
		return
	}
	if !s.configured() || s.paused.Load() {
		recoveryAPIError(w, 503, "recovery_unavailable", "Sub2 恢复服务不可用")
		return
	}
	var req sub2RecoveryRequest
	if !decodeRecoveryJSON(w, r, &req) {
		return
	}
	if req.AccountID <= 0 {
		recoveryAPIError(w, 400, "invalid_account_id", "account_id 必须是正整数")
		return
	}
	if req.ManualAttempt && (req.ExpectedTaskID == nil || req.ExpectedRetryCount == nil) {
		recoveryAPIError(w, http.StatusBadRequest, "recovery_snapshot_required", "请刷新账号状态后重试")
		return
	}
	if !s.remoteRecoverySuspect(r.Context(), req.AccountID) {
		recoveryAPIError(w, 422, "not_recoverable", "仅恢复仍在 Sub2 池中的异常账号；禁用、调度已关闭或未知状态请先核对")
		return
	}
	if task, _, err := s.enqueueWithIntent(r.Context(), req.AccountID, req.ManualAttempt, req); err == nil {
		respondJSONStatus(w, 202, map[string]any{"success": true, "task": task})
		return
	} else if !errors.Is(err, errRecoveryNotCandidate) {
		var failure *recoveryOperationError
		code := "recovery_unavailable"
		if errors.As(err, &failure) && failure.RequiresAction {
			code = failure.Code
		}
		recoveryAPIError(w, http.StatusConflict, code, safeRecoveryMessage(err))
		return
	}
	batch, err := s.queueRecoveryChecks(r.Context(), []int64{req.AccountID}, true, req.ManualAttempt)
	if err != nil {
		var safe *store.AccountCheckError
		if errors.As(err, &safe) {
			status := http.StatusConflict
			switch safe.Code {
			case "checker_unconfigured", "checker_paused", "checker_stopped", "upstream_proxy_unsupported", "invalid_proxy":
				status = http.StatusServiceUnavailable
			}
			respondJSONStatus(w, status, map[string]any{"success": false, "code": safe.Code, "message": safe.Message, "active_batch_id": safe.ActiveBatchID})
			return
		}
		recoveryAPIError(w, 503, "checks_unavailable", "检测任务入队失败，请稍后重试")
		return
	}
	respondJSONStatus(w, 202, map[string]any{"success": true, "batch_id": batch.ID})
}

// Older releases stored no retry policy or binding snapshot. Adopt the current
// verified binding; a potentially written credential still needs reconciliation.
func (s *sub2RecoveryService) classifyLegacyRecovery(ctx context.Context, task store.AccountRecoveryTask) {
	account, err := s.store.GetAccountByID(ctx, task.AccountID)
	if err != nil {
		return
	}
	if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(ctx, task.ID)); err != nil {
		s.recordRecoveryFailure(task, store.RecoveryValidating, err)
		return
	}
	binding, err := s.store.GetSub2Import(ctx, s.sub2.destinationKey, task.AccountID)
	if err != nil {
		return
	}
	detail, err := s.checkedTaskDetail(ctx, task, account, binding)
	if err != nil {
		if ctx.Err() == nil {
			s.recordRecoveryFailure(task, store.RecoveryValidating, err)
		}
		return
	}
	if task.ResultCredentialAttemptID > 0 {
		if !recoveryMarkerMatches(detail, task) {
			s.recordRecoveryFailure(task, store.RecoveryCredentialsApplied, &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true})
			return
		}
		s.recordRecoveryFailure(task, store.RecoveryCredentialsApplied, &recoveryOperationError{Code: "interrupted"})
		return
	}
	failure := &recoveryOperationError{Code: "login_failed"}
	switch account.LastErrorCode {
	case "invalid_password", "incorrect_password", "invalid_totp", "invalid_mfa":
		failure.Code, failure.RequiresAction = "login_required", true
	}
	// Legacy identity_mismatch also represented workspace/user-id changes that
	// are now allowed. Retry once under current identity checks; a real email
	// conflict is classified as requiring action by loginAgain.
	if account.Status == "deactivated" || account.Status == "deleted" || account.Status == "deleted_or_deactivated" {
		failure.Code, failure.RequiresAction = "account_unavailable", true
	}
	s.recordRecoveryFailure(task, store.RecoveryLoggingIn, failure)
}
