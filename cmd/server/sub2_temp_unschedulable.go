package main

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// A caller must hold the account lease and have just completed its probe.
// readChecked revalidates the caller's binding, credential version and intent.
// Sub2 has no conditional DELETE: the final read/write gap remains non-atomic.
func (s *sub2RecoveryService) clearTempAfterProbe(ctx context.Context, remoteID int64, beforeProbe map[string]any, readChecked func(context.Context) (map[string]any, error)) (map[string]any, error) {
	current, err := readChecked(ctx)
	if err != nil {
		return current, err
	}
	if err := verifySub2RecoveryRuntime(current); err != nil {
		return current, err
	}
	active, err := activeTempUnschedulable(current)
	if err != nil {
		return current, err
	}
	if _, err := tempUnschedulableReason(current); err != nil {
		return current, err
	}
	if !active {
		if !sameProbeModelMapping(beforeProbe, current) {
			return current, &recoveryOperationError{Code: "temp_state_changed"}
		}
		return current, nil
	}
	if !sameTempCleanupState(beforeProbe, current) {
		return current, &recoveryOperationError{Code: "temp_state_changed"}
	}
	deleteErr := s.deleteTempUnschedulable(ctx, remoteID)
	// Even a lost response can have committed. Always attempt a fresh checked
	// read, never replay DELETE, and honor cancellation of the owning service.
	after, err := readChecked(ctx)
	if err != nil {
		return after, err
	}
	if err := verifySub2RecoveryRuntime(after); err != nil {
		return after, err
	}
	if !sameProbeModelMapping(beforeProbe, after) {
		return after, &recoveryOperationError{Code: "temp_state_changed"}
	}
	until, err := schedulingTime(after, "temp_unschedulable_until")
	if err != nil {
		return after, err
	}
	reason, err := tempUnschedulableReason(after)
	if err != nil {
		return after, err
	}
	if deleteErr != nil {
		failure := classifyRecoveryError(deleteErr)
		// Preserve a management-authentication or capability failure even if
		// another actor concurrently cleared the account's fields.
		if failure.RequiresAction || failure.Code == "protocol_error" || until != nil || reason != "" {
			return after, deleteErr
		}
	}
	if until != nil || reason != "" {
		return after, &recoveryOperationError{Code: "temp_cleanup_unconfirmed", RetryAfterSeconds: schedulingRetryAfter(until, time.Now())}
	}
	return after, nil
}

func activeTempUnschedulable(detail map[string]any) (bool, error) {
	until, err := schedulingTime(detail, "temp_unschedulable_until")
	return until != nil && time.Now().Before(*until), err
}

// Explicit null is absent; missing or malformed data is unknown, never clear.
func schedulingTime(detail map[string]any, key string) (*time.Time, error) {
	raw, exists := detail[key]
	if !exists {
		return nil, &recoveryOperationError{Code: "scheduling_unknown"}
	}
	if raw == nil {
		return nil, nil
	}
	if numeric, ok := raw.(float64); ok && (math.IsNaN(numeric) || math.IsInf(numeric, 0)) {
		return nil, &recoveryOperationError{Code: "scheduling_unknown"}
	}
	parsed, valid := remoteStatusTime(raw)
	if !valid {
		return nil, &recoveryOperationError{Code: "scheduling_unknown"}
	}
	return &parsed, nil
}

func tempUnschedulableReason(detail map[string]any) (string, error) {
	raw, exists := detail["temp_unschedulable_reason"]
	if exists && raw == nil {
		return "", nil
	}
	reason, valid := raw.(string)
	if !exists || !valid {
		return "", &recoveryOperationError{Code: "scheduling_unknown"}
	}
	return strings.TrimSpace(reason), nil
}

