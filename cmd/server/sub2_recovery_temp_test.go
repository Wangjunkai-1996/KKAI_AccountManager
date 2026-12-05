package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestSub2TempUnschedulableRecoveryClearsBeforeEnable(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.tempUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	f.tempReason = "fixture cooldown"
	f.modelRateLimits = map[string]any{"other-model": map[string]any{"rate_limit_reset_at": f.tempUntil}}
	f.service.process(f.task)
	if got := f.state(t); got.State != store.RecoveryCompleted || f.clearCalls != 1 || !f.schedule || f.tempUntil != nil || f.modelRateLimits != nil {
		t.Fatalf("cleanup did not complete: state=%s code=%s clears=%d scheduled=%t", got.State, got.ErrorCode, f.clearCalls, f.schedule)
	}
	if got := strings.Join(f.events, " "); got != "disable apply test clear enable" {
		t.Fatalf("unexpected recovery order: %s", got)
	}
	if f.loginCalls != 1 || f.applyCalls != 1 || f.testCalls != 1 {
		t.Fatalf("cleanup repeated credentials: login=%d apply=%d probes=%d", f.loginCalls, f.applyCalls, f.testCalls)
	}
}

func TestSub2TempUnschedulableRecoveryResumesSavedCredentials(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.tempUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	f.tempReason = "fixture cooldown"
	f.clearStatus = http.StatusServiceUnavailable
	f.service.process(f.task)
	failed := f.state(t)
	if failed.State != store.RecoveryUnknown || failed.RetryAction != "resume" || failed.ResultCredentialAttemptID == 0 || f.clearCalls != 1 || f.schedule {
		t.Fatalf("cleanup lost checkpoint: state=%s action=%s version=%d clears=%d scheduled=%t", failed.State, failed.RetryAction, failed.ResultCredentialAttemptID, f.clearCalls, f.schedule)
	}
	f.clearStatus = 0
	queued, created, err := f.service.enqueue(context.Background(), f.account.ID)
	if err != nil || created || queued.ID != f.task.ID {
		t.Fatalf("resume enqueue: created=%t id=%d err=%v", created, queued.ID, err)
	}
	runQueuedRecovery(t, f)
	if got := f.state(t); got.State != store.RecoveryCompleted || f.loginCalls != 1 || f.applyCalls != 1 || f.testCalls != 2 || f.clearCalls != 2 {
		t.Fatalf("resume repeated credentials or skipped probe: state=%s login=%d apply=%d probes=%d clears=%d", got.State, f.loginCalls, f.applyCalls, f.testCalls, f.clearCalls)
	}
}

