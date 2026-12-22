package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type activationWindow struct {
	Length    int64    `json:"limit_window_seconds"`
	Reset     int64    `json:"reset_at"`
	Remaining *int64   `json:"reset_after_seconds"`
	Used      *float64 `json:"used_percent"`
}
type activationQuota struct {
	Account string `json:"account_id"`
	Plan    string `json:"plan_type"`
	At      int64  `json:"fetched_at"`
	Limit   struct {
		Allowed   bool             `json:"allowed"`
		Reached   *bool            `json:"limit_reached"`
		Primary   activationWindow `json:"primary_window"`
		Secondary activationWindow `json:"secondary_window"`
	} `json:"rate_limit"`
}

const activationTolerance = 3

func activationNear(a, b int64) bool { return a >= b-activationTolerance && a <= b+activationTolerance }

func (v activationWindow) valid(at, length int64) bool {
	return v.Length == length && v.Reset > at && v.Reset <= at+length+activationTolerance &&
		v.Used != nil && *v.Used >= 0 && *v.Used <= 100 && v.Remaining != nil && *v.Remaining > 0 &&
		*v.Remaining <= length+activationTolerance && activationNear(v.Reset, at+*v.Remaining)
}

type activationSample struct {
	At, Reset, Remaining int64
	Used                 float64
	After                bool
}

func (s *sub2RecoveryService) readActivationQuota(ctx context.Context, t *store.PlusActivation, a store.Account, b store.Sub2Import, before activationExit) (activationSample, bool) {
	if s.sub2.vm2.managed(t.AccountID) {
		return s.vm2ActivationQuota(ctx, t, a, before)
	}
	var q activationQuota
	start := s.activationTime().Unix()
	path := "/admin/openai/accounts/" + strconv.FormatInt(t.RemoteID, 10) + "/quota"
	if err := s.sub2.apiJSON(ctx, http.MethodGet, path, nil, &q); err != nil {
		s.activationError(t, err)
		if failure := classifyRecoveryError(err); failure.Code == "credential_invalid" && failure.HTTPStatus == http.StatusUnauthorized {
			s.recoverActivationQuota(ctx, t, a, b, before)
		}
		return activationSample{}, false
	}
	now := s.activationTime()
	five, week := q.Limit.Primary, q.Limit.Secondary
	if five.Length == 604800 {
		five, week = week, five
	}
	switch {
	case q.Account != "" && q.Account != a.ChatGPTAccountID:
		t.Phase, t.Reason = "excluded", "binding_changed"
	case !strings.EqualFold(strings.TrimSpace(q.Plan), "plus"):
		t.Reason = "not_plus"
	case q.At < start-activationTolerance || !activationNear(q.At, now.Unix()) ||
		!five.valid(q.At, 18000) || !week.valid(q.At, 604800):
		t.Reason = "quota_unknown"
	case *week.Used >= 95:
		t.Reason = "weekly_guard"
		t.NextCheckMS = week.Reset * 1000
	case !q.Limit.Allowed || q.Limit.Reached == nil || *q.Limit.Reached || *five.Used >= 100:
		t.Reason = "limited"
		if *five.Used >= 100 {
			t.NextCheckMS = five.Reset * 1000
		}
	default:
		return activationSample{q.At, five.Reset, *five.Remaining, *five.Used, t.IntentMS != 0}, true
	}
	return activationSample{}, false
}

func (s *sub2RecoveryService) recoverActivationQuota(ctx context.Context, t *store.PlusActivation, a store.Account, b store.Sub2Import, before activationExit) {
	if t.IntentMS != 0 || t.Paused == nil || *t.Paused || !s.autoRecovery.Load() {
		return
	}
	// A pause, restriction or binding change during the quota GET wins.
	detail, ok := s.activationDetail(ctx, t, a, b)
	if !ok || detail != before || *t.Paused {
		return
	}
	b.ObservedRemoteOperation = &detail.operation
	allowed, err := s.automaticRecoveryAllowed(ctx, t.AccountID)
	if err != nil {
		if ctx.Err() == nil {
			s.recordRecoveryEnqueueFailure(t.AccountID)
		}
		return
	}
	if !allowed {
		return
	}
	s.monitorMu.Lock()
	s.activationMu.Lock()
	var queued bool
	if ctx.Err() == nil && s.autoRecovery.Load() && s.activationAvailable() {
		queued, err = s.store.QueuePlusActivationRecovery(ctx, t, b, s.activationTime())
	}
	s.activationMu.Unlock()
	s.monitorMu.Unlock()
	if err != nil && ctx.Err() == nil {
		s.recordRecoveryEnqueueFailure(t.AccountID)
	}
	if queued {
		s.notify()
	}
}

