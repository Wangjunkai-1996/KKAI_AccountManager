package main

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func seedPendingInspection(t *testing.T, f *recoveryFixture) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.db.Exec("UPDATE accounts SET sub2_policy='unknown' WHERE id=?", f.account.ID); err != nil {
		t.Fatal(err)
	}
	finding := f.service.inspectErrorDetail(ctx, 901)
	if finding.Category != "plus" || finding.State != "pending" {
		t.Fatalf("classification: %+v", finding)
	}
	if err := f.store.RecordInspectionInventory(ctx, store.InspectionInventory{
		Destination: "fixture", Instance: f.service.monitorState.MonitorInstance, ObservedAt: time.Now(), Complete: true,
		RemoteIDs: []int64{901}, ErrorIDs: []int64{901}, Findings: []store.InspectionFinding{finding},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.saveRecoverySetting(ctx, true); err != nil {
		t.Fatal(err)
	}
	f.service.setInspectionStorageHealthy(true)
}

func pilotInspection(t *testing.T, f *recoveryFixture) {
	t.Helper()
	if err := f.store.SetInspectionScope(context.Background(), "fixture", store.InspectionScope{Mode: "pilot", Category: "plus", RemoteID: 901}); err != nil {
		t.Fatal(err)
	}
}

func TestInspectionWorkDefaultObserveAndCheckHandoff(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	if f.service.processNextInspection() {
		t.Fatal("observe scope claimed work")
	}
	a, _ := f.store.GetAccountByID(ctx, f.account.ID)
	if a.Sub2Policy != "unknown" {
		t.Fatal("observe scope corrected eligibility")
	}
	pilotInspection(t, f)
	if !f.service.processNextInspection() {
		t.Fatal("pilot did not claim work")
	}
	a, _ = f.store.GetAccountByID(ctx, f.account.ID)
	if a.Sub2Policy != "eligible" {
		t.Fatal("matching current paid evidence did not correct eligibility")
	}
	work, err := f.store.ClaimAccountCheck(ctx)
	if err != nil || work == nil {
		t.Fatalf("normal check not queued: %v", err)
	}
	f.service.checker.process(work)
	// A normal callback can enqueue before the inspection's next review.
	task, found, err := f.store.GetActiveAccountRecoveryTaskForDestination(ctx, f.account.ID, "fixture")
	if err != nil || !found {
		t.Fatalf("normal recovery not queued: %v", err)
	}
	rows, err := f.store.ListInspectionFindings(ctx, "fixture")
	if err != nil || len(rows) != 1 || rows[0].OwnerTaskID != task.ID || rows[0].TaskState != "queued" {
		t.Fatalf("callback did not attach owner immediately: %+v %v", rows, err)
	}
	// The normal recovery may run and the inventory may become healthy before
	// another inspection worker turn or an artificially shortened retry timer.
	if !f.service.processNextRecovery() {
		t.Fatal("normal task was not processed")
	}
	healthy := store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance, ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}}
	if err = f.store.RecordInspectionInventory(ctx, healthy); err != nil {
		t.Fatal(err)
	}
	f.task = task
	for round := 1; round <= 2; round++ {
		forceDueRecheck(t, f)
		if !f.service.processNextRecheck() {
			t.Fatalf("delayed round %d did not run", round)
		}
	}
	healthy.ObservedAt = time.Now()
	if err = f.store.RecordInspectionInventory(ctx, healthy); err != nil {
		t.Fatal(err)
	}
	if n, err := f.store.InspectionVerifiedCount(ctx, "fixture"); n != 1 || err != nil {
		t.Fatalf("verified owner count %d, err %v", n, err)
	}
	snapshot, _, err := f.service.inspectionSnapshot(ctx)
	if err != nil || len(snapshot.Findings) != 0 || len(snapshot.RecoveryHistory) != 1 {
		t.Fatalf("verified target missing from history: %+v %v", snapshot, err)
	}
	history := f.service.inspectionRows(ctx, snapshot.RecoveryHistory)
	if history[0].Current || history[0].State != "verified" || history[0].OwnerTaskID != task.ID {
		t.Fatalf("wrong recovery history: %+v", history)
	}
	if f.service.processNextInspection() {
		t.Fatal("verified finding reopened")
	}

}

