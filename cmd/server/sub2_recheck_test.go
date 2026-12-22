package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestSub2RecheckRetryAPI(t *testing.T) {
	for _, change := range []string{"resume", "canceled", "pause", "binding", "destination", "version", "method", "worker_paused"} {
		t.Run(change, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			f.service.process(f.task)
			f.probeStatus = http.StatusUnauthorized
			forceDueRecheck(t, f)
			f.service.processNextRecheck()
			if currentRecheck(t, f).State != "requires_action" {
				t.Fatal("missing manual follow-up")
			}
			f.probeStatus = 0
			method, want := http.MethodPost, http.StatusConflict
			switch change {
			case "resume":
				want = http.StatusAccepted
			case "canceled":
				if _, err := f.db.Exec(`UPDATE account_recovery_rechecks SET state='canceled' WHERE task_id=?`, f.task.ID); err != nil {
					t.Fatal(err)
				}
			case "pause":
				f.schedule = false
			case "binding":
				// Pre-destination tasks lose their ownership proof when the binding changes.
				if _, err := f.db.Exec(`UPDATE account_recovery_tasks SET destination_key='' WHERE id=?`, f.task.ID); err != nil {
					t.Fatal(err)
				}
				want = http.StatusNotFound
				binding, _ := f.store.GetSub2Import(context.Background(), "fixture", f.account.ID)
				if err := f.store.UpdateSub2Import(context.Background(), binding.ID, "imported", true, 902, ""); err != nil {
					t.Fatal(err)
				}
			case "destination":
				f.service.sub2.destinationKey = "other"
				want = http.StatusNotFound
			case "version":
				if err := f.store.UpdateOAuthResultByID(context.Background(), f.account.ID, store.Result{AccessToken: "newer-at", RefreshToken: "newer-rt"}); err != nil {
					t.Fatal(err)
				}
			case "method":
				method, want = http.MethodGet, http.StatusMethodNotAllowed
			case "worker_paused":
				f.service.paused.Store(true)
				want = http.StatusServiceUnavailable
			}
			r := httptest.NewRequest(method, fmt.Sprintf("/api/account-recovery/%d/recheck", f.task.ID), nil)
			w := httptest.NewRecorder()
			f.service.handleAction(w, r)
			if w.Code != want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, want, w.Body.String())
			}
			check := currentRecheck(t, f)
			if change == "resume" {
				if check.State != "pending" || !f.service.processNextRecheck() || currentRecheck(t, f).Round != 2 {
					t.Fatalf("retry did not continue: %+v", check)
				}
			} else if check.State == "pending" {
				t.Fatalf("invalid retry queued: %+v", check)
			}
			if f.loginCalls != 1 || f.applyCalls != 1 {
				t.Fatal("retry performed another login or writeback")
			}
		})
	}
}

func forceDueRecheck(t *testing.T, f *recoveryFixture) {
	t.Helper()
	if _, err := f.db.Exec(`UPDATE account_recovery_rechecks SET next_check_at=0 WHERE task_id=? AND state='pending'`, f.task.ID); err != nil {
		t.Fatal(err)
	}
}

func currentRecheck(t *testing.T, f *recoveryFixture) store.AccountRecoveryRecheck {
	t.Helper()
	checks, err := f.store.ListAccountRecoveryRechecks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return checks[f.account.ID]
}

func TestSub2RecheckPassesWithoutReloginOrChangingScheduling(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.process(f.task)
	if f.state(t).State != store.RecoveryCompleted {
		t.Fatal("recovery did not complete")
	}
	// Sub2 may rotate the same account's token itself between follow-ups.
	f.detailExpiry = time.Now().Add(time.Hour).Unix()
	first := currentRecheck(t, f)
	for round := 1; round <= 2; round++ {
		forceDueRecheck(t, f)
		if !f.service.processNextRecheck() {
			t.Fatal("due follow-up was not processed")
		}
		check := currentRecheck(t, f)
		if round == 1 && (check.State != "pending" || check.Round != 2 || check.NextCheckAt.Sub(first.CompletedAt) != 30*time.Minute) {
			t.Fatalf("first probe did not schedule second: %+v", check)
		}
		if round == 2 && (check.State != "passed" || check.NextCheckAt != nil) {
			t.Fatalf("second probe did not finish: %+v", check)
		}
	}
	if f.loginCalls != 1 || f.applyCalls != 1 || f.testCalls != 3 || !f.schedule || f.state(t).State != store.RecoveryCompleted {
		t.Fatalf("follow-ups mutated successful recovery: login=%d apply=%d test=%d schedule=%v", f.loginCalls, f.applyCalls, f.testCalls, f.schedule)
	}
}