func sameTempCleanupState(before, after map[string]any) bool {
	beforeTime, beforeErr := schedulingTime(before, "temp_unschedulable_until")
	afterTime, afterErr := schedulingTime(after, "temp_unschedulable_until")
	if beforeErr != nil || afterErr != nil || beforeTime == nil || afterTime == nil || !beforeTime.Equal(*afterTime) {
		return false
	}
	beforeReason, beforeErr := tempUnschedulableReason(before)
	afterReason, afterErr := tempUnschedulableReason(after)
	beforeSchedule, beforeKnown := boolField(before, "schedulable")
	afterSchedule, afterKnown := boolField(after, "schedulable")
	beforeStatus, beforeStatusKnown := before["status"].(string)
	afterStatus, afterStatusKnown := after["status"].(string)
	return beforeErr == nil && afterErr == nil && beforeReason == afterReason &&
		beforeKnown && afterKnown && beforeSchedule == afterSchedule &&
		beforeStatusKnown && afterStatusKnown && beforeStatus == afterStatus && sameProbeModelMapping(before, after)
}

// Probe evidence belongs to its model mapping. Other credential metadata can
// change during the probe and must not invalidate this comparison.
func sameProbeModelMapping(before, after map[string]any) bool {
	beforeCredentials, beforeKnown := before["credentials"].(map[string]any)
	afterCredentials, afterKnown := after["credentials"].(map[string]any)
	return beforeKnown && afterKnown && reflect.DeepEqual(beforeCredentials["model_mapping"], afterCredentials["model_mapping"])
}

func (s *sub2RecoveryService) deleteTempUnschedulable(ctx context.Context, remoteID int64) error {
	if s == nil || s.sub2 == nil || s.sub2.client == nil || remoteID <= 0 {
		return &recoveryOperationError{Code: "configuration", RequiresAction: true}
	}
	// A non-rewindable body prevents net/http from replaying the write on a
	// reused connection. Do not add GetBody or an idempotency header here.
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.sub2.baseURL+"/admin/accounts/"+strconv.FormatInt(remoteID, 10)+"/temp-unschedulable", io.NopCloser(strings.NewReader("{}")))
	if err != nil {
		return &recoveryOperationError{Code: "configuration", RequiresAction: true}
	}
	req.ContentLength = 2
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", s.sub2.adminAPIKey)
	client := *s.sub2.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(req)
	if err != nil {
		return classifyRecoveryError(err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed {
		return &recoveryOperationError{Code: "temp_cleanup_unsupported", HTTPStatus: response.StatusCode, RequiresAction: true}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return recoveryHTTPError(response.StatusCode, recoveryRetryAfter(response.Header.Get("Retry-After")))
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, recoveryProbeLimit+1))
	if err != nil {
		return classifyRecoveryError(err)
	}
	var envelope struct {
		Code *int                       `json:"code"`
		Data map[string]json.RawMessage `json:"data"`
	}
	if len(body) > recoveryProbeLimit || json.Unmarshal(body, &envelope) != nil || envelope.Code == nil || *envelope.Code != 0 || envelope.Data == nil {
		return &recoveryOperationError{Code: "protocol_error", HTTPStatus: response.StatusCode}
	}
	return nil
}

// Only the probe's exact model mapping is resolved here. Wildcard routing and
// unknown schemas are left pending rather than duplicating Sub2's scheduler.
func probeSchedulingModel(detail map[string]any) (string, error) {
	credentials, ok := detail["credentials"].(map[string]any)
	if !ok {
		return "", &recoveryOperationError{Code: "scheduling_unknown"}
	}
	raw, exists := credentials["model_mapping"]
	if !exists || raw == nil {
		return store.AccountCheckModel, nil
	}
	mapping, ok := raw.(map[string]any)
	if !ok {
		return "", &recoveryOperationError{Code: "scheduling_unknown"}
	}
	if rawModel, exists := mapping[store.AccountCheckModel]; exists {
		model, valid := rawModel.(string)
		if valid && strings.TrimSpace(model) != "" {
			return strings.TrimSpace(model), nil
		}
		return "", &recoveryOperationError{Code: "scheduling_unknown"}
	}
	for key, rawModel := range mapping {
		model, valid := rawModel.(string)
		if !valid || strings.TrimSpace(model) == "" || strings.ContainsAny(key, "*?") {
			return "", &recoveryOperationError{Code: "scheduling_unknown"}
		}
	}
	return store.AccountCheckModel, nil
}

