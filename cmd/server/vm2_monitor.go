package main

import (
	"context"
	"log"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func (s *sub2RecoveryService) monitorVM2() {
	defer s.wg.Done()
	// A separate worker keeps a slow panel from delaying the Sub2 scan.
	backoff := map[int64]time.Time{}
	for {
		if !s.paused.Load() {
			ctx, cancel := context.WithTimeout(s.ctx, 55*time.Second)
			s.scanVM2(ctx, backoff)
			cancel()
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func (s *sub2RecoveryService) vm2Automatic(ctx context.Context) bool {
	if !s.configured() || s.paused.Load() || !s.autoRecovery.Load() || !s.sub2.vm2.enabled() {
		return false
	}
	scope, err := s.store.GetInspectionScope(ctx, s.sub2.destinationKey)
	return err == nil && scope.Mode == "auto"
}

func (s *sub2RecoveryService) scanVM2(ctx context.Context, backoff map[int64]time.Time) {
	v := s.sub2.vm2
	var list struct{ Items []vm2Slot }
	if v.call(ctx, "vms", nil, &list) != nil || len(list.Items) == 0 {
		log.Print("vm2 巡检未能读取槽位")
		v.mu.Lock()
		v.observations = nil
		v.mu.Unlock()
		return
	}
	slots := map[string]vm2Slot{}
	for _, x := range list.Items {
		if _, seen := slots[x.ID]; seen {
			return
		}
		slots[x.ID] = x
	}
	auto := s.vm2Automatic(ctx)
	observed := map[int64]sub2AccountStatus{}
	for id, t := range v.Targets {
		x := slots[t.Slot]
		a, err := s.store.GetAccountByID(ctx, id)
		b, bindErr := s.store.GetSub2Import(ctx, s.sub2.destinationKey, id)
		state := "mismatch"
		if err == nil && bindErr == nil && v.matches(x, a, b) {
			state = x.state()
			if auto && (state == "proxy" || state == "credential" || state == "expired") && !time.Now().Before(backoff[id]) {
				if s.restoreVM2(ctx, id, state) {
					backoff[id] = time.Now().Add(15 * time.Minute)
					state = "verifying"
				}
			}
		}
		observed[id] = vm2Status(t, x, state)
	}
	v.mu.Lock()
	v.observations = observed
	v.mu.Unlock()
}

// Only the slot owner refreshes OAuth. Never use the archived Sub2 refresh token.
// A revoked grant, a provider challenge or an operator pause requires human review.
func (s *sub2RecoveryService) restoreVM2(ctx context.Context, id int64, state string) bool {
	lease, err := s.store.AcquireAccountRecovery(ctx, id)
	if err != nil {
		return false
	}
	defer lease.Release()
	allowed, err := s.automaticRecoveryAllowed(ctx, id)
	if err != nil || !allowed || !s.vm2Automatic(ctx) {
		return false
	}
	a, err := s.store.GetAccountByID(ctx, id)
	if err != nil {
		return false
	}
	b, err := s.store.GetSub2Import(ctx, s.sub2.destinationKey, id)
	if err != nil {
		return false
	}
	x, err := s.sub2.vm2Ready(ctx, a, b)
	if err != nil || a.Status != "active" || x.state() != state || x.Inflight != 0 || (!x.running() && !x.proxyHold()) || x.blocked() {
		return false
	}
	v := s.sub2.vm2
	switch state {
	case "expired":
		return s.renewExpiredVM2(ctx, x, a, b)
	case "proxy":
		return s.failoverVM2(ctx, x, a, b)
	case "credential":
		if !x.HasRefresh || !x.routed() || x.limited() || !s.vm2Automatic(ctx) {
			return false
		}
		err = v.call(ctx, "vms/"+x.ID+"/oauth/refresh", struct{}{}, nil)
		after, readErr := s.sub2.vm2Detail(ctx, a, b)
		confirmed := err == nil && readErr == nil && after.ProxyID == x.ProxyID && after.HasToken && after.HasRefresh && after.Expires > time.Now().UnixMilli() && !after.blocked() && after.running()
		log.Printf("vm2 OAuth 刷新 slot=%s confirmed=%t", x.ID, confirmed)
		return true
	}
	return false
}

func (p vm2Proxy) fresh() bool {
	return !p.At.IsZero() && time.Since(p.At) >= 0 && time.Since(p.At) < 15*time.Minute
}

func (v *vm2Pool) replacement(ctx context.Context, x vm2Slot) (vm2Proxy, bool) {
	var data struct{ Proxies []vm2Proxy }
	if v.call(ctx, "proxies", nil, &data) != nil {
		return vm2Proxy{}, false
	}
	var best vm2Proxy
	failed := false
	for _, p := range data.Proxies {
		if !v.proxyKnown(p) {
			continue
		}
		if p.ID == x.ProxyID {
			// Disabled exits no longer receive probes. A matching VM hold and
			// the pool's disabled/dead verdict are sufficient even with zero failures.
			failed = p.Status == "dead" && (p.fresh() && p.Failures >= 3 || x.proxyHold() && !x.Proxy.Enabled && !p.Enabled)
		} else if p.fresh() && p.Enabled && p.Status == "ok" && p.Failures == 0 && p.Bound < p.Limit && (best.ID == "" || p.Bound < best.Bound) {
			best = p
		}
	}
	return best, failed && best.ID != ""
}

// The synchronized proxy label is only a lookup key. Verify the endpoint and
// live reachability too. No machine-wide or direct fallback for vm2.
func (s *sub2ImportService) vm2LoginProxy(ctx context.Context, p vm2Proxy, check func(context.Context, string) (login.ProxyCheckResult, error)) (string, error) {
	failure := &recoveryOperationError{Code: "egress_unavailable", RequiresAction: true}
	if check == nil || !s.vm2.proxyKnown(p) || !p.Enabled || p.Status != "ok" {
		return "", failure
	}
	routes, err := s.egressRoutes(ctx)
	if err != nil {
		return "", err
	}
	for _, r := range routes {
		if r.ProxyID == nil || *r.ProxyID != s.vm2.Proxies[p.ID] || !r.Eligible {
			continue
		}
		route, err := s.resolveEgressRoute(ctx, r)
		if err != nil {
			return "", err
		}
		u, err := url.Parse(route.ProxyURL)
		if err != nil || u.Host != net.JoinHostPort(p.Host, strconv.Itoa(p.Port)) || u.Scheme != p.Scheme {
			return "", failure
		}
		result, err := check(ctx, route.ProxyURL)
		if err == nil && result.Reachable && result.HTTPStatus != 407 && ctx.Err() == nil {
			return route.ProxyURL, nil
		}
	}
	return "", failure
}

func (s *sub2RecoveryService) failoverVM2(ctx context.Context, x vm2Slot, a store.Account, b store.Sub2Import) bool {
	v := s.sub2.vm2
	candidate, ok := v.replacement(ctx, x)
	if !ok {
		return false
	}
	if _, err := s.sub2.vm2LoginProxy(ctx, candidate, s.checkLoginProxy); err != nil {
		return false
	}
	fresh, err := s.sub2.vm2Ready(ctx, a, b)
	if err != nil || fresh.ProxyID != x.ProxyID || fresh.state() != "proxy" || fresh.Inflight != 0 || !s.vm2Automatic(ctx) {
		return false
	}
	// Re-read pool capacity and health after the network check.
	latest, ok := v.replacement(ctx, fresh)
	if !ok || latest.ID != candidate.ID || latest.Host != candidate.Host || latest.Port != candidate.Port {
		return false
	}
	err = v.call(ctx, "proxies/"+candidate.ID+"/bind", map[string]string{"vm_id": x.ID}, nil)
	after, readErr := s.sub2.vm2Detail(ctx, a, b)
	confirmed := err == nil && readErr == nil && after.ProxyID == candidate.ID && after.routed() && after.running()
	log.Printf("vm2 代理容灾 slot=%s proxy=%s confirmed=%t", x.ID, candidate.ID, confirmed)
	return true
}

func (s *sub2RecoveryService) checkVM2(ctx context.Context, id int64) store.AccountCheckResult {
	// A management check is not a model probe and cannot prove a successful inference.
	result := store.AccountCheckResult{Outcome: "unknown", Message: "vm2 暂时无法核对", RequestAttempted: new(bool)}
	a, err := s.store.GetAccountByID(ctx, id)
	if err != nil {
		return result
	}
	b, err := s.store.GetSub2Import(ctx, s.sub2.destinationKey, id)
	if err != nil {
		return result
	}
	x, err := s.sub2.vm2Detail(ctx, a, b)
	if err != nil {
		return result
	}
	switch x.state() {
	case "ready":
		result.Outcome, result.Message = "ok", "vm2 槽位可调度，未发起模型调用"
	case "limited":
		result.Outcome, result.Message = "rate_limited", "vm2 额度或调度受限，等待恢复"
	case "paused":
		result.Message = "vm2 槽位已暂停"
	case "review":
		result.Message = "vm2 授权或账号状态需要人工核对"
	case "proxy":
		result.Message = "vm2 代理不可用，等待健康检查"
	case "credential", "expired":
		result.Message = "vm2 凭据待续期"
	}
	return result
}

// Only ordinary expiry without a refresh grant can use the original AUTH
// login workflow. Throttle to one, preserve all operator and login guards,
// and enqueue a bound delivery atomically with the fresh login.
func (s *sub2RecoveryService) renewExpiredVM2(ctx context.Context, x vm2Slot, a store.Account, b store.Sub2Import) bool {
	v := s.sub2.vm2
	if s.loginWithProxies == nil || a.PlanType != "plus" || x.Plan != "plus" || x.Lifecycle.ID == "" || !v.renewal.TryLock() {
		return false
	}
	if a.CredentialVersion != v.Targets[a.ID].Baseline {
		d, err := s.store.GetLatestAccountDelivery(ctx, a.ID, b.DestinationKey)
		if err != nil || d.CredentialVersion != a.CredentialVersion || d.State != "completed" || !d.BoundApplyStarted || time.Since(d.UpdatedAt) < time.Hour {
			v.renewal.Unlock()
			return false
		}
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer v.renewal.Unlock()
		ctx, cancel := context.WithTimeout(s.ctx, 4*time.Minute)
		defer cancel()
		s.renewVM2Once(ctx, x, a, b)
	}()
	return true
}

func (s *sub2RecoveryService) renewVM2Once(ctx context.Context, x vm2Slot, a store.Account, b store.Sub2Import) {
	if loginHistory != s.store || sub2Importer != s.sub2 || !s.vm2Automatic(ctx) {
		return
	}
	proxy, err := s.sub2.vm2LoginProxy(ctx, x.Proxy, s.checkLoginProxy)
	if err != nil {
		return
	}
	release, err := acquireRecoveryLoginSlot(ctx)
	if err != nil {
		return
	}
	defer release()
	credentials, err := s.store.GetCredentialsByID(ctx, a.ID)
	if err != nil {
		return
	}
	expected := &store.HistoryBindingExpectation{Destination: b.DestinationKey, OperationID: b.OperationID, RemoteID: b.Sub2AccountID, CredentialVersion: a.CredentialVersion}
	req := LoginRequest{Email: a.Email, Password: credentials.Password, TotpSecret: credentials.TOTPSecret, EmailCodeURL: credentials.EmailCodeURL, Proxy: proxy, AutoDeliver: true, expectedBinding: expected}
	allowed, err := s.automaticRecoveryAllowed(ctx, a.ID)
	if err != nil || !allowed {
		return
	}
	latest, err := s.sub2.vm2Ready(ctx, a, b)
	if err != nil || latest.Lifecycle.ID != x.Lifecycle.ID || latest.ProxyID != x.ProxyID || latest.Inflight != 0 || latest.state() != "expired" || !s.vm2Automatic(ctx) {
		return
	}
	_, err = runWithHistoryAccount(login.WithSingleAttempt(ctx), a.ID, req, func(c context.Context) (*login.LoginResult, error) {
		result, err := s.loginWithProxies(c, req.Email, req.Password, req.TotpSecret, req.Proxy, "")
		if err == nil && (result == nil || result.Email != a.Email || result.ChatGPTAccountID != a.ChatGPTAccountID || result.PlanType != "plus" || result.AccessToken == "" || result.RefreshToken == "") {
			return nil, store.ErrHistoryBindingChanged
		}
		return result, err
	})
	log.Printf("vm2 到期授权更新 slot=%s saved=%t", x.ID, err == nil)
}
