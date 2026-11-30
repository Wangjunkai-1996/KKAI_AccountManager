package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/probe"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestInspectionAutoConfirmsPurposeBeforePaidRecovery(t *testing.T) {
	for _, outcome := range []string{"free", "terminal", "paid"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			f := newMonitorFixture(t)
			seedPendingInspection(t, f)
			f.service.checkLoginProxy = func(context.Context, string) (login.ProxyCheckResult, error) {
				return login.ProxyCheckResult{Reachable: true, Mode: "direct"}, nil
			}
			if err := f.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
				t.Fatal(err)
			}
			if !f.service.processNextInspection() {
				t.Fatal("automatic purpose review not queued")
			}
			work, err := f.store.ClaimPlanConfirmation(ctx, true)
			if err != nil || work == nil || work.Trigger != "inspection" {
				t.Fatalf("work=%+v err=%v", work, err)
			}
			f.service.loginWithProxies = func(ctx context.Context, email, _, _, _, _ string) (*login.LoginResult, error) {
				f.loginCalls++
				if !login.IsSingleAttempt(ctx) {
					t.Fatal("not a bounded normal attempt")
				}
				if outcome == "terminal" {
					return nil, &recoveryOperationError{Code: "account_deactivated", HTTPStatus: 403, RequiresAction: true}
				}
				plan, workspace := "free", "personal"
				if outcome == "paid" {
					plan, workspace = "plus", "workspace"
				}
				return &login.LoginResult{Email: email, PlanType: plan, ChatGPTAccountID: workspace, AccessToken: "fixture-current", RefreshToken: "fixture-refresh"}, nil
			}
			confirmation := newPlanConfirmationService(f.store, f.service)
			defer confirmation.Stop()
			if err = f.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "observe"}); err != nil {
				t.Fatal(err)
			}
			confirmation.execute(*work)
			if f.loginCalls != 0 {
				t.Fatal("paused confirmation logged in")
			}
			if err = f.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
				t.Fatal(err)
			}
			resumed, err := f.store.ClaimPlanConfirmation(ctx, true)
			if err != nil || resumed == nil || resumed.ID != work.ID {
				t.Fatalf("resume: %+v %v", resumed, err)
			}
			work = resumed
			confirmation.execute(*work)
			if f.loginCalls != 1 || f.applyCalls != 0 || confirmation.paused.Load() {
				t.Fatalf("calls login=%d apply=%d paused=%v", f.loginCalls, f.applyCalls, confirmation.paused.Load())
			}
			finding := f.service.inspectErrorDetail(ctx, 901)
			want := map[string]string{"free": "free", "terminal": "retire", "paid": "normal"}[outcome]
			if finding.Category != want {
				t.Fatalf("classification=%+v want=%s", finding, want)
			}
			if err = f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance, ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}, ErrorIDs: []int64{901}, Findings: []store.InspectionFinding{finding}}); err != nil {
				t.Fatal(err)
			}
			if outcome != "paid" && !f.service.processNextInspection() {
				t.Fatal("confirmed result did not enter cleanup")
			}
			if next, err := f.store.ClaimPlanConfirmation(ctx, true); err != nil || next != nil {
				t.Fatalf("duplicate OAuth task=%+v err=%v", next, err)
			}
		})
	}
}

func preparedPaidInspection(t *testing.T, observerFirst bool) (*recoveryFixture, store.PlanConfirmationWork) {
	t.Helper()
	ctx := context.Background()
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	f.service.checkLoginProxy = func(context.Context, string) (login.ProxyCheckResult, error) {
		return login.ProxyCheckResult{Reachable: true, Mode: "direct"}, nil
	}
	if err := f.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	if !f.service.processNextInspection() {
		t.Fatal("confirmation not queued")
	}
	work, err := f.store.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil {
		t.Fatalf("confirmation: %+v %v", work, err)
	}
	confirmation := newPlanConfirmationService(f.store, f.service)
	t.Cleanup(confirmation.Stop)
	confirmation.execute(*work)
	if f.loginCalls != 1 || confirmation.paused.Load() {
		t.Fatalf("confirmation failed: login=%d paused=%v", f.loginCalls, confirmation.paused.Load())
	}
	if observerFirst {
		finding := f.service.inspectErrorDetail(ctx, 901)
		if err = f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance,
			ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}, ErrorIDs: []int64{901}, Findings: []store.InspectionFinding{finding}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = f.db.Exec(`UPDATE sub2_inspection_findings SET next_retry_at=0 WHERE current=1`); err != nil {
		t.Fatal(err)
	}
	f.service.checker.runProbe = func(context.Context, string, string, string) probe.Result {
		return probe.Result{Outcome: "ok", HTTPStatus: http.StatusOK, RequestAttempted: true}
	}
	return f, *work
}

