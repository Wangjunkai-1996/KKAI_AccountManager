package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// This error proves the account update was never dispatched. Keep it distinct
// from an uncertain PUT so the batch can finish without a readback review.
type historyEgressPreflightError struct{ Code string }

var historyEgressPreflightReasons = map[string]string{
	"egress_binding_changed":      "原 Sub2 绑定已变化",
	"egress_managed":              "账号出口由 VM2 管理",
	"egress_status_unavailable":   "暂时无法读取 Sub2 账号状态",
	"egress_revision_unavailable": "Sub2 未返回有效的出口版本",
	"egress_revision_changed":     "Sub2 出口版本在准备期间发生变化",
	"egress_identity_changed":     "Sub2 账号身份与原绑定不一致",
	"egress_account_disabled":     "Sub2 账号已禁用或状态不支持重登",
	"egress_schedule_unknown":     "Sub2 未返回有效的调度状态",
	"egress_account_paused":       "Sub2 账号已暂停，暂停来源尚未确认",
	"egress_proxy_unavailable":    "所选出口暂不可用或连接检查未通过",
	"egress_proxy_changed":        "所选出口的代理配置在准备期间发生变化",
	"egress_concurrency_invalid":  "Sub2 出口并发配置无效",
}

func (e *historyEgressPreflightError) Error() string {
	return historyEgressPreflightReasons[e.Code] + "，未发送出口变更，未开始登录"
}

func egressRevision(detail map[string]any) *int64 {
	raw, err := json.Marshal(detail["egress_revision"])
	var revision int64
	if err != nil || json.Unmarshal(raw, &revision) != nil || string(raw) == "null" || revision < 0 {
		return nil
	}
	return &revision
}

func (s *sub2ImportService) selectedHistoryProxy(ctx context.Context, id int64, check func(context.Context, string) (login.ProxyCheckResult, error)) (string, error) {
	routes, err := s.egressRoutes(ctx)
	if err != nil {
		return "", err
	}
	for _, route := range routes {
		if route.ID != id {
			continue
		}
		// AUTH direct and Sub2 direct may be on different machines.
		if route.Kind != "proxy" || check == nil {
			break
		}
		resolved, err := s.resolveEgressRoute(ctx, route)
		if err != nil {
			return "", err
		}
		result, err := check(ctx, resolved.ProxyURL)
		if err == nil && ctx.Err() == nil && result.Reachable && result.HTTPStatus != http.StatusProxyAuthRequired {
			return resolved.ProxyURL, nil
		}
		break
	}
	return "", &recoveryOperationError{Code: "egress_unavailable", RequiresAction: true}
}

// Called inside BeginAttempt's account lease. A selected exit is a persistent
// configuration change; failure never silently restores an outdated binding.
func (s *sub2ImportService) changeHistoryEgress(ctx context.Context, account store.Account, expected *store.HistoryBindingExpectation, routeID, revision int64, proxy string, check func(context.Context, string) (login.ProxyCheckResult, error)) error {
	conflict := &recoveryOperationError{Code: "egress_change_unconfirmed", RequiresAction: true}
	if expected == nil {
		return &historyEgressPreflightError{Code: "egress_binding_changed"}
	}
	if s.vm2.managed(account.ID) {
		return &historyEgressPreflightError{Code: "egress_managed"}
	}
	binding, err := s.store.GetSub2Import(ctx, s.destinationKey, account.ID)
	if err != nil {
		return err
	}
	if binding.State != "imported" || !binding.CreateAcknowledged || binding.OperationID != expected.OperationID || binding.Sub2AccountID != expected.RemoteID {
		return &historyEgressPreflightError{Code: "egress_binding_changed"}
	}
	path := "/admin/accounts/" + strconv.FormatInt(binding.Sub2AccountID, 10)
	var detail map[string]any
	if err = s.apiJSON(withSub2StatusFresh(ctx), http.MethodGet, path, nil, &detail); err != nil {
		return &historyEgressPreflightError{Code: "egress_status_unavailable"}
	}
	currentRevision := egressRevision(detail)
	if currentRevision == nil {
		return &historyEgressPreflightError{Code: "egress_revision_unavailable"}
	}
	if *currentRevision != revision {
		return &historyEgressPreflightError{Code: "egress_revision_changed"}
	}
	if verifySub2RecoveryIdentity(detail, binding.Sub2AccountID, account.ID, account, binding) != nil {
		return &historyEgressPreflightError{Code: "egress_identity_changed"}
	}
	if recoveryAccountDisabled(detail) {
		return &historyEgressPreflightError{Code: "egress_account_disabled"}
	}
	scheduled, known := detail["schedulable"].(bool)
	if !known {
		return &historyEgressPreflightError{Code: "egress_schedule_unknown"}
	}
	if !scheduled && detail["status"] == "active" {
		return &historyEgressPreflightError{Code: "egress_account_paused"}
	}
	fresh, err := s.selectedHistoryProxy(ctx, routeID, check)
	if err != nil {
		return &historyEgressPreflightError{Code: "egress_proxy_unavailable"}
	}
	if fresh != proxy {
		return &historyEgressPreflightError{Code: "egress_proxy_changed"}
	}
	concurrency, ok := sub2AccountID(detail["concurrency"])
	if pool, valid := detail["egress_pool"].(map[string]any); valid {
		concurrency, ok = sub2AccountID(pool["concurrency_per_egress"])
	}
	if !ok {
		return &historyEgressPreflightError{Code: "egress_concurrency_invalid"}
	}
	var pool struct {
		IDs         []int64 `json:"route_ids"`
		Concurrency int64   `json:"concurrency_per_egress"`
	}
	raw, _ := json.Marshal(detail["egress_pool"])
	primary, _ := boundEgressIDs(detail)
	if detail["egress_mode"] == "pool" && json.Unmarshal(raw, &pool) == nil &&
		len(pool.IDs) == 1 && pool.IDs[0] == routeID && primary == routeID {
		// Sub2 does not advance the revision for an unchanged configuration.
		return nil
	}
	body := map[string]any{"egress_mode": "pool", "egress_pool": map[string]any{
		"revision": revision, "route_ids": []int64{routeID}, "primary_route_id": routeID, "concurrency_per_egress": concurrency,
	}}
	writer := sub2RecoveryService{sub2: s}
	if err = writer.sub2JSONBody(ctx, http.MethodPut, path, body, nil); err != nil {
		return conflict
	}
	// Read back even after an acknowledged write. Never retry an uncertain PUT.
	detail = nil
	if err = s.apiJSON(withSub2StatusFresh(ctx), http.MethodGet, path, nil, &detail); err != nil {
		return conflict
	}
	primary, _ = boundEgressIDs(detail)
	pool.IDs, pool.Concurrency = nil, 0
	raw, _ = json.Marshal(detail["egress_pool"])
	updatedRevision := egressRevision(detail)
	if updatedRevision == nil || *updatedRevision <= revision || json.Unmarshal(raw, &pool) != nil || pool.Concurrency != concurrency || len(pool.IDs) != 1 || pool.IDs[0] != routeID || primary != routeID ||
		verifySub2RecoveryIdentity(detail, binding.Sub2AccountID, account.ID, account, binding) != nil {
		return conflict
	}
	fresh, err = s.selectedHistoryProxy(ctx, routeID, check)
	if err != nil || fresh != proxy {
		return conflict
	}
	return nil
}