func TestSub2RecheckInvalidActualCredentialQueuesOneRecovery(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	f.probeBody = "data: {\"type\":\"error\",\"error\":\"Token revoked (401): Encountered invalidated oauth token for user, failing request\"}\n\n"
	forceDueRecheck(t, f)
	if !f.service.processNextRecheck() {
		t.Fatal("follow-up not processed")
	}
	parent := f.state(t)
	child, err := f.store.GetLatestAccountRecoveryTask(context.Background(), f.account.ID)
	if err != nil || child.ID == parent.ID || child.State != store.RecoveryQueued || child.RetryAction != "relogin" || child.SourceCredentialAttemptID != parent.ResultCredentialAttemptID {
		t.Fatalf("missing recovery for current Sub2 credential: %+v, %v", child, err)
	}
	again, err := f.store.QueueAccountRecoveryFromRecheck(context.Background(), parent.ID)
	if err != nil || again.ID != child.ID {
		t.Fatalf("duplicate delayed recovery: %+v, %v", again, err)
	}
	if parent.State != store.RecoveryCompleted || f.loginCalls != 1 || !f.schedule {
		t.Fatalf("probe rewrote parent or scheduling: %+v", parent)
	}
	f.probeBody = ""
	f.service.process(child)
	child, _ = f.store.GetAccountRecoveryTaskByID(context.Background(), child.ID)
	if child.State != store.RecoveryCompleted || f.loginCalls != 2 || f.applyCalls != 2 || !f.schedule {
		t.Fatalf("delayed 401 failed to relogin active Sub2 account: %+v login=%d apply=%d schedule=%v", child, f.loginCalls, f.applyCalls, f.schedule)
	}
}

func TestSub2RecheckOfficialFailureQueuesCleanup(t *testing.T) {
	for _, code := range []string{"account_deleted", "payment_required", "deactivated_workspace"} {
		t.Run(code, func(t *testing.T) {
			ctx := context.Background()
			f := newRecoveryFixture(t, true)
			f.service.process(f.task)
			version := f.state(t).ResultCredentialAttemptID
			f.probeBody = fmt.Sprintf("data: {\"type\":\"error\",\"error\":{\"code\":%q}}\n\n", code)
			forceDueRecheck(t, f)
			if !f.service.processNextRecheck() {
				t.Fatal("follow-up did not run")
			}
			// The fixture cannot acknowledge the cleanup pause, so the frozen
			// binding must stay queued for the importer after the recheck stops.
			binding, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
			if workspaceIssue(code) {
				if err != nil || binding.State != "imported" || currentRecheck(t, f).State != "requires_action" {
					t.Fatalf("workspace issue changed binding or failed to hold: state=%s, err=%v", binding.State, err)
				}
				return
			}
			if err != nil || binding.State != "cleanup_pending" || binding.CredentialVersion != version {
				t.Fatalf("cleanup binding = %+v, err=%v", binding, err)
			}
			ok, err := f.store.HasOfficialSub2CleanupEvidence(ctx, binding)
			if err != nil || !ok || currentRecheck(t, f).State != "canceled" {
				t.Fatalf("follow-up retirement evidence = %t, err=%v", ok, err)
			}
		})
	}
}

func TestSub2RecheckTransientFailureBacksOffAndManualFailureSurfaces(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		state  string
	}{
		{"rate_limit", http.StatusTooManyRequests, "pending"},
		{"upstream", http.StatusServiceUnavailable, "pending"},
		{"management_401", http.StatusUnauthorized, "requires_action"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			f.service.autoRecovery.Store(true)
			f.service.process(f.task)
			f.probeStatus = tc.status
			forceDueRecheck(t, f)
			f.service.processNextRecheck()
			check := currentRecheck(t, f)
			if check.State != tc.state || check.LastError == "" || (tc.state == "requires_action") != check.RequiresAction || f.loginCalls != 1 || !f.schedule {
				t.Fatalf("misclassified follow-up: %+v", check)
			}
			if tc.state == "pending" && (check.NextCheckAt == nil || time.Until(*check.NextCheckAt) < 2*time.Minute || check.Round != 1) {
				t.Fatalf("transient failure was not backed off: %+v", check)
			}
			if f.state(t).State != store.RecoveryCompleted {
				t.Fatal("failed follow-up rewrote completed recovery")
			}
			if tc.state == "requires_action" {
				f.probeStatus = 0
				resumed, err := f.store.RetryAccountRecoveryRecheck(context.Background(), f.task.ID, "fixture")
				if err != nil || !resumed || !f.service.processNextRecheck() || currentRecheck(t, f).Round != 2 {
					t.Fatalf("corrected configuration did not resume follow-up: resumed=%v err=%v", resumed, err)
				}
			}
		})
	}
}

