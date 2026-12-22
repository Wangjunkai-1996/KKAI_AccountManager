package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const (
	plusActivationModel   = store.PlusActivationModel
	plusActivationWorkers = 3
)

func (s *sub2RecoveryService) activationTime() time.Time {
	if s.activationNow != nil {
		return s.activationNow()
	}
	return time.Now()
}

func (s *sub2RecoveryService) activationAvailable() bool {
	return s.configured() && s.ctx != nil && s.ctx.Err() == nil && !s.paused.Load() &&
		!s.activationBlocked.Load() && !s.activationDenied.Load()
}

// Every monitor turn wakes the bounded pool, regardless of the current page.
// Workers drain due records and sleep until the next turn.
func (s *sub2RecoveryService) wakePlusActivation() {
	if !s.activationAvailable() {
		return
	}
	for range plusActivationWorkers {
		select {
		case s.activationWake <- struct{}{}:
		default:
			return
		}
	}
}

func (s *sub2RecoveryService) plusActivationWorker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.activationWake:
			for s.processNextPlusActivation() {
			}
		}
	}
}

func (s *sub2RecoveryService) processNextPlusActivation() bool {
	if !s.activationAvailable() {
		return false
	}
	// Keep the entire operation shorter than the five-minute SQLite lease.
	ctx, cancel := context.WithTimeout(s.ctx, 4*time.Minute)
	defer cancel()
	t, err := s.store.ClaimPlusActivation(ctx, s.sub2.destinationKey, s.activationTime())
	if err != nil {
		if ctx.Err() == nil {
			s.activationBlocked.Store(true)
		}
		return false
	}
	if t == nil {
		return false
	}
	s.activationInFlight.Add(1)
	defer s.activationInFlight.Add(-1)
	now := s.activationTime()
	t.NextCheckMS = now.Add(time.Minute).UnixMilli()
	t.Phase, t.Reason = "blocked", "busy"
	verifying := t.IntentMS > 0
	s.runPlusActivation(ctx, t)
	if t.Phase == "blocked" && t.IntentMS == 0 {
		switch t.Reason {
		case "credit_risk", "disabled", "not_plus", "paused", "egress_unavailable", "egress_conflict":
			t.NextCheckMS = max(t.NextCheckMS, s.activationTime().Add(5*time.Minute).UnixMilli())
		}
	}
	// Cap read-only retries even if quota reads themselves fail.
	if t.IntentMS > 0 && t.Phase != "waiting" && t.Phase != "excluded" {
		if verifying && t.Reason != "busy" && t.Reason != "paused" && t.Reason != "permission" {
			t.Checks++
		}
		if t.Checks >= 3 {
			t.Phase, t.NextCheckMS = "review", 0
			if t.ProbeResult == "failed" {
				t.Outcome = "failed"
			}
		} else {
			delay := []int64{1, 3, 10}[t.Checks]
			t.NextCheckMS = max(t.NextCheckMS, t.IntentMS+delay*time.Minute.Milliseconds(), s.activationTime().Add(time.Minute).UnixMilli())
		}
	}
	// After cancellation, preserve any uncertain intent before the store closes.
	save, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := s.store.FinishPlusActivation(save, t, s.activationTime()); err != nil {
		s.activationBlocked.Store(true)
	}
	return true
}

func (s *sub2RecoveryService) activationCurrent(ctx context.Context, t *store.PlusActivation) bool {
	if ctx.Err() != nil || !s.activationAvailable() {
		return false
	}
	ok, err := s.store.CurrentPlusActivation(ctx, t)
	if err != nil && ctx.Err() == nil {
		s.activationBlocked.Store(true)
	}
	return err == nil && ok
}

