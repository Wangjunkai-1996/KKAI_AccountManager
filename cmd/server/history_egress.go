package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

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
	if expected == nil || s.vm2.managed(account.ID) {
		return conflict
	}
	binding, err := s.store.GetSub2Import(ctx, s.destinationKey, account.ID)
	if err != nil {
		return err
	}
	if binding.State != "imported" || !binding.CreateAcknowledged || binding.OperationID != expected.OperationID || binding.Sub2AccountID != expected.RemoteID {
		return conflict
	}
	path := "/admin/accounts/" + strconv.FormatInt(binding.Sub2AccountID, 10)
	var detail map[string]any
	if err = s.apiJSON(withSub2StatusFresh(ctx), http.MethodGet, path, nil, &detail); err != nil {
		return conflict
	}
	currentRevision := egressRevision(detail)
	if currentRevision == nil || *currentRevision != revision || verifySub2RecoveryIdentity(detail, binding.Sub2AccountID, account.ID, account, binding) != nil || recoveryAccountDisabled(detail) {
		return conflict
	}
	if scheduled, ok := detail["schedulable"].(bool); !ok || (!scheduled && detail["status"] == "active") {
		return conflict
	}
	fresh, err := s.selectedHistoryProxy(ctx, routeID, check)
	if err != nil || fresh != proxy {
		return conflict
	}
	concurrency, ok := sub2AccountID(detail["concurrency"])
	if pool, valid := detail["egress_pool"].(map[string]any); valid {
		concurrency, ok = sub2AccountID(pool["concurrency_per_egress"])
	}
	if !ok {
		return conflict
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