func TestSub2RecheckRejectsChangedOwnershipAndManualPause(t *testing.T) {
	for _, change := range []string{"pause", "binding", "marker", "version", "newer_task"} {
		t.Run(change, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			f.service.autoRecovery.Store(true)
			f.service.process(f.task)
			switch change {
			case "pause":
				f.schedule = false
			case "binding":
				binding, _ := f.store.GetSub2Import(context.Background(), "fixture", f.account.ID)
				if err := f.store.UpdateSub2Import(context.Background(), binding.ID, "imported", true, 902, ""); err != nil {
					t.Fatal(err)
				}
			case "marker":
				f.recoveryMarker = map[string]any{"task_id": 999, "credential_attempt_id": f.state(t).ResultCredentialAttemptID}
			case "version":
				if err := f.store.UpdateOAuthResultByID(context.Background(), f.account.ID, store.Result{AccessToken: "newer-at", RefreshToken: "newer-rt"}); err != nil {
					t.Fatal(err)
				}
			case "newer_task":
				if _, _, err := f.store.CreateOrGetAccountRecoveryTask(context.Background(), f.account.ID, 0, 901, true); err != nil {
					t.Fatal(err)
				}
			}
			forceDueRecheck(t, f)
			f.service.processNextRecheck()
			if f.testCalls != 1 || f.loginCalls != 1 || f.applyCalls != 1 {
				t.Fatalf("stale follow-up had side effects: test=%d login=%d apply=%d", f.testCalls, f.loginCalls, f.applyCalls)
			}
			if change == "pause" && (f.schedule || currentRecheck(t, f).State != "canceled") {
				t.Fatal("manual pause not preserved")
			}
			if change == "pause" {
				if resumed, err := f.store.RetryAccountRecoveryRecheck(context.Background(), f.task.ID, "fixture"); err != nil || resumed {
					t.Fatalf("editing credentials resumed an operator pause: %v, %v", resumed, err)
				}
			}
		})
	}
}

func TestSub2RecheckPreservesPauseDuringProbe(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	f.probePausesAccount = true
	f.probeBody = "data: {\"type\":\"error\",\"status\":401,\"code\":\"token_revoked\"}\n\n"
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	check := currentRecheck(t, f)
	if check.State != "canceled" || f.schedule || f.loginCalls != 1 {
		t.Fatalf("late pause overridden: %+v, schedule=%v login=%d", check, f.schedule, f.loginCalls)
	}
	latest, _ := f.store.GetLatestAccountRecoveryTask(context.Background(), f.account.ID)
	if latest.ID != f.task.ID {
		t.Fatal("paused account queued another recovery")
	}
}

func TestSub2RecheckConcurrent401IsNotManualPauseOrSuccess(t *testing.T) {
	for _, probeFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("probe_fails=%t", probeFails), func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			f.service.autoRecovery.Store(true)
			f.service.process(f.task)
			base := f.service.sub2.client.Transport
			f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
				response, err := base.RoundTrip(r)
				if r.URL.Path == "/admin/accounts/901/probe" {
					f.mu.Lock()
					f.schedule, f.detailStatus, f.detailError = false, "error", "Token revoked (401): invalidated oauth token"
					f.mu.Unlock()
				}
				return response, err
			})
			if probeFails {
				f.probeBody = "data: {\"type\":\"error\",\"status\":401,\"code\":\"token_revoked\"}\n\n"
			}
			forceDueRecheck(t, f)
			f.service.processNextRecheck()
			check := currentRecheck(t, f)
			var state string
			if err := f.db.QueryRow(`SELECT state FROM account_recovery_rechecks WHERE task_id=?`, f.task.ID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			want := "pending"
			if probeFails {
				want = "recovery_queued"
			}
			if state != want || check.RequiresAction || f.schedule || f.detailStatus != "error" {
				t.Fatalf("automatic 401 was lost or misclassified: state=%s status=%s schedule=%v", state, f.detailStatus, f.schedule)
			}
			if f.loginCalls != 1 || f.applyCalls != 1 {
				t.Fatal("recheck must not itself re-login or apply credentials")
			}
			if probeFails {
				f.service.sub2.client.Transport, f.probeBody = base, ""
				child, err := f.store.GetLatestAccountRecoveryTask(context.Background(), f.account.ID)
				if err != nil || child.ID == f.task.ID {
					t.Fatalf("missing recovery: %+v %v", child, err)
				}
				f.service.process(child)
				child, _ = f.store.GetAccountRecoveryTaskByID(context.Background(), child.ID)
				if child.State != store.RecoveryCompleted || !f.schedule || f.loginCalls != 2 {
					t.Fatalf("automatic 401 did not recover: %+v schedule=%v", child, f.schedule)
				}
			}
		})
	}
}