func schedulingModelLimits(detail map[string]any) (map[string]time.Time, error) {
	rawExtra, exists := detail["extra"]
	if !exists {
		return nil, &recoveryOperationError{Code: "scheduling_unknown"}
	}
	if rawExtra == nil {
		return nil, nil
	}
	extra, ok := rawExtra.(map[string]any)
	if !ok {
		return nil, &recoveryOperationError{Code: "scheduling_unknown"}
	}
	rawLimits, exists := extra["model_rate_limits"]
	if !exists || rawLimits == nil {
		return nil, nil
	}
	limits, ok := rawLimits.(map[string]any)
	if !ok {
		return nil, &recoveryOperationError{Code: "scheduling_unknown"}
	}
	parsed := make(map[string]time.Time, len(limits))
	for key, rawLimit := range limits {
		limit, valid := rawLimit.(map[string]any)
		if !valid || strings.TrimSpace(key) == "" {
			return nil, &recoveryOperationError{Code: "scheduling_unknown"}
		}
		reset, err := schedulingTime(limit, "rate_limit_reset_at")
		if err != nil || reset == nil {
			return nil, &recoveryOperationError{Code: "scheduling_unknown"}
		}
		parsed[key] = *reset
	}
	return parsed, nil
}

func verifySub2Scheduling(detail map[string]any, requireSchedulable bool) error {
	if err := verifySub2RecoveryRuntime(detail); err != nil {
		return err
	}
	scheduled, known := boolField(detail, "schedulable")
	if !known {
		return &recoveryOperationError{Code: "scheduling_unknown"}
	}
	if requireSchedulable && !scheduled {
		return &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
	}
	now := time.Now()
	var latest *time.Time
	unknown := false
	for _, field := range []string{"temp_unschedulable_until", "rate_limit_reset_at", "overload_until"} {
		until, err := schedulingTime(detail, field)
		if err != nil {
			unknown = true
		} else if until != nil && now.Before(*until) && (latest == nil || until.After(*latest)) {
			latest = until
		}
	}
	if _, err := tempUnschedulableReason(detail); err != nil {
		unknown = true
	}
	autoPause, known := boolField(detail, "auto_pause_on_expired")
	expiry, expiryErr := schedulingTime(detail, "expires_at")
	if !known || expiryErr != nil {
		unknown = true
	} else if autoPause && expiry != nil && !now.Before(*expiry) {
		return &recoveryOperationError{Code: "account_expired", RequiresAction: true}
	}
	limits, limitsErr := schedulingModelLimits(detail)
	if limitsErr != nil {
		unknown = true
	} else {
		for _, until := range limits {
			if !now.Before(until) {
				continue
			}
			model, modelErr := probeSchedulingModel(detail)
			if modelErr != nil {
				unknown = true
			} else if until, exists := limits[model]; exists && now.Before(until) && (latest == nil || until.After(*latest)) {
				latest = &until
			}
			break
		}
	}
	if unknown {
		return &recoveryOperationError{Code: "scheduling_unknown", RetryAfterSeconds: schedulingRetryAfter(latest, now)}
	}
	if latest != nil {
		return &recoveryOperationError{Code: "scheduling_blocked", RetryAfterSeconds: schedulingRetryAfter(latest, now)}
	}
	return nil
}

func schedulingRetryAfter(until *time.Time, now time.Time) int {
	if until == nil || !now.Before(*until) {
		return 0
	}
	seconds := int(math.Ceil(until.Sub(now).Seconds()))
	if seconds > 86400 {
		return 86400
	}
	return seconds
}

func tempCleanupSummary(detail map[string]any) string {
	until, err := schedulingTime(detail, "temp_unschedulable_until")
	reason, reasonErr := tempUnschedulableReason(detail)
	if err != nil || reasonErr != nil {
		return "临时禁调度字段仍待核对"
	}
	now := time.Now()
	if until != nil && now.Before(*until) {
		return "临时禁调度仍在生效"
	}
	limits, err := schedulingModelLimits(detail)
	if err != nil {
		return "临时禁调度字段已核对，模型限制记录仍待核对"
	}
	for _, until := range limits {
		if now.Before(until) {
			return "临时禁调度已解除，部分模型限制仍存在"
		}
	}
	if len(limits) > 0 {
		return "临时禁调度已解除，仅剩已到期的模型限制历史记录"
	}
	if until != nil || reason != "" {
		return "临时禁调度当前未生效，保留历史字段"
	}
	return ""
}
