package main

import (
	"context"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// The existing workspace cycle, lease, double observation and dispatch intent
// apply to both backends. Never invoke quota/reset or route through an aggregate key.
func (s *sub2RecoveryService) vm2ActivationDetail(ctx context.Context, t *store.PlusActivation, a store.Account, b store.Sub2Import) (activationExit, bool) {
	x, err := s.sub2.vm2Ready(ctx, a, b)
	if err != nil {
		t.Sample = nil
		t.Reason = "quota_unknown"
		return activationExit{}, false
	}
	now := s.activationTime()
	t.ObservedMS = now.UnixMilli()
	paused := !x.running()
	t.Paused = &paused
	switch {
	case x.Plan != "plus":
		t.Reason = "not_plus"
	case paused:
		t.Reason = "paused"
	case !x.routed():
		t.Egress, t.Reason = "unavailable", "egress_unavailable"
	case x.blocked() || !x.HasRefresh || !x.HasToken:
		t.Reason = "quota_auth"
	case x.limited():
		t.Reason = "limited"
		t.NextCheckMS = max(t.NextCheckMS, x.Cooldown)
	case x.state() != "ready":
		t.Reason = "disabled"
	default:
		t.Egress = "configured"
		return activationExit{mode: x.ID, operation: b.OperationID, proxy: s.sub2.vm2.Proxies[x.ProxyID]}, true
	}
	t.Sample = nil
	return activationExit{}, false
}

type vm2Quota struct {
	VM      string `json:"vm_id"`
	Plan    string `json:"plan_type"`
	Email   string
	Source  string
	Fetched time.Time `json:"fetched_at"`
	Windows []struct {
		Minutes   int64     `json:"window_minutes"`
		Reset     time.Time `json:"reset_at"`
		Remaining *int64    `json:"reset_after_seconds"`
		Used      *float64  `json:"used_percent"`
	}
}

func (s *sub2RecoveryService) vm2ActivationQuota(ctx context.Context, t *store.PlusActivation, a store.Account, exit activationExit) (activationSample, bool) {
	var q vm2Quota
	start := s.activationTime().Unix()
	err := s.sub2.vm2.call(ctx, "vms/"+exit.mode+"/openai-quota/refresh", struct{}{}, &q)
	now := s.activationTime()
	at := q.Fetched.Unix()
	t.Reason = "quota_unknown"
	if err != nil || q.Source != "openai-wham-usage" || q.VM != exit.mode || q.Plan != "plus" || q.Email != "" && !strings.EqualFold(q.Email, a.Email) || at < start-activationTolerance || !activationNear(at, now.Unix()) || len(q.Windows) != 2 {
		return activationSample{}, false
	}
	var five, week activationWindow
	for _, w := range q.Windows {
		window := activationWindow{Length: w.Minutes * 60, Reset: w.Reset.Unix(), Remaining: w.Remaining, Used: w.Used}
		if w.Minutes == 300 {
			five = window
		} else if w.Minutes == 10080 {
			week = window
		}
	}
	if !five.valid(at, 18000) || !week.valid(at, 604800) {
		return activationSample{}, false
	}
	if *week.Used >= 95 {
		t.Reason, t.NextCheckMS = "weekly_guard", week.Reset*1000
		return activationSample{}, false
	}
	if *five.Used >= 100 {
		t.Reason, t.NextCheckMS = "limited", five.Reset*1000
		return activationSample{}, false
	}
	return activationSample{at, five.Reset, *five.Remaining, *five.Used, t.IntentMS != 0}, true
}

func (s *sub2RecoveryService) vm2Activate(ctx context.Context, t *store.PlusActivation, a store.Account, b store.Sub2Import, exit activationExit) error {
	latest, ok := s.vm2ActivationDetail(ctx, t, a, b)
	if !ok || latest != exit || !s.activationCurrent(ctx, t) {
		return errVM2
	}
	var result struct{ OK bool }
	if err := s.sub2.vm2.call(ctx, "vms/"+exit.mode+"/test-chat", map[string]any{"model": plusActivationModel, "prompt": "OK", "max_tokens": 16, "timeout_ms": 30000}, &result); err != nil || !result.OK {
		return errVM2
	}
	return nil
}