func TestSub2RecheckRecoveryRetainsConfirmedPauseOnRetry(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	f.probeBody = "data: {\"type\":\"error\",\"status\":401,\"code\":\"token_revoked\"}\n\n"
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	child, _ := f.store.GetLatestAccountRecoveryTask(context.Background(), f.account.ID)
	loginOK := f.service.loginWithProxies
	f.service.loginWithProxies = func(context.Context, string, string, string, string, string) (*login.LoginResult, error) {
		return nil, &recoveryOperationError{Code: "network_error"}
	}
	f.service.process(child)
	failed, _ := f.store.GetAccountRecoveryTaskByID(context.Background(), child.ID)
	if failed.RetryAction != "relogin" || failed.FailureStage != store.RecoveryLoggingIn || f.schedule {
		t.Fatalf("missing owned pause evidence: %+v schedule=%v", failed, f.schedule)
	}
	if _, err := f.db.Exec(`UPDATE account_recovery_tasks SET next_retry_at=0 WHERE id=?`, child.ID); err != nil {
		t.Fatal(err)
	}
	f.service.loginWithProxies = loginOK
	f.service.retryDueRecoveries()
	queued, _ := f.store.GetAccountRecoveryTaskByID(context.Background(), child.ID)
	if queued.State != store.RecoveryQueued {
		t.Fatalf("confirmed pause blocked retry: %+v", queued)
	}
	f.probeBody = ""
	f.service.process(queued)
	finished, _ := f.store.GetAccountRecoveryTaskByID(context.Background(), child.ID)
	if finished.State != store.RecoveryCompleted || !f.schedule {
		t.Fatalf("retry did not finish: %+v schedule=%v", finished, f.schedule)
	}
}

func TestSub2RecheckRecoveryReusesCheckpointAfterApplyFailure(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	f.probeBody = "data: {\"type\":\"error\",\"status\":401,\"code\":\"token_revoked\"}\n\n"
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	child, _ := f.store.GetLatestAccountRecoveryTask(context.Background(), f.account.ID)
	f.applyReplyLostOnce = true
	f.probeBody = ""
	f.service.process(child)
	failed, _ := f.store.GetAccountRecoveryTaskByID(context.Background(), child.ID)
	if failed.RetryAction != "resume" || failed.ResultCredentialAttemptID == 0 || failed.FailureStage != store.RecoveryApplyingCredentials {
		t.Fatalf("apply failure lost checkpoint: %+v", failed)
	}
	if _, err := f.db.Exec(`UPDATE account_recovery_tasks SET next_retry_at=0 WHERE id=?`, child.ID); err != nil {
		t.Fatal(err)
	}
	f.service.retryDueRecoveries()
	queued, _ := f.store.GetAccountRecoveryTaskByID(context.Background(), child.ID)
	if queued.State != store.RecoveryQueued {
		t.Fatalf("recheck parent marker incorrectly rejected saved checkpoint: %+v", queued)
	}
	f.service.process(queued)
	finished, _ := f.store.GetAccountRecoveryTaskByID(context.Background(), child.ID)
	if finished.State != store.RecoveryCompleted || f.loginCalls != 2 || !f.schedule {
		t.Fatalf("checkpoint recovery did not finish: %+v login=%d schedule=%v", finished, f.loginCalls, f.schedule)
	}
}