// Only two independent rolling observations prove idle. Post-send evidence
// must come from the new phase, never the idle preflight observation.
func (n activationSample) classify(previous activationSample) string {
	if !n.After && n.Used > 0 {
		return "running"
	}
	d := n.At - previous.At
	if d < 20 || previous.At <= 0 || previous.Reset <= n.At || previous.After != n.After {
		return "unknown"
	}
	if activationNear(n.Reset, previous.Reset) && activationNear(previous.Remaining-n.Remaining, d) {
		return "running"
	}
	if previous.Used == 0 && n.Used == 0 && activationNear(previous.Remaining, 18000) && activationNear(n.Remaining, 18000) && activationNear(n.Reset-previous.Reset, d) {
		return "idle"
	}
	return "unknown"
}

func applyActivationSample(t *store.PlusActivation, n activationSample, now time.Time) (idle bool) {
	var previous activationSample
	if json.Unmarshal(t.Sample, &previous) != nil {
		previous = activationSample{}
	}
	result := n.classify(previous)
	if result == "running" {
		t.Phase, t.Reason = "waiting", ""
		t.ResetMS = n.Reset * 1000
		t.NextCheckMS = t.ResetMS
		t.Sample = nil
		switch {
		case !n.After:
			t.Outcome = "already_active"
		case t.ProbeResult == "success" && n.Reset-18000 >= t.IntentMS/1000-activationTolerance && n.Reset-18000 <= t.IntentMS/1000+int64(recoveryProbeTimeout/time.Second)+activationTolerance:
			t.Outcome = "confirmed"
		default:
			t.Outcome = "uncertain_active"
		}
		t.ConfirmedMS = now.UnixMilli()
		return false
	}
	// Keep the original sample on duplicate reads and short observation intervals.
	if previous.After != n.After || previous.At == 0 || n.At-previous.At >= 20 {
		t.Sample, _ = json.Marshal(n)
	}
	if !n.After {
		t.Phase, t.Reason = "observing", "sample_needed"
		t.NextCheckMS = now.Add(time.Minute).UnixMilli()
		return result == "idle"
	}
	t.Phase, t.Reason = "verifying", "unconfirmed"
	return false
}

func activationModelPermitted(detail map[string]any, now time.Time) bool {
	credentials, _ := detail["credentials"].(map[string]any)
	if raw := credentials["model_mapping"]; raw != nil {
		mapping, ok := raw.(map[string]any)
		if !ok || len(mapping) > 0 && mapping[plusActivationModel] != plusActivationModel {
			return false
		}
	}
	limits, err := schedulingModelLimits(detail)
	return err == nil && !limits[plusActivationModel].After(now)
}

func (s *sub2RecoveryService) activationError(t *store.PlusActivation, err error) {
	failure := classifyRecoveryError(err)
	switch failure.Code {
	case "sub2_auth_rejected", "probe_unsupported":
		t.Reason = "permission"
		s.activationDenied.Store(true)
	case "credential_invalid":
		t.Reason = "quota_auth"
		t.Sample = nil
		t.NextCheckMS = s.activationTime().Add(5 * time.Minute).UnixMilli()
	case "rate_limited":
		t.Reason = "limited"
	default:
		t.Reason = "quota_unknown"
	}
	if failure.RetryAfterSeconds > 0 {
		t.NextCheckMS = max(t.NextCheckMS, s.activationTime().Add(time.Duration(failure.RetryAfterSeconds)*time.Second).UnixMilli())
	}
}
