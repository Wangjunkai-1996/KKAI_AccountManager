package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// A bound account must never silently switch to another route or the AUTH host.
func (s *sub2ImportService) boundAccountLoginProxy(ctx context.Context, account store.Account, binding store.Sub2Import, check func(context.Context, string) (login.ProxyCheckResult, error)) (string, error) {
	if s.vm2.managed(account.ID) {
		x, err := s.vm2Ready(ctx, account, binding)
		if err != nil || !x.running() {
			return "", &recoveryOperationError{Code: "egress_unavailable", RequiresAction: true}
		}
		return s.vm2LoginProxy(ctx, x.Proxy, check)
	}
	if binding.State != "imported" || binding.Sub2AccountID <= 0 || binding.AccountID != account.ID {
		return "", &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	ctx, cancel := context.WithTimeout(withSub2StatusFresh(ctx), 30*time.Second)
	defer cancel()
	var detail map[string]any
	err := s.apiJSON(ctx, http.MethodGet, "/admin/accounts/"+strconv.FormatInt(binding.Sub2AccountID, 10), nil, &detail)
	if err != nil {
		return "", classifyRecoveryError(err)
	}
	if verifySub2RecoveryIdentity(detail, binding.Sub2AccountID, account.ID, account, binding) != nil {
		return "", &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	primary, legacy := boundEgressIDs(detail)
	unavailable := &recoveryOperationError{Code: "egress_unavailable", RequiresAction: true}
	if primary == 0 && legacy == 0 {
		return "", unavailable
	}
	if check == nil {
		return "", &recoveryOperationError{Code: "configuration", RequiresAction: true}
	}
	routes, err := s.egressRoutes(ctx)
	if err != nil {
		return "", err
	}
	var selected sub2EgressRoute
	for _, route := range routes {
		if (primary > 0 && route.ID == primary) || (legacy > 0 && route.ProxyID != nil && *route.ProxyID == legacy) {
			if selected.ID != 0 || (route.Kind != "proxy" && route.Kind != "direct") {
				return "", unavailable
			}
			selected = route
		}
	}
	var expectedIP netip.Addr
	if selected.Kind == "direct" {
		expectedIP, err = netip.ParseAddr(strings.TrimSpace(selected.PublicIP))
		if err != nil || !expectedIP.Is4() || !expectedIP.IsGlobalUnicast() || expectedIP.IsPrivate() {
			return "", unavailable
		}
	}
	route, err := s.resolveEgressRoute(ctx, selected)
	if err != nil {
		return "", err
	}
	result, err := check(ctx, route.ProxyURL)
	if ctx.Err() != nil {
		return "", classifyRecoveryError(ctx.Err())
	}
	if err != nil || !result.Reachable || result.HTTPStatus == http.StatusProxyAuthRequired {
		return "", unavailable
	}
	if selected.Kind == "direct" {
		observed, parseErr := netip.ParseAddr(result.PublicIP)
		if parseErr != nil || result.Mode != "direct" || observed != expectedIP {
			return "", unavailable
		}
	}
	return route.ProxyURL, nil
}

// The two IDs belong to different namespaces. Missing or malformed metadata
// cannot establish which exit is bound, even when AUTH has a saved proxy.
func boundEgressIDs(detail map[string]any) (primary, legacy int64) {
	mode, ok := detail["egress_mode"].(string)
	if _, present := detail["egress_mode"]; present && !ok {
		return 0, 0
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "pool":
		var pool struct {
			RouteIDs       []int64 `json:"route_ids"`
			PrimaryRouteID int64   `json:"primary_route_id"`
		}
		encoded, err := json.Marshal(detail["egress_pool"])
		if err == nil && json.Unmarshal(encoded, &pool) == nil && pool.PrimaryRouteID > 0 && slices.Contains(pool.RouteIDs, pool.PrimaryRouteID) {
			return pool.PrimaryRouteID, 0
		}
	case "", "legacy":
		if id, valid := sub2AccountID(detail["proxy_id"]); valid && detail["egress_pool"] == nil {
			return 0, id
		}
	}
	return 0, 0
}

func (s *sub2RecoveryService) recoveryLoginProxy(ctx context.Context, account store.Account, taskID int64, savedProxy string) (string, error) {
	if s.sub2 == nil || !s.sub2.configured() {
		return savedProxy, nil
	}
	task, err := s.store.GetAccountRecoveryTaskByID(ctx, taskID)
	if err != nil {
		return "", err
	}
	binding, err := s.store.GetSub2Import(ctx, s.sub2.destinationKey, account.ID)
	if err != nil {
		return "", err
	}
	if task.AccountID != account.ID || task.Sub2AccountID != binding.Sub2AccountID || task.DestinationKey != "" && task.DestinationKey != s.sub2.destinationKey {
		return "", &recoveryOperationError{Code: "identity_changed", RequiresAction: true}
	}
	return s.sub2.boundAccountLoginProxy(ctx, account, binding, s.checkLoginProxy)
}

func (s *sub2ImportService) accountLoginProxy(ctx context.Context, account store.Account, options *store.DeliveryOptions, savedProxy string, check func(context.Context, string) (login.ProxyCheckResult, error)) (string, error) {
	if s == nil || !s.configured() {
		return savedProxy, nil
	}
	binding, err := s.store.GetSub2Import(ctx, s.destinationKey, account.ID)
	if s.vm2.managed(account.ID) && (err != nil || binding.State != "imported") {
		return "", errVM2
	}
	if err == nil && binding.State == "imported" {
		return s.boundAccountLoginProxy(ctx, account, binding, check)
	}
	if err != nil && !errors.Is(err, store.ErrSub2ImportNotFound) {
		return "", err
	}
	if options == nil {
		defaults, err := s.loadOptions(ctx, nil)
		if err != nil {
			return "", err
		}
		options = &defaults
	}
	proxy, err := s.resolveLoginEgress(ctx, options)
	if err != nil {
		return "", err
	}
	if proxy != "" {
		return proxy, nil
	}
	// An unbound or remote-missing account may retain a stale historical
	// proxy. Probe it before login; if only that exit is broken, use the
	// server's direct IPv4 path when it is reachable. Explicit Sub2 egress
	// choices have already returned above and never take this fallback.
	return savedLoginProxy(ctx, account.ID, savedProxy, check, false)
}

func savedLoginProxy(ctx context.Context, accountID int64, savedProxy string, check func(context.Context, string) (login.ProxyCheckResult, error), allowStaleProxyAuth bool) (string, error) {
	if allowStaleProxyAuth || (strings.TrimSpace(savedProxy) != "" && check != nil) {
		if login.ValidateLoginProxy(savedProxy) != nil {
			return "", &recoveryOperationError{Code: "egress_unavailable", RequiresAction: true}
		}
		if check == nil {
			return "", &recoveryOperationError{Code: "configuration", RequiresAction: true}
		}
		probeCtx, stop := context.WithTimeout(ctx, 10*time.Second)
		result, probeErr := check(probeCtx, savedProxy)
		probeContextErr := probeCtx.Err()
		stop()
		if ctx.Err() != nil {
			return "", classifyRecoveryError(ctx.Err())
		}
		if probeContextErr == nil && probeErr == nil && result.Reachable && result.HTTPStatus != http.StatusProxyAuthRequired {
			return savedProxy, nil
		}
		if result.HTTPStatus == http.StatusProxyAuthRequired && !allowStaleProxyAuth {
			return "", &recoveryOperationError{Code: "egress_unavailable", RequiresAction: true}
		}
		if strings.EqualFold(strings.TrimSpace(savedProxy), "direct") || allowStaleProxyAuth && result.Mode == "direct" {
			return "", classifyRecoveryError(errors.Join(probeContextErr, probeErr))
		}
		directCtx, directStop := context.WithTimeout(ctx, 10*time.Second)
		direct, directErr := check(directCtx, "direct")
		directContextErr := directCtx.Err()
		directStop()
		if ctx.Err() != nil {
			return "", classifyRecoveryError(ctx.Err())
		}
		if directContextErr == nil && directErr == nil && direct.Reachable {
			log.Printf("AUTH 登录出口回退到本机 IPv4: account_id=%d", accountID)
			return "direct", nil
		}
		return "", classifyRecoveryError(errors.Join(directContextErr, directErr))
	}
	return savedProxy, nil
}

// Personal image authentication must survive removal or failure of an old paid
// Sub2 binding. Reuse the saved AUTH exit and its existing IPv4 fallback.
func (s *sub2ImportService) imageLoginProxy(ctx context.Context, account store.Account, savedProxy string, check func(context.Context, string) (login.ProxyCheckResult, error)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", classifyRecoveryError(err)
	}
	return savedLoginProxy(ctx, account.ID, savedProxy, check, true)
}