func (s *sub2RecoveryService) runPlusActivation(ctx context.Context, t *store.PlusActivation) {
	lease, err := s.store.AcquireAccountRecovery(ctx, t.AccountID)
	if err != nil {
		if !errors.Is(err, store.ErrAccountBusy) && ctx.Err() == nil {
			s.activationBlocked.Store(true)
		}
		return
	}
	defer lease.Release()
	a, err := s.store.GetAccountByID(ctx, t.AccountID)
	if err != nil {
		if ctx.Err() == nil {
			s.activationBlocked.Store(true)
		}
		return
	}
	b, err := s.store.GetSub2Import(ctx, t.Destination, t.AccountID)
	if err != nil && !errors.Is(err, store.ErrSub2ImportNotFound) {
		if ctx.Err() == nil {
			s.activationBlocked.Store(true)
		}
		return
	}
	if b.State != "imported" || b.Sub2AccountID != t.RemoteID || b.OperationID != t.OperationID || a.CredentialVersion != t.CredentialVersion ||
		a.Sub2EligibilityError() != nil || a.ChatGPTAccountID == "" || !strings.EqualFold(strings.TrimSpace(a.PlanType), "plus") {
		t.Phase, t.Reason = "excluded", "binding_changed"
		return
	}
	allowed, err := s.recoveryTaskAllowsCheck(ctx, t.AccountID)
	if err != nil {
		if ctx.Err() == nil {
			s.activationBlocked.Store(true)
		}
		return
	}
	if !allowed {
		return
	}
	before, ok := s.activationDetail(ctx, t, a, b)
	if !ok || !s.activationCurrent(ctx, t) {
		return
	}
	sample, ok := s.readActivationQuota(ctx, t, a, b, before)
	if !ok || !applyActivationSample(t, sample, s.activationTime()) {
		return
	}
	// Re-read eligibility and routing immediately before recording the intent.
	t.Phase, t.Reason = "blocked", "busy"
	latest, ok := s.activationDetail(ctx, t, a, b)
	if !ok {
		return
	}
	if before != latest || !activationNear(sample.At, s.activationTime().Unix()) {
		t.Reason = "sample_needed"
		if before != latest {
			t.Egress, t.Reason = "changed", "egress_changed"
		}
		return
	}
	s.activationMu.Lock()
	if !s.activationAvailable() || ctx.Err() != nil {
		s.activationMu.Unlock()
		return
	}
	begun, err := s.store.BeginPlusActivation(ctx, t, s.activationTime())
	s.activationMu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			s.activationBlocked.Store(true)
		}
		return
	}
	if !begun {
		return
	}

	// Durable intent is the point of no return. Only this claimant may submit,
	// and only once; a restart observes it instead of replaying the POST.
	t.Phase, t.Reason, t.Sample, t.ProbeResult, t.Checks = "verifying", "send_unknown", nil, "unknown", 0
	if !s.activationCurrent(ctx, t) {
		return
	}
	if s.sub2.vm2.managed(t.AccountID) {
		err = s.vm2Activate(ctx, t, a, b, latest)
	} else {
		err = s.probeSub2Model(ctx, t.RemoteID, plusActivationModel)
	}
	if err == nil {
		t.ProbeResult, t.Reason = "success", "unconfirmed"
	} else {
		failure := classifyRecoveryError(err)
		switch failure.Code {
		case "sub2_auth_rejected", "probe_unsupported":
			s.activationError(t, err)
			return
		case "probe_failed", "credential_invalid", "rate_limited", "request_rejected":
			t.ProbeResult, t.Reason = "failed", "probe_failed"
			if failure.RetryAfterSeconds > 0 {
				t.NextCheckMS = s.activationTime().Add(time.Duration(failure.RetryAfterSeconds) * time.Second).UnixMilli()
				return
			}
		}
	}
	after, ok := s.activationDetail(ctx, t, a, b)
	if !ok || !s.activationCurrent(ctx, t) {
		return
	}
	if sample, ok := s.readActivationQuota(ctx, t, a, b, after); ok {
		applyActivationSample(t, sample, s.activationTime())
	}
	if after != latest {
		t.Egress, t.Reason = "changed", "egress_changed"
	}
}

type activationExit struct {
	mode, operation          string
	revision, proxy, primary int64
}