func TestInspectionWorkNormalRecoveryAndWorkspaceFence(t *testing.T) {
	for _, scenario := range []string{"same_workspace", "wrong_workspace", "switch_off_after_login"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f := newRecoveryFixture(t, false)
			seedPendingInspection(t, f)
			pilotInspection(t, f)
			if !f.service.processNextInspection() {
				t.Fatal("no correction")
			}
			original := f.service.loginWithProxies
			f.service.loginWithProxies = func(ctx context.Context, a, b, c, d, e string) (*login.LoginResult, error) {
				result, err := original(ctx, a, b, c, d, e)
				if scenario == "wrong_workspace" {
					result.ChatGPTAccountID, result.PlanType = "personal", "free"
				}
				if scenario == "switch_off_after_login" {
					if err := f.service.saveRecoverySetting(ctx, false); err != nil {
						t.Fatal(err)
					}
				}
				return result, err
			}
			if !f.service.processNextRecovery() {
				t.Fatal("no recovery task")
			}
			current, err := f.store.GetAccountByID(ctx, f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "same_workspace" {
				task := f.state(t)
				if task.State != store.RecoveryCompleted || f.loginCalls != 1 || f.applyCalls != 1 {
					t.Fatalf("recovery failed: state=%s code=%s login=%d apply=%d", task.State, task.ErrorCode, f.loginCalls, f.applyCalls)
				}
				if task.BindingSnapshot == nil || task.BindingSnapshot.ExpectedWorkspace != "workspace" {
					t.Fatal("target was not frozen")
				}
				if f.service.inspectionSummary().Counts.Verified != 0 {
					t.Fatal("initial success reported as delayed verification")
				}
			} else {
				if f.applyCalls != 0 {
					t.Fatal("blocked scope wrote credentials")
				}
				if scenario == "wrong_workspace" && (current.CredentialVersion != f.account.CredentialVersion || current.ChatGPTAccountID != "workspace") {
					t.Fatal("wrong workspace polluted primary credential")
				}
			}
		})
	}
}

func TestInspectionWorkScopePersistsAfterHealthyObservation(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t, false)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	if err := f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance,
		ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "observe"}); err != nil {
		t.Fatal(err)
	}
	b, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if f.service.inspectionBindingGate(ctx, b) == nil {
		t.Fatal("healthy archival bypassed scope")
	}
	if err := f.service.applyCredentials(ctx, f.task, b, recoveryOAuthCredentials{}); err == nil {
		t.Fatal("apply bypassed scope")
	}
	if err := f.service.setSchedulable(ctx, 901, true); err == nil {
		t.Fatal("schedule bypassed scope")
	}
	if f.applyCalls != 0 {
		t.Fatal("out-of-scope write")
	}
}

func TestInspectionWorkOfficialTerminalRetainsRemoteRecord(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t, false)
	b := recordFixtureInspection(t, f, false)
	before := len(f.methods)
	event := store.LifecycleEvent{Source: "official", Status: "deactivated", Code: "account_disabled",
		DedupeKey: b.OfficialCleanupEvidenceKey(f.account.CredentialVersion)}
	if err := f.store.MarkOfficialUnavailable(ctx, f.account.ID, f.account.CredentialVersion, b, event); err != nil {
		t.Fatal(err)
	}
	b, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
	if err != nil || b.State != "imported" {
		t.Fatalf("terminal inspection queued deletion: %s %v", b.State, err)
	}
	if allowed, err := f.store.HasOfficialSub2CleanupEvidence(ctx, b); err != nil || allowed {
		t.Fatalf("inspection granted deletion: %v %v", allowed, err)
	}
	_ = f.service.sub2.deleteDeletedAccount(ctx, f.account.ID, f.account.CredentialVersion)
	if len(f.methods) != before {
		t.Fatal("terminal inspection attempted remote mutation")
	}
}

func TestInspectionWorkScopeClosedBeforeCheck(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	if !f.service.processNextInspection() {
		t.Fatal("check was not queued")
	}
	if err := f.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "observe"}); err != nil {
		t.Fatal(err)
	}
	work, err := f.store.ClaimAccountCheck(ctx)
	if err != nil || work == nil {
		t.Fatal(err)
	}
	f.service.checker.process(work)
	_, checks, err := f.store.GetAccountCheckBatch(ctx, work.Batch.ID)
	if err != nil || len(checks) != 1 || checks[0].State != "canceled" {
		t.Fatalf("closed scope check result: %+v %v", checks, err)
	}
	if _, found, err := f.store.GetActiveAccountRecoveryTaskForDestination(ctx, f.account.ID, "fixture"); err != nil || found {
		t.Fatalf("closed scope enqueued recovery: %v %v", found, err)
	}
}