func TestSub2RecheckSchedulingReleased(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.process(f.task)
	f.service.autoRecovery.Store(true)
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	f.rateLimitResetAt = time.Now().Add(12 * time.Hour).UTC().Format(time.RFC3339)
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	check := currentRecheck(t, f)
	if check.Round != 2 || check.LastError != store.SchedulingRecheckMessage || check.NextCheckAt == nil || time.Until(*check.NextCheckAt) < 11*time.Hour {
		t.Fatalf("no scheduling hold: %+v", check)
	}
	age := func() {
		if _, err := f.db.Exec("UPDATE account_recovery_rechecks SET updated_at=? WHERE task_id=?", time.Now().Add(-2*time.Minute).UnixMilli(), f.task.ID); err != nil {
			t.Fatal(err)
		}
	}
	age()
	f.service.scanSub2Accounts()
	if !currentRecheck(t, f).NextCheckAt.Equal(*check.NextCheckAt) {
		t.Fatal("limit ignored")
	}
	f.rateLimitResetAt = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	f.schedule = false
	f.service.scanSub2Accounts()
	if !currentRecheck(t, f).NextCheckAt.Equal(*check.NextCheckAt) {
		t.Fatal("pause ignored")
	}
	f.schedule = true
	f.service.scanSub2Accounts()
	moved := currentRecheck(t, f)
	if moved.NextCheckAt == nil || moved.NextCheckAt.After(time.Now()) || moved.RetryCount != check.RetryCount || moved.Round != 2 {
		t.Fatalf("not advanced: %+v", moved)
	}
	calls := f.testCalls
	f.overloadUntil = time.Now().Add(3 * time.Hour).UTC().Format(time.RFC3339)
	if !f.service.processNextRecheck() || f.testCalls != calls || currentRecheck(t, f).State != "pending" {
		t.Fatal("probe despite a new restriction")
	}
	age()
	f.overloadUntil = nil
	f.service.scanSub2Accounts()
	if !f.service.processNextRecheck() || currentRecheck(t, f).State != "passed" || f.loginCalls != 1 || f.applyCalls != 1 || f.testCalls != calls+1 {
		t.Fatal("normal follow-up did not complete exactly once")
	}
}

func TestSub2RecheckSchedulingGuards(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.process(f.task)
	f.service.autoRecovery.Store(true)
	now := time.Now()
	if _, err := f.db.Exec("UPDATE account_recovery_rechecks SET next_check_at=?,updated_at=?,retry_count=2,last_error=? WHERE task_id=?", now.Add(8*time.Hour).UnixMilli(), now.Add(-time.Hour).UnixMilli(), store.SchedulingRecheckMessage, f.task.ID); err != nil {
		t.Fatal(err)
	}
	check := currentRecheck(t, f)
	status := sub2AccountStatus{Imported: true, Sub2AccountID: 901, CheckedAt: now, readyRecheckID: f.task.ID}
	for _, bad := range []string{"stale", "foreign", "old_marker", "disabled", "generation", "retry_after", "stale_write"} {
		st := status
		gen := f.service.monitorGeneration
		switch bad {
		case "stale":
			st.Stale = true
		case "foreign":
			st.Sub2AccountID++
		case "old_marker":
			st.readyRecheckID--
		case "disabled":
			f.service.autoRecovery.Store(false)
		case "generation":
			gen++
		case "retry_after":
			if _, err := f.db.Exec("UPDATE account_recovery_rechecks SET last_error=? WHERE task_id=?", (&recoveryOperationError{Code: "rate_limited"}).Error(), f.task.ID); err != nil {
				t.Fatal(err)
			}
		case "stale_write":
			if moved, err := f.store.AdvanceSchedulingRecheck(t.Context(), "fixture", check, 901, now); err != nil || moved {
				t.Fatal("changed error ignored", err)
			}
		}
		if err := f.service.advanceSchedulingRechecks(t.Context(), map[int64]sub2AccountStatus{f.account.ID: st}, gen); err != nil {
			t.Fatal(err)
		}
		f.service.autoRecovery.Store(true)
		if !currentRecheck(t, f).NextCheckAt.Equal(*check.NextCheckAt) {
			t.Fatal(bad)
		}
	}

	if _, err := f.db.Exec("UPDATE account_recovery_rechecks SET last_error=? WHERE task_id=?", store.SchedulingRecheckMessage, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec("INSERT INTO account_recovery_tasks(account_id,sub2_account_id,destination_key,state,created_at,updated_at) VALUES(?,901,'fixture','completed',1,1)", f.account.ID); err != nil {
		t.Fatal(err)
	}
	if moved, err := f.store.AdvanceSchedulingRecheck(t.Context(), "fixture", check, 901, now); err != nil || moved {
		t.Fatal("superseded task moved", err)
	}
}