func confirmedPaidInspection(t *testing.T, observerFirst bool) (*recoveryFixture, store.PlanConfirmationWork) {
	t.Helper()
	f, work := preparedPaidInspection(t, observerFirst)
	if !f.service.processNextInspection() {
		t.Fatal("paid confirmation not handed off")
	}
	task, found, err := f.store.GetActiveAccountRecoveryTaskForDestination(context.Background(), f.account.ID, "fixture")
	if err != nil || !found || task.ResultCredentialAttemptID == 0 || task.BindingSnapshot == nil || task.BindingSnapshot.InspectionPlanItemID != work.ID {
		t.Fatalf("missing saved checkpoint: %+v %v", task, err)
	}
	f.task = task
	return f, work
}

func TestInspectionPaidConfirmationUsesSavedResult(t *testing.T) {
	for _, observerFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "worker_first", true: "observer_first"}[observerFirst], func(t *testing.T) {
			f, _ := confirmedPaidInspection(t, observerFirst)
			if !f.service.processNextRecovery() {
				t.Fatal("saved checkpoint was not processed")
			}
			task := f.state(t)
			if task.State != store.RecoveryCompleted || f.loginCalls != 1 || f.refreshCalls != 0 || f.applyCalls != 1 || !f.schedule {
				t.Fatalf("did not finish original target using the same OAuth: state=%s code=%s stage=%s login=%d refresh=%d apply=%d scheduled=%v", task.State, task.ErrorCode, task.FailureStage, f.loginCalls, f.refreshCalls, f.applyCalls, f.schedule)
			}
			var checks int
			if err := f.db.QueryRow(`SELECT COUNT(*) FROM account_checks`).Scan(&checks); err != nil || checks != 0 {
				t.Fatalf("new local token probe was used as the remote repair gate: %d %v", checks, err)
			}
			healthy := store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance,
				ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}}
			if err := f.store.RecordInspectionInventory(context.Background(), healthy); err != nil {
				t.Fatal(err)
			}
			for round := 0; round < 2; round++ {
				forceDueRecheck(t, f)
				if !f.service.processNextRecheck() {
					t.Fatalf("delayed verification %d did not run", round+1)
				}
			}
			healthy.ObservedAt = time.Now()
			if err := f.store.RecordInspectionInventory(context.Background(), healthy); err != nil {
				t.Fatal(err)
			}
			if count, err := f.store.InspectionVerifiedCount(context.Background(), "fixture"); err != nil || count != 1 {
				t.Fatalf("missing two-round verification: %d %v", count, err)
			}
			if f.loginCalls != 1 || f.applyCalls != 1 {
				t.Fatalf("recheck repeated OAuth/write: login=%d apply=%d", f.loginCalls, f.applyCalls)
			}
		})
	}
}

