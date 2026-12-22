package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// The scope follows the binding through ordinary recovery and its follow-ups.
// Correcting a local eligibility label never bypasses this gate or normal OAuth.
func (s *sub2RecoveryService) inspectionBindingGate(ctx context.Context, b store.Sub2Import) error {
	if s.sub2 != nil && s.sub2.vm2.managed(b.AccountID) {
		return &recoveryOperationError{Code: "inspection_scope_paused"}
	}
	allowed, managed, err := s.store.InspectionBindingActionAllowed(ctx, b)
	if err != nil {
		return err
	}
	if !allowed || managed && (!s.autoRecovery.Load() || s.paused.Load()) {
		return &recoveryOperationError{Code: "inspection_scope_paused"}
	}
	return nil
}

func (s *sub2RecoveryService) processNextInspection() bool {
	if !s.configured() || !s.autoRecovery.Load() || s.paused.Load() {
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	if !s.inspectionDispatchAllowed() {
		return false
	}
	if work, err := s.store.ClaimInspectionPaidRecovery(ctx, s.sub2.destinationKey, time.Now()); err != nil {
		s.stopRecoveryRead(0, err)
		return false
	} else if work != nil {
		s.processInspectionPaidRecovery(ctx, *work)
		return true
	}
	s.monitorMu.Lock()
	instance := s.monitorState.MonitorInstance
	s.monitorMu.Unlock()
	f, err := s.store.ClaimInspectionFinding(ctx, s.sub2.destinationKey, time.Now(), instance)
	if err != nil {
		s.stopRecoveryRead(0, err)
		return false
	}
	if f == nil {
		return false
	}
	settle := func(state, reason string, next *time.Time, owner int64) {
		persist, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if err := s.store.SettleInspectionFinding(persist, *f, state, reason, next, owner); err != nil && !errors.Is(err, store.ErrInspectionStale) {
			s.pauseRecovery(owner, err)
		}
	}
	deferReview := func(reason string, owner int64) {
		at := time.Now().UTC().Add(time.Minute)
		settle("retry_wait", reason, &at, owner)
	}
	// Re-read remote metadata without mutating bindings on 404. Eligibility is
	// accepted only against the same current binding, version and workspace.
	fresh := s.inspectErrorDetail(ctx, f.RemoteID)
	if fresh.Binding == nil || f.Binding == nil || fresh.AccountID != f.AccountID ||
		fresh.SourceVersion != f.SourceVersion || !sameCleanupBinding(*fresh.Binding, *f.Binding) || fresh.TargetWorkspace != f.TargetWorkspace {
		deferReview("observation_changed", 0)
		return true
	}
	if f.Category == "free" || f.Category == "retire" {
		if fresh.Category != f.Category || fresh.Reason != f.ObservationReason {
			deferReview("observation_changed", 0)
			return true
		}
		if err := s.processInspectionCleanup(ctx, *f); err != nil {
			deferReview("retirement_deferred", 0)
			return true
		}
		settle("cleanup_queued", "current_retirement_queued", nil, 0)
		return true
	}
	if fresh.Category != "plus" && fresh.Category != "normal" {
		deferReview("observation_changed", 0)
		return true
	}
	if err := s.inspectionBindingGate(ctx, *fresh.Binding); err != nil {
		deferReview("scope_paused", 0)
		return true
	}
	if failure, err := s.loginAutomationFailure(ctx, f.AccountID); err != nil || failure != nil {
		if err != nil {
			deferReview("account_read_failed", 0)
		} else {
			settle("requires_action", failure.Code, nil, 0)
		}
		return true
	}
	scope, err := s.store.GetInspectionScope(ctx, f.Destination)
	if err != nil {
		deferReview("scope_read_failed", 0)
		return true
	}
	if scope.Mode == "auto" && fresh.Category == "plus" {
		if _, err := s.store.CreateInspectionPlanConfirmation(ctx, *f); err != nil {
			deferReview("purpose_confirmation_deferred", 0)
			return true
		}
		item, err := s.store.InspectionPlanConfirmationItem(ctx, *f)
		if err != nil || item == nil {
			deferReview("purpose_confirmation_read_failed", 0)
			return true
		}
		if item.State == store.PlanRequiresAction || item.State == store.PlanFailed || item.State == store.PlanSkipped || item.State == store.PlanCanceled {
			reason := "purpose_confirmation_stopped"
			if item.ReasonCode != nil {
				reason = *item.ReasonCode
			}
			settle("requires_action", reason, nil, 0)
		} else {
			deferReview("purpose_confirmation_pending", 0)
		}
		return true
	}
	if err := s.store.ApproveInspectionEligibility(ctx, *f); err != nil {
		deferReview("eligibility_changed", 0)
		return true
	}
	if !s.autoRecovery.Load() {
		deferReview("scope_paused", 0)
		return true
	}
	if _, err := s.validateCandidate(ctx, f.AccountID); errors.Is(err, errRecoveryNotCandidate) {
		if _, err := s.queueRecoveryChecks(ctx, []int64{f.AccountID}, false); err != nil {
			deferReview("check_deferred", 0)
		} else {
			deferReview("check_queued", 0)
		}
		return true
	} else if err != nil {
		deferReview("check_read_failed", 0)
		return true
	}
	task, _, err := s.enqueue(ctx, f.AccountID)
	if err != nil {
		failure := classifyRecoveryError(err)
		if failure.RequiresAction {
			settle("requires_action", failure.Code, nil, task.ID)
		} else {
			deferReview("recovery_deferred", task.ID)
		}
		return true
	}
	settle("queued", "normal_recovery_queued", nil, task.ID)
	return true
}

func (s *sub2RecoveryService) processInspectionPaidRecovery(ctx context.Context, work store.InspectionPaidRecovery) {
	f := work.Finding
	deferWork := func(err error) {
		failure := classifyRecoveryError(err)
		state, reason := "retry_wait", failure.Code
		next := time.Now().UTC().Add(recoveryRetryDelay(failure, f.RetryCount))
		var retry *time.Time = &next
		if failure.RequiresAction {
			state, retry = "requires_action", nil
		}
		persist, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.store.SettleInspectionFinding(persist, f, state, reason, retry, 0); err != nil && !errors.Is(err, store.ErrInspectionStale) {
			s.pauseRecovery(0, err)
		}
	}
	lease, err := s.store.AcquireAccountRecovery(ctx, f.AccountID)
	if err != nil {
		deferWork(err)
		return
	}
	defer lease.Release()
	account, err := s.store.GetAccountByID(ctx, f.AccountID)
	if err != nil {
		deferWork(err)
		return
	}
	binding, err := s.store.GetSub2Import(ctx, f.Destination, f.AccountID)
	if err != nil {
		deferWork(err)
		return
	}
	if f.Binding == nil || !sameCleanupBinding(binding, *f.Binding) || account.CredentialVersion != work.Version || account.ChatGPTAccountID != f.TargetWorkspace {
		deferWork(store.ErrInspectionStale)
		return
	}
	if err = s.inspectionBindingGate(ctx, binding); err != nil {
		deferWork(err)
		return
	}
	var detail map[string]any
	if err = s.sub2.apiJSON(ctx, http.MethodGet, "/admin/accounts/"+strconv.FormatInt(f.RemoteID, 10), nil, &detail); err != nil {
		deferWork(err)
		return
	}
	if err = verifyBoundRecoveryIdentity(detail, account, binding); err != nil {
		deferWork(err)
		return
	}
	credentials, _ := detail["credentials"].(map[string]any)
	if credentials["chatgpt_account_id"] != f.TargetWorkspace || !boundImportMarkerMatches(detail, binding) {
		deferWork(store.ErrRecoveryBindingChanged)
		return
	}
	status, _ := detail["status"].(string)
	if strings.EqualFold(strings.TrimSpace(status), "active") {
		if scheduled, known := boolField(detail, "schedulable"); known && scheduled {
			deferWork(&recoveryOperationError{Code: "remote_recovered"})
			return
		}
	}
	if !strings.EqualFold(strings.TrimSpace(status), "error") || recoveryAccountDisabled(detail) {
		deferWork(&recoveryOperationError{Code: "manual_pause", RequiresAction: true})
		return
	}
	if _, known := boolField(detail, "schedulable"); !known {
		deferWork(&recoveryOperationError{Code: "protocol_error"})
		return
	}
	operation, ok := observedImportOperation(detail, account.ID)
	if !ok {
		deferWork(store.ErrRecoveryBindingChanged)
		return
	}
	binding.ObservedRemoteOperation = &operation
	// Sub2 automatically disables scheduling after an upstream auth error.
	// The original recovery executor rechecks any later operator pause.
	if _, err = s.store.CreateInspectionPaidRecovery(ctx, work, binding); err != nil {
		deferWork(err)
		return
	}
	s.notify()
}

// A purpose confirmation does not authorize replacing credentials after the
// original remote error has already cleared. This also fences a queued task
// after a restart; a dispatched write must instead keep its receipt readback.
func (s *sub2RecoveryService) stopInspectionPaidRecoveryOnHealthy(ctx context.Context, task store.AccountRecoveryTask, detail map[string]any) bool {
	status, _ := detail["status"].(string)
	if task.BindingSnapshot == nil || task.BindingSnapshot.InspectionPlanItemID == 0 || task.ApplyDispatchedVersion > 0 || !strings.EqualFold(strings.TrimSpace(status), "active") {
		return false
	}
	scheduled, known := boolField(detail, "schedulable")
	if !known {
		s.recordRecoveryFailure(task, store.RecoveryValidating, &recoveryOperationError{Code: "protocol_error"})
		return true
	}
	if !scheduled {
		s.recordRecoveryFailure(task, store.RecoveryValidating, &recoveryOperationError{Code: "manual_pause", RequiresAction: true})
		return true
	}
	if _, err := s.store.RecordAccountRecoveryFailure(ctx, task.ID, store.RecoveryFailure{
		State: store.RecoveryCanceled, Stage: store.RecoveryValidating, Code: "remote_recovered", Message: "原 Sub2 异常已消失，取消未派发的凭据更新",
	}); err != nil {
		s.pauseRecovery(task.ID, err)
	}
	return true
}

type inspectionCounts struct {
	Total                int   `json:"total"`
	Errors               int   `json:"errors"`
	Classified           int   `json:"classified"`
	Unverified           int   `json:"unverified"`
	Pending              int   `json:"pending"`
	Running              int   `json:"running"`
	RetryWait            int   `json:"retry_wait"`
	Interaction          int   `json:"interaction"`
	Blocked              int   `json:"blocked"`
	Terminal             int   `json:"terminal"`
	Verified             int   `json:"verified"`
	Cleaning             int   `json:"cleaning"`
	Cleaned              int   `json:"cleaned"`
	ImageSupplied        int   `json:"image_supplied"`
	ImageAttention       int   `json:"image_attention"`
	OldestPendingSeconds int64 `json:"oldest_pending_seconds"`
}

type inspectionReport struct {
	Destination      string                `json:"destination"`
	AttemptSeq       int64                 `json:"attempt_seq"`
	CompleteSeq      int64                 `json:"complete_seq"`
	Complete         bool                  `json:"complete"`
	UnresolvedWrites *int                  `json:"unresolved_writes"`
	LastCompleteAt   *time.Time            `json:"last_complete_at"`
	Counts           *inspectionCounts     `json:"counts"`
	Alerts           []string              `json:"alerts"`
	Scope            store.InspectionScope `json:"scope"`
}

type inspectionRow struct {
	RemoteID            int64      `json:"remote_id"`
	AccountID           int64      `json:"account_id"`
	Generation          int64      `json:"generation"`
	Category            string     `json:"category"`
	State               string     `json:"state"`
	Reason              string     `json:"reason"`
	LastSeenAt          time.Time  `json:"last_seen_at"`
	OwnerTaskID         int64      `json:"owner_task_id"`
	NextRetryAt         *time.Time `json:"next_retry_at"`
	Current             bool       `json:"current"`
	CleanupState        string     `json:"cleanup_state,omitempty"`
	CleanupReason       string     `json:"cleanup_reason,omitempty"`
	ImageState          string     `json:"image_state,omitempty"`
	ImageReason         string     `json:"image_reason,omitempty"`
	ConfirmationBatchID string     `json:"confirmation_batch_id,omitempty"`
	ConfirmationItemID  int64      `json:"confirmation_item_id,omitempty"`
}

func (s *sub2RecoveryService) inspectionSnapshot(ctx context.Context) (store.InspectionInventory, bool, error) {
	v, err := s.store.LastInspectionInventory(ctx, s.sub2.destinationKey)
	s.monitorMu.Lock()
	instance := s.monitorState.MonitorInstance
	s.monitorMu.Unlock()
	complete := err == nil && !s.inspectionStorageFailed.Load() && v.Complete && v.Instance == instance && v.LastCompleteInstance == instance &&
		v.AttemptSeq == v.CompleteSeq && time.Since(v.ObservedAt) < 3*sub2MonitorInterval
	return v, complete, err
}

func (s *sub2RecoveryService) inspectionRows(ctx context.Context, findings []store.InspectionFinding) []inspectionRow {
	rows := make([]inspectionRow, 0, len(findings))
	for _, f := range findings {
		r := inspectionRow{RemoteID: f.RemoteID, AccountID: f.AccountID, Generation: f.Generation, Category: f.Category,
			State: f.State, Reason: f.Reason, LastSeenAt: f.LastSeen, OwnerTaskID: f.OwnerTaskID, NextRetryAt: f.NextRetryAt,
			Current: f.Current, CleanupState: f.CleanupState, CleanupReason: f.CleanupReason, ImageState: f.ImageState, ImageReason: f.ImageReason}
		if f.State != "unverified" && f.TaskState != "" {
			r.State = f.TaskState
		}
		if f.Category == "free" || f.Category == "retire" {
			r.Reason = f.ObservationReason
			switch r.CleanupState {
			case "completed":
				r.State = "cleaned"
			case "pending", "pause_dispatched", "delete_dispatched":
				if r.State != "unverified" {
					r.State = "cleanup_pending"
				}
			case "canceled", "review_required":
				r.State = r.CleanupState
			}
			if r.CleanupState == "" && r.State != "unverified" {
				r.CleanupState = "awaiting_intent"
				if f.TaskState == "retry_wait" {
					r.CleanupReason = f.Reason
				}
			}
		}
		if f.Category == "plus" && f.State == "unverified" {
			r.Reason = f.ObservationReason
		}
		if f.Category == "plus" && f.OwnerTaskID == 0 {
			item, err := s.store.InspectionPlanConfirmationItem(ctx, f)
			if item != nil {
				r.ConfirmationItemID, r.ConfirmationBatchID = item.ID, item.InspectionBatchID
			}
			if f.State == "unverified" {
				// A confirmation receipt never replaces newer unknown evidence.
			} else if err != nil {
				r.State, r.Reason = "unverified", "purpose_confirmation_read_failed"
			} else if item != nil {
				r.ConfirmationItemID, r.State, r.Reason, r.NextRetryAt = item.ID, item.State, "purpose_confirmation_pending", item.NextRetryAt
				if item.ReasonCode != nil {
					r.Reason = *item.ReasonCode
				}
				if item.State == store.PlanCompleted {
					r.State, r.Reason = "observed", "purpose_confirmed"
				}
				if item.State == store.PlanFailed || item.State == store.PlanSkipped || item.State == store.PlanCanceled {
					r.State = "requires_action"
				}
			}
		}
		if f.OperationState == "unknown" || f.OperationState == "dispatched" {
			r.State, r.Reason = "write_unknown", "write_receipt_pending"
		} else if f.OwnerTaskID > 0 && r.State != "unverified" {
			task, err := s.store.GetAccountRecoveryTaskByIDForDestination(ctx, f.OwnerTaskID, s.sub2.destinationKey)
			if err != nil {
				r.State, r.Reason = "unverified", "task_read_failed"
			} else {
				r.NextRetryAt = task.NextRetryAt
				switch task.State {
				case store.RecoveryCompleted:
					r.State, r.Reason = "verification_pending", "delayed_verification_pending"
					if f.RecoveryVerified {
						r.State, r.Reason = "verified", "delayed_verification_passed"
					}
				case store.RecoveryUnknown:
					r.State, r.Reason = "write_unknown", "recovery_result_unknown"
				case store.RecoveryCanceled:
					r.State, r.Reason = "requires_action", "recovery_canceled"
				case store.RecoveryFailed:
					r.State, r.Reason = "retry_wait", task.ErrorCode
					if task.RequiresAction {
						r.State = "requires_action"
					}
				case store.RecoveryQueued:
					r.State = "queued"
				default:
					r.State = "running"
				}
			}
		}
		rows = append(rows, r)
	}
	return rows
}

func (s *sub2RecoveryService) inspectionSummary() inspectionReport {
	out := inspectionReport{Alerts: []string{}, Scope: store.InspectionScope{Mode: "observe"}}
	if !s.configured() {
		out.Alerts = append(out.Alerts, "巡检未配置")
		return out
	}
	out.Destination = s.sub2.destinationKey
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer cancel()
	scope, err := s.store.GetInspectionScope(ctx, out.Destination)
	if err != nil {
		out.Alerts = append(out.Alerts, "执行范围读取失败")
		return out
	}
	out.Scope = scope
	v, complete, err := s.inspectionSnapshot(ctx)
	if err != nil {
		out.Alerts = append(out.Alerts, "尚无完整远端盘点")
		return out
	}
	out.AttemptSeq, out.CompleteSeq, out.LastCompleteAt, out.Complete = v.AttemptSeq, v.CompleteSeq, v.LastCompleteAt, complete
	unresolved := len(v.UnresolvedWrites)
	out.UnresolvedWrites = &unresolved
	if unresolved > 0 {
		out.Alerts = append(out.Alerts, "仍有写回结果未确认，已保留原代次并禁止重复写入")
	}
	if !complete {
		out.Alerts = append(out.Alerts, "最近盘点未完成、已过期或来自旧实例，数量未知")
		return out
	}
	counts := &inspectionCounts{Total: len(v.RemoteIDs), Errors: len(v.ErrorIDs)}
	for _, f := range v.RecoveryHistory {
		if f.RecoveryVerified {
			counts.Verified++
		}
	}
	inspectionDispositionCounts(counts, v)
	rows := s.inspectionRows(ctx, v.Findings)
	for i, row := range rows {
		if v.Findings[i].State == "unverified" || row.State == "unverified" {
			counts.Unverified++
		} else {
			counts.Classified++
		}
		switch row.State {
		case "pending", "queued", "observed":
			counts.Pending++
		case "running":
			counts.Running++
		case "retry_wait", "verification_pending":
			counts.RetryWait++
		case "requires_action":
			counts.Interaction++
		case "capability_unavailable", "write_unknown", "review_required":
			counts.Blocked++
		case "terminal":
			counts.Terminal++
		}
		if row.State == "pending" || row.State == "queued" || row.State == "retry_wait" {
			counts.OldestPendingSeconds = max(counts.OldestPendingSeconds, int64(time.Since(v.Findings[i].FirstSeen).Seconds()))
		}
	}
	if counts.Errors != counts.Classified+counts.Unverified {
		out.Complete = false
		out.Alerts = append(out.Alerts, "盘点与处置记录不一致")
		return out
	}
	out.Counts = counts
	if counts.Unverified > 0 {
		out.Alerts = append(out.Alerts, "部分远端异常待核实，已保留逐账号记录")
	}
	if counts.OldestPendingSeconds > 120 {
		out.Alerts = append(out.Alerts, "部分异常等待超过两个巡检周期，请查看逐账号原因")
	}
	return out
}

func inspectionDispositionCounts(counts *inspectionCounts, v store.InspectionInventory) {
	type target struct {
		remote, binding int64
		operation       string
	}
	cleanup := map[target]string{}
	image := map[int64]store.InspectionFinding{}
	// Newer findings override older intents for the same binding. Count the
	// image account once even if more than one historical Sub2 ID refers to it.
	for _, group := range [][]store.InspectionFinding{v.RetirementHistory, v.Findings} {
		for _, f := range group {
			if f.Binding == nil || f.Category != "retire" && f.Category != "free" {
				continue
			}
			key := target{f.RemoteID, f.Binding.ID, f.Binding.OperationID}
			if f.CleanupState != "" || cleanup[key] == "" {
				cleanup[key] = f.CleanupState
			}
			// Account retirement supersedes historical Free supply, including
			// findings for another Sub2 ID encountered later in the list.
			if previous, ok := image[f.AccountID]; !ok || f.ID >= previous.ID {
				image[f.AccountID] = f
			}
		}
	}
	for _, state := range cleanup {
		switch state {
		case "completed":
			counts.Cleaned++
		case "pending", "pause_dispatched", "delete_dispatched":
			counts.Cleaning++
		}
	}
	for _, f := range image {
		if f.Category != "free" || f.ImageState == "" {
			continue
		}
		state := f.ImageState
		if state == "ready" || state == "quota_wait" {
			counts.ImageSupplied++
		} else {
			counts.ImageAttention++
		}
	}
}

func (s *sub2RecoveryService) handleInspection(w http.ResponseWriter, r *http.Request, scopeAction bool) {
	if !s.configured() {
		recoveryAPIError(w, http.StatusServiceUnavailable, "inspection_unavailable", "巡检服务未配置")
		return
	}
	if scopeAction {
		if r.Method != http.MethodPut {
			recoveryAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "请求方法不支持")
			return
		}
		var req struct {
			Destination string `json:"destination"`
			store.InspectionScope
		}
		if !decodeRecoveryJSON(w, r, &req) {
			return
		}
		if req.Destination != s.sub2.destinationKey {
			recoveryAPIError(w, http.StatusConflict, "destination_changed", "目标实例已变化，请刷新")
			return
		}
		if req.Mode != "observe" {
			_, complete, err := s.inspectionSnapshot(r.Context())
			if err != nil || !complete {
				recoveryAPIError(w, http.StatusConflict, "inventory_unconfirmed", "等待当前实例完成新一轮远端盘点后再启用处置范围")
				return
			}
		}
		if err := s.store.SetInspectionScope(r.Context(), req.Destination, req.InspectionScope); err != nil {
			recoveryAPIError(w, http.StatusConflict, "scope_rejected", "执行范围或当前范围切换条件无效")
			return
		}
		s.notify()
		respondJSON(w, map[string]any{"success": true, "scope": req.InspectionScope})
		return
	}
	if r.Method != http.MethodGet {
		recoveryAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "请求方法不支持")
		return
	}
	v, complete, err := s.inspectionSnapshot(r.Context())
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		recoveryAPIError(w, http.StatusServiceUnavailable, "inspection_read_failed", "巡检记录暂不可读")
		return
	}
	if r.URL.Query().Get("view") == "manifest" {
		findingIDs := make([]int64, 0, len(v.Findings))
		for _, f := range v.Findings {
			findingIDs = append(findingIDs, f.RemoteID)
		}
		if v.RemoteIDs == nil {
			v.RemoteIDs = []int64{}
		}
		if v.ErrorIDs == nil {
			v.ErrorIDs = []int64{}
		}
		respondJSON(w, map[string]any{"destination": s.sub2.destinationKey, "attempt_seq": v.AttemptSeq, "complete_seq": v.CompleteSeq,
			"complete": complete, "remote_ids": v.RemoteIDs, "error_ids": v.ErrorIDs, "finding_ids": findingIDs})
		return
	}
	page, size := 1, 50
	for key, dst := range map[string]*int{"page": &page, "page_size": &size} {
		if raw := r.URL.Query().Get(key); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 1 || n > 1000000 {
				recoveryAPIError(w, http.StatusBadRequest, "invalid_page", "分页参数无效")
				return
			}
			*dst = n
		}
	}
	if size > 100 {
		recoveryAPIError(w, http.StatusBadRequest, "invalid_page", "每页最多 100 条")
		return
	}
	findings := v.Findings
	seen := make(map[int64]bool, len(findings))
	for _, f := range findings {
		seen[f.ID] = true
	}
	for _, group := range [][]store.InspectionFinding{v.RetirementHistory, v.RecoveryHistory, v.UnresolvedWrites} {
		for _, f := range group {
			if !seen[f.ID] {
				findings = append(findings, f)
				seen[f.ID] = true
			}
		}
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].RemoteID == findings[j].RemoteID {
			return findings[i].Generation > findings[j].Generation
		}
		return findings[i].RemoteID < findings[j].RemoteID
	})
	start := min((page-1)*size, len(findings))
	rows := s.inspectionRows(r.Context(), findings[start:min(start+size, len(findings))])
	respondJSON(w, map[string]any{"destination": s.sub2.destinationKey, "attempt_seq": v.AttemptSeq, "complete_seq": v.CompleteSeq, "complete": complete, "rows": rows, "total": len(findings)})
}