func TestSub2TempUnschedulableRecoveryPreservesManualPause(t *testing.T) {
	f := newRecoveryFixture(t, false)
	f.detailStatus, f.detailError = "active", ""
	f.tempUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if _, err := f.db.Exec(`UPDATE account_recovery_tasks SET original_schedulable=0 WHERE id=?`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	f.task.OriginalSchedulable = false
	f.service.process(f.task)
	if f.clearCalls != 0 || f.schedule || f.loginCalls != 0 || f.applyCalls != 0 {
		t.Fatalf("manual pause changed: clear=%d scheduled=%t login=%d apply=%d", f.clearCalls, f.schedule, f.loginCalls, f.applyCalls)
	}
}

func TestSub2TempUnschedulableRecheckPreservesTwoRounds(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	first := currentRecheck(t, f)
	for round := 1; round <= 2; round++ {
		f.tempUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		f.tempReason = "fixture cooldown"
		forceDueRecheck(t, f)
		if !f.service.processNextRecheck() {
			t.Fatal("recheck did not run")
		}
		check := currentRecheck(t, f)
		if round == 1 && (check.State != "pending" || check.Round != 2 || check.NextCheckAt == nil || check.NextCheckAt.Sub(first.CompletedAt) != 30*time.Minute) {
			t.Fatalf("first cleanup consumed second round: %+v", check)
		}
		if round == 2 && (check.State != "passed" || check.Round != 2 || check.NextCheckAt != nil) {
			t.Fatalf("second cleanup did not complete: %+v", check)
		}
	}
	if f.clearCalls != 2 || f.loginCalls != 1 || f.applyCalls != 1 || f.state(t).State != store.RecoveryCompleted {
		t.Fatalf("follow-up changed credential history: clears=%d login=%d apply=%d", f.clearCalls, f.loginCalls, f.applyCalls)
	}
	passed := currentRecheck(t, f)
	var tasksBefore, tasksAfter int
	if err := f.db.QueryRow(`SELECT count(*) FROM account_recovery_tasks`).Scan(&tasksBefore); err != nil {
		t.Fatal(err)
	}
	f.tempUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	f.tempReason = "new cooldown after both rechecks"
	f.service.scanSub2Accounts()
	if !f.service.processNextTempCleanup() {
		t.Fatal("normal scan missed new cooldown after passed rechecks")
	}
	if err := f.db.QueryRow(`SELECT count(*) FROM account_recovery_tasks`).Scan(&tasksAfter); err != nil {
		t.Fatal(err)
	}
	if check := currentRecheck(t, f); check != passed || tasksAfter != tasksBefore || f.clearCalls != 3 || f.loginCalls != 1 || f.applyCalls != 1 {
		t.Fatalf("normal cleanup rewrote completed history: check=%+v tasks=%d/%d clears=%d login=%d apply=%d", check, tasksAfter, tasksBefore, f.clearCalls, f.loginCalls, f.applyCalls)
	}
}

func TestSub2TempUnschedulableRecheckDefersUntilAutomaticEnabled(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.process(f.task)
	f.tempUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	f.tempReason = "fixture cooldown"
	f.service.autoRecovery.Store(false)
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	if check := currentRecheck(t, f); check.State != "pending" || check.Round != 1 || f.clearCalls != 0 {
		t.Fatalf("disabled cleanup advanced: state=%s round=%d clears=%d", check.State, check.Round, f.clearCalls)
	}
	f.service.autoRecovery.Store(true)
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	if check := currentRecheck(t, f); check.State != "pending" || check.Round != 2 || f.clearCalls != 1 {
		t.Fatalf("enabled cleanup did not resume: state=%s round=%d clears=%d", check.State, check.Round, f.clearCalls)
	}
}

func TestSub2TempUnschedulableRecheckRetainsOtherBlockers(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	until := time.Now().UTC().Add(20 * time.Minute).Truncate(time.Second)
	f.tempUntil, f.rateLimitResetAt = until.Format(time.RFC3339), until.Format(time.RFC3339)
	f.tempReason = "fixture cooldown"
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	check := currentRecheck(t, f)
	if check.State != "pending" || check.Round != 1 || check.NextCheckAt == nil || check.NextCheckAt.Before(until) || f.clearCalls != 1 || f.tempUntil != nil || f.rateLimitResetAt == nil {
		t.Fatalf("global limit lost: state=%s round=%d next=%v clears=%d", check.State, check.Round, check.NextCheckAt, f.clearCalls)
	}
	f.rateLimitResetAt = nil
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	if check := currentRecheck(t, f); check.Round != 2 || f.clearCalls != 1 || f.loginCalls != 1 || f.applyCalls != 1 {
		t.Fatalf("resolved limit repeated cleanup: round=%d clears=%d login=%d apply=%d", check.Round, f.clearCalls, f.loginCalls, f.applyCalls)
	}
}

func TestSub2TempUnschedulableRecheckRejectsChangedProbeContext(t *testing.T) {
	for _, change := range []string{"pause", "new_cooldown", "version", "binding", "auto_disabled", "off_on", "scope_change", "error"} {
		t.Run(change, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			f.service.autoRecovery.Store(true)
			f.service.process(f.task)
			f.tempUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
			f.tempReason = "fixture cooldown"
			base := f.service.sub2.client.Transport
			f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
				response, err := base.RoundTrip(r)
				if r.URL.Path == "/admin/accounts/901/probe" {
					switch change {
					case "version":
						// Simulate an external writer; normal login correctly rejects
						// writes while this process holds the account lease.
						if _, err := f.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at,finished_at) VALUES(?,'success',1,2)`, f.account.ID); err != nil {
							t.Fatal(err)
						}
					case "binding":
						if _, err := f.db.Exec(`UPDATE sub2_imports SET operation_id='replacement' WHERE account_id=?`, f.account.ID); err != nil {
							t.Fatal(err)
						}
					case "auto_disabled":
						f.service.autoRecovery.Store(false)
					case "off_on":
						for _, enabled := range []bool{false, true} {
							if err := f.service.saveRecoverySetting(context.Background(), enabled); err != nil {
								t.Fatal(err)
							}
						}
					case "scope_change":
						if err := f.store.SetInspectionScope(context.Background(), f.service.sub2.destinationKey, store.InspectionScope{Mode: "auto"}); err != nil {
							t.Fatal(err)
						}
					default:
						f.mu.Lock()
						switch change {
						case "pause":
							f.schedule = false
						case "new_cooldown":
							f.tempUntil = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
						case "error":
							f.detailStatus, f.detailError = "error", "fixture concurrent failure"
						}
						f.mu.Unlock()
					}
				}
				return response, err
			})
			forceDueRecheck(t, f)
			f.service.processNextRecheck()
			check := currentRecheck(t, f)
			if f.clearCalls != 0 || check.Round != 1 || f.loginCalls != 1 || f.applyCalls != 1 {
				t.Fatalf("stale probe cleared or advanced: clears=%d round=%d login=%d apply=%d", f.clearCalls, check.Round, f.loginCalls, f.applyCalls)
			}
		})
	}
}

func TestSub2TempUnschedulableRecheckDoesNotReplayAmbiguousDelete(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	f.tempUntil = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	f.tempReason = "fixture cooldown"
	f.clearReplyLostOnce = true
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	if f.clearCalls != 1 || f.tempUntil != nil {
		t.Fatalf("ambiguous delete replayed: clears=%d", f.clearCalls)
	}
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	if f.clearCalls != 1 || f.loginCalls != 1 || f.applyCalls != 1 {
		t.Fatalf("next round replayed cleanup: clears=%d login=%d apply=%d", f.clearCalls, f.loginCalls, f.applyCalls)
	}
}

func TestSub2TempUnschedulableRecheckModelResidue(t *testing.T) {
	for _, scenario := range []string{"probe_model", "other_model", "expired", "malformed"} {
		t.Run(scenario, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			f.service.autoRecovery.Store(true)
			f.service.process(f.task)
			until := time.Now().Add(time.Hour)
			key := store.AccountCheckModel
			if scenario == "other_model" {
				key = "other-model"
			}
			if scenario == "expired" {
				until = time.Now().Add(-time.Hour)
			}
			limit := tempLimit(until)
			if scenario == "malformed" {
				limit["rate_limit_reset_at"] = "bad"
			}
			f.modelRateLimits = map[string]any{key: limit}
			f.tempUntil, f.tempReason = time.Now().Add(10*time.Minute).Format(time.RFC3339), "fixture cooldown"
			f.clearKeepsModels = true
			forceDueRecheck(t, f)
			f.service.processNextRecheck()
			check := currentRecheck(t, f)
			wantRound := 1
			if scenario == "other_model" || scenario == "expired" {
				wantRound = 2
			}
			if f.clearCalls != 1 || f.tempUntil != nil || check.Round != wantRound {
				t.Fatalf("partial result misclassified: clears=%d temp=%v round=%d/%d", f.clearCalls, f.tempUntil, check.Round, wantRound)
			}
			if scenario == "other_model" && !strings.Contains(check.LastError, "部分模型限制仍存在") {
				t.Fatal("partial success hidden")
			}
			if scenario == "probe_model" && (check.NextCheckAt == nil || check.NextCheckAt.Before(until.Truncate(time.Second))) {
				t.Fatal("model deadline ignored")
			}
			forceDueRecheck(t, f)
			f.service.processNextRecheck()
			if f.clearCalls != 1 || f.loginCalls != 1 || f.applyCalls != 1 {
				t.Fatal("model residue triggered a new write")
			}
		})
	}
}