func (s *sub2RecoveryService) activationDetail(ctx context.Context, t *store.PlusActivation, a store.Account, b store.Sub2Import) (activationExit, bool) {
	var exit activationExit
	if !s.activationCurrent(ctx, t) {
		return exit, false
	}
	if s.sub2.vm2.managed(t.AccountID) {
		return s.vm2ActivationDetail(ctx, t, a, b)
	}
	var d map[string]any
	// Direct uncached GET: unlike the recovery helper this does not mark a
	// binding missing on 404 or update any recovery state.
	if err := s.sub2.apiJSON(ctx, http.MethodGet, "/admin/accounts/"+strconv.FormatInt(t.RemoteID, 10), nil, &d); err != nil {
		s.activationError(t, err)
		return exit, false
	}
	now := s.activationTime()
	t.ObservedMS = now.UnixMilli()
	if verifyBoundRecoveryIdentity(d, a, b) != nil || verifySub2AccountIdentity(d, t.RemoteID, t.AccountID, a) != nil || !boundImportMarkerMatches(d, b) {
		t.Phase, t.Reason = "excluded", "binding_changed"
		return exit, false
	}
	sched, known := boolField(d, "schedulable")
	if known {
		paused := !sched
		t.Paused = &paused
	}
	cred, _ := d["credentials"].(map[string]any)
	mode, _ := cred["auth_mode"].(string)
	if cred["plan_type"] != "plus" || d["parent_account_id"] != nil ||
		(d["quota_dimension"] != nil && d["quota_dimension"] != "" && d["quota_dimension"] != "global") ||
		strings.EqualFold(strings.TrimSpace(mode), "agentIdentity") {
		t.Reason = "not_plus"
		return exit, false
	}
	status, _ := d["credentials_status"].(map[string]any)
	if !known || verifySub2RecoveryRuntime(d) != nil || status["has_access_token"] != true || status["has_refresh_token"] != true {
		t.Reason = "disabled"
		return exit, false
	}
	expires, err := schedulingTime(d, "expires_at")
	if err != nil || expires != nil && !now.Before(*expires) {
		t.Reason = "disabled"
		return exit, false
	}
	for _, key := range []string{"rate_limit_reset_at", "overload_until", "temp_unschedulable_until"} {
		until, err := schedulingTime(d, key)
		if err != nil || until != nil && now.Before(*until) {
			t.Reason = "limited"
			if until != nil {
				t.NextCheckMS = max(t.NextCheckMS, until.UnixMilli())
			}
			return exit, false
		}
	}
	if !activationModelPermitted(d, now) {
		t.Reason = "limited"
		return exit, false
	}
	if !sched && !t.AllowPaused {
		t.Reason = "paused"
		return exit, false
	}
	extra, _ := d["extra"].(map[string]any)
	if extra["synthetic_ui_test"] == true {
		t.Reason = "disabled"
		return exit, false
	}
	reset, present := extra["auto_reset_credit_enabled"]
	// Ordinary Sub2 quota reads can notify the auto-redemption worker. The
	// optional deployment capability requires verification of full DTO visibility
	// and of default-off semantics for absent fields in the installed release.
	if extra == nil || present && reset != false || !present && !envBool("AUTH_PLUS_ACTIVATION_MISSING_RESET_DISABLED") {
		t.Reason = "credit_risk"
		return exit, false
	}
	egress, reason := plusActivationEgress(d, now)
	if t.IntentMS == 0 || t.Egress != "changed" || reason != "" {
		t.Egress = egress
	}
	if reason != "" {
		t.Reason = reason
		return exit, false
	}
	pool, _ := d["egress_pool"].(map[string]any)
	operation, valid := observedImportOperation(d, a.ID)
	if !valid {
		t.Phase, t.Reason = "excluded", "binding_changed"
		return exit, false
	}
	exit.operation = operation
	exit.primary, _ = sub2AccountID(pool["primary_route_id"])
	exit.mode, _ = d["egress_mode"].(string)
	exit.revision, _ = sub2AccountID(d["egress_revision"])
	exit.proxy, _ = sub2AccountID(d["proxy_id"])
	return exit, true
}