func TestInspectionPaidConfirmationHonorsRemoteChangeBeforeWrite(t *testing.T) {
	for _, change := range []string{"operator_pause", "already_healthy", "uppercase_healthy", "workspace", "marker", "scope"} {
		t.Run(change, func(t *testing.T) {
			f, _ := confirmedPaidInspection(t, false)
			switch change {
			case "operator_pause":
				f.detailStatus, f.schedule = "active", false
			case "already_healthy":
				f.detailStatus, f.schedule = "active", true
			case "uppercase_healthy":
				f.detailStatus, f.schedule = "ACTIVE", true
			case "workspace":
				f.detailWorkspace = "replacement-workspace"
			case "marker":
				f.detailOperation = "replacement-operation"
			case "scope":
				if err := f.store.SetInspectionScope(context.Background(), "fixture", store.InspectionScope{Mode: "observe"}); err != nil {
					t.Fatal(err)
				}
			}
			f.service.processNextRecovery()
			if f.loginCalls != 1 || f.applyCalls != 0 || f.testCalls != 0 || len(f.events) != 0 {
				t.Fatalf("changed target received a write/probe: login=%d apply=%d probe=%d events=%v", f.loginCalls, f.applyCalls, f.testCalls, f.events)
			}
			if change == "already_healthy" || change == "uppercase_healthy" {
				got := f.state(t)
				if got.State != store.RecoveryCanceled || got.ErrorCode != "remote_recovered" || !f.schedule {
					t.Fatalf("healthy target was not left serving: %+v", got)
				}
			}
		})
	}
}

func TestInspectionPaidConfirmationRestartBeforeWrite(t *testing.T) {
	f, _ := confirmedPaidInspection(t, true)
	ctx := context.Background()
	if _, err := f.store.ClaimAccountRecoveryTask(ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RecoverAccountRecoveryTasks(ctx); err != nil {
		t.Fatal(err)
	}
	queued, created, err := f.service.enqueue(ctx, f.account.ID)
	if err != nil || created || queued.ID != f.task.ID {
		t.Fatalf("old remote marker rejected the exact completed confirmation after restart: %+v %v", queued, err)
	}
	if !f.service.processNextRecovery() {
		t.Fatal("restart resume did not run")
	}
	got := f.state(t)
	if got.State != store.RecoveryCompleted || f.loginCalls != 1 || f.applyCalls != 1 || !f.schedule {
		t.Fatalf("restart repeated login or lost checkpoint: %+v login=%d apply=%d", got, f.loginCalls, f.applyCalls)
	}
}

func TestInspectionPaidConfirmationRejectsChangedHandoffIdentity(t *testing.T) {
	for _, change := range []string{"marker", "workspace", "email"} {
		t.Run(change, func(t *testing.T) {
			f, _ := preparedPaidInspection(t, false)
			switch change {
			case "marker":
				f.detailOperation = "replacement-operation"
			case "workspace":
				f.detailWorkspace = "replacement-workspace"
			case "email":
				f.detailEmail = "another@example.test"
			}
			f.service.processNextInspection()
			if task, found, err := f.store.GetActiveAccountRecoveryTaskForDestination(context.Background(), f.account.ID, "fixture"); err != nil || found {
				t.Fatalf("changed identity received handoff: %+v %v", task, err)
			}
			if f.loginCalls != 1 || f.applyCalls != 0 || len(f.events) != 0 {
				t.Fatal("changed target received OAuth or remote writes")
			}
		})
	}
}

func TestInspectionPaidConfirmationLostApplyReceipt(t *testing.T) {
	f, _ := confirmedPaidInspection(t, true)
	f.applyReplyLostOnce = true
	if !f.service.processNextRecovery() {
		t.Fatal("saved checkpoint was not processed")
	}
	failed := f.state(t)
	if failed.State != store.RecoveryUnknown || !failed.Resumable || f.applyCalls != 1 || f.loginCalls != 1 {
		t.Fatalf("lost receipt not retained: %+v apply=%d login=%d", failed, f.applyCalls, f.loginCalls)
	}
	// A fresh detail acknowledges the exact task/version before resuming.
	if got := f.service.inspectErrorDetail(context.Background(), 901); got.Reason != "status_changed" {
		t.Fatalf("fresh receipt did not observe active target: %+v", got)
	}
	queued, created, err := f.service.enqueue(context.Background(), f.account.ID)
	if err != nil || created || queued.ID != failed.ID {
		t.Fatalf("receipt recovery did not reuse task: %+v %v", queued, err)
	}
	if !f.service.processNextRecovery() {
		t.Fatal("checkpoint resume did not run")
	}
	got := f.state(t)
	if got.State != store.RecoveryCompleted || f.applyCalls != 1 || f.loginCalls != 1 || !f.schedule {
		t.Fatalf("receipt recovery repeated OAuth/write: %+v apply=%d login=%d", got, f.applyCalls, f.loginCalls)
	}
}
