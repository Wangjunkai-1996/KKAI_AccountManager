package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestInspectionDispositionMigratesScopeWithoutResuming(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_, err := s.db.Exec(`DROP TABLE sub2_inspection_scope;
 CREATE TABLE sub2_inspection_scope(destination TEXT PRIMARY KEY, mode TEXT NOT NULL CHECK(mode IN ('observe','pilot','category')), category TEXT NOT NULL, remote_id INTEGER NOT NULL);
 INSERT INTO sub2_inspection_scope VALUES ('paused','observe','',0),('limited','pilot','plus',91);`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.migrateSub2Inspection(); err != nil {
		t.Fatal(err)
	}
	for dest, want := range map[string]InspectionScope{"paused": {Mode: "observe"}, "limited": {Mode: "pilot", Category: "plus", RemoteID: 91}} {
		scope, err := s.GetInspectionScope(ctx, dest)
		if err != nil || scope != want {
			t.Fatalf("migrated %s: %+v, %v", dest, scope, err)
		}
	}
	if err := s.SetInspectionScope(ctx, "paused", InspectionScope{Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	scope, err := s.GetInspectionScope(ctx, "paused")
	if err != nil || scope.Mode != "auto" {
		t.Fatalf("explicit automatic scope: %+v, %v", scope, err)
	}
}

func TestInspectionDispositionUsesFreshInstanceAndPreservesIntent(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	aid := checkTestAccount(t, s, "disposition")
	b, err := s.GetSub2Import(ctx, "test", aid)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	f := InspectionFinding{RemoteID: b.Sub2AccountID, AccountID: aid, Binding: &b, Category: "terminal", State: "terminal", Reason: "local_discarded"}
	snap := InspectionInventory{Destination: "test", Instance: "live", ObservedAt: now, Complete: true, RemoteIDs: []int64{b.Sub2AccountID}, ErrorIDs: []int64{b.Sub2AccountID}, Findings: []InspectionFinding{f}}
	if err := s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err = s.SetInspectionScope(ctx, "test", InspectionScope{Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE sub2_inspection_findings SET operation_state='unknown' WHERE destination='test' AND remote_id=?", b.Sub2AccountID); err != nil {
		t.Fatal(err)
	}
	snap.Findings[0].Category, snap.Findings[0].State = "retire", "pending"
	snap.ObservedAt = now.Add(time.Millisecond)
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		instance string
		at       time.Time
	}{{"previous", now}, {"live", now.Add(time.Hour)}} {
		if claim, err := s.ClaimInspectionFinding(ctx, "test", test.at, test.instance); err != nil || claim != nil {
			t.Fatalf("stale instance or inventory claimed: %+v %v", claim, err)
		}
	}
	claim, err := s.ClaimInspectionFinding(ctx, "test", snap.ObservedAt, "live")
	if err != nil || claim == nil || claim.Generation != 2 {
		t.Fatalf("fresh reclassification could not take over an unresolved prior write: %+v %v", claim, err)
	}
	if _, err = s.db.Exec(`INSERT INTO account_lifecycle_events(email,source,status,dedupe_key,observed_at) VALUES('fixture@example.test','inspection_retirement','authorized','disposition',1);
 INSERT INTO sub2_inspection_retirements(event_id,finding_id,phase,reason) VALUES(last_insert_rowid(),?,'completed','remote_not_found')`, claim.ID); err != nil {
		t.Fatal(err)
	}
	b.State = "cleanup_pending"
	snap.ObservedAt = now.Add(2 * time.Millisecond)
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListInspectionFindings(ctx, "test")
	if err != nil || len(rows) != 1 || rows[0].ID != claim.ID || rows[0].Binding.State != "cleanup_pending" {
		t.Fatalf("intent changed generation on its own binding transition: %+v %v", rows, err)
	}
	snap.RemoteIDs, snap.ErrorIDs, snap.Findings = nil, nil, nil
	snap.ObservedAt = now.Add(3 * time.Millisecond)
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	got, err := s.LastInspectionInventory(ctx, "test")
	if err != nil || len(got.Findings) != 0 || len(got.UnresolvedWrites) != 1 || len(got.RetirementHistory) != 1 {
		t.Fatalf("lost distinct manifest, cleanup or write history: %+v %v", got, err)
	}
	history := got.RetirementHistory[0]
	if history.Current || history.CleanupState != "completed" || history.CleanupReason != "remote_not_found" || history.ObservationReason != "local_discarded" {
		t.Fatalf("archived cleanup lost evidence: %+v", history)
	}
}

func TestInspectionInventoryPartialRestartAndRecurrence(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	start := time.Now().UTC()
	initial := InspectionInventory{Destination: "destination", Instance: "first", ObservedAt: start, Complete: true, RemoteIDs: []int64{20, 10}, ErrorIDs: []int64{20, 10}}
	if err := s.RecordInspectionInventory(ctx, initial); err != nil {
		t.Fatal(err)
	}
	findings, err := s.ListInspectionFindings(ctx, "destination")
	if err != nil || len(findings) != 2 || findings[0].Reason != "detail_unavailable" {
		t.Fatalf("findings: %+v, %v", findings, err)
	}
	partial := InspectionInventory{Destination: "destination", Instance: "first", ObservedAt: start.Add(time.Second), FailureCode: "page_unavailable", RemoteIDs: []int64{10}}
	if err := s.RecordInspectionInventory(ctx, partial); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordInspectionInventory(ctx, initial); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("old attempt: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	stored, err := reopened.LastInspectionInventory(ctx, "destination")
	if err != nil || stored.Complete || stored.LastCompleteAt == nil || !stored.LastCompleteAt.Equal(start) || !slices.Equal(stored.LastCompleteErrorIDs, []int64{10, 20}) {
		t.Fatalf("inventory after restart: %+v %v", stored, err)
	}
	findings, err = reopened.ListInspectionFindings(ctx, "destination")
	if err != nil || len(findings) != 2 {
		t.Fatalf("partial lost findings: %+v %v", findings, err)
	}
	initial.Instance = "second"
	initial.ObservedAt = start.Add(2 * time.Second)
	initial.ErrorIDs = []int64{20}
	if err := reopened.RecordInspectionInventory(ctx, initial); err != nil {
		t.Fatal(err)
	}
	initial.ObservedAt = start.Add(3 * time.Second)
	initial.ErrorIDs = []int64{10, 20}
	if err := reopened.RecordInspectionInventory(ctx, initial); err != nil {
		t.Fatal(err)
	}
	findings, err = reopened.ListInspectionFindings(ctx, "destination")
	if err != nil || len(findings) != 2 || findings[0].Generation != 2 || findings[1].Generation != 1 {
		t.Fatalf("recurrence: %+v %v", findings, err)
	}
	initial.ObservedAt = start.Add(4 * time.Second)
	initial.RemoteIDs = []int64{10, 10}
	if err := reopened.RecordInspectionInventory(ctx, initial); err == nil {
		t.Fatal("duplicate inventory accepted")
	}
}

func TestInspectionBindingScopeSurvivesHealthyObservation(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	const destination = "fixture"
	row, err := s.db.Exec(`INSERT INTO sub2_imports(destination_key,account_id,operation_id,idempotency_key,payload_cipher,state,create_acknowledged,sub2_account_id,created_at,updated_at) VALUES(?,42,'op','fixture-key',X'','imported',1,90,1,1)`, destination)
	if err != nil {
		t.Fatal(err)
	}
	id, err := row.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	b := Sub2Import{ID: id, AccountID: 42, OperationID: "op", DestinationKey: destination, Sub2AccountID: 90}
	f := InspectionFinding{AccountID: 42, RemoteID: 90, Binding: &b, TargetWorkspace: "original-workspace", Independent: true, State: "unverified", Reason: "workspace_unconfirmed"}
	ob := InspectionInventory{Destination: destination, Instance: "fixture", ObservedAt: time.Now().UTC(), Complete: true, RemoteIDs: []int64{90}, ErrorIDs: []int64{90}, Findings: []InspectionFinding{f}}
	if err := s.RecordInspectionInventory(ctx, ob); err != nil {
		t.Fatal(err)
	}
	ob.ObservedAt = ob.ObservedAt.Add(time.Second)
	ob.ErrorIDs, ob.Findings = nil, nil
	if err := s.RecordInspectionInventory(ctx, ob); err != nil {
		t.Fatal(err)
	}
	workspace, independent, err := s.GetInspectionBindingScope(ctx, b)
	if err != nil || !independent || workspace != "original-workspace" {
		t.Fatalf("scope=%q independent=%v err=%v", workspace, independent, err)
	}
	f.TargetWorkspace = "other-workspace"
	ob.ObservedAt = ob.ObservedAt.Add(time.Second)
	ob.ErrorIDs, ob.Findings = []int64{90}, []InspectionFinding{f}
	if err := s.RecordInspectionInventory(ctx, ob); err != nil {
		t.Fatal(err)
	}
	if _, held, err := s.GetInspectionBindingScope(ctx, b); !held || !errors.Is(err, ErrRecoveryBindingChanged) {
		t.Fatalf("contradictory scope must stay protected: held=%v err=%v", held, err)
	}
	if _, err := s.db.Exec(`UPDATE sub2_imports SET operation_id='replacement' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	_, independent, err = s.GetInspectionBindingScope(ctx, b)
	if err != nil || independent {
		t.Fatalf("superseded binding selected: %v %v", independent, err)
	}
	b.OperationID = "replacement"
	_, independent, err = s.GetInspectionBindingScope(ctx, b)
	if err != nil || independent {
		t.Fatalf("scope leaked to replacement: %v %v", independent, err)
	}
}

func TestInspectionScopeClaimCASAndEligibility(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	id := checkTestAccount(t, s, "scope")
	b, err := s.GetSub2Import(ctx, "test", id)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.GetAccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE accounts SET sub2_policy='unknown' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ob := InspectionInventory{Destination: "test", Instance: "fixture", ObservedAt: now, Complete: true, RemoteIDs: []int64{b.Sub2AccountID}, ErrorIDs: []int64{b.Sub2AccountID}, Findings: []InspectionFinding{
		{AccountID: id, RemoteID: b.Sub2AccountID, SourceVersion: a.CredentialVersion, Binding: &b, TargetWorkspace: "workspace", Category: "plus", State: "pending", Reason: "current_paid_workspace"},
	}}
	if err = s.RecordInspectionInventory(ctx, ob); err != nil {
		t.Fatal(err)
	}
	if work, err := s.ClaimInspectionFinding(ctx, "test", now); err != nil || work != nil {
		t.Fatalf("observe claim: %v %v", work, err)
	}
	if err = s.SetInspectionScope(ctx, "test", InspectionScope{Mode: "category", Category: "plus"}); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("expansion without pilot: %v", err)
	}
	if err = s.SetInspectionScope(ctx, "test", InspectionScope{Mode: "pilot", Category: "plus", RemoteID: b.Sub2AccountID}); err != nil {
		t.Fatal(err)
	}
	if ok, managed, err := s.InspectionBindingActionAllowed(ctx, b); !ok || !managed || err != nil {
		t.Fatalf("pilot scope: %v %v %v", ok, managed, err)
	}
	work, err := s.ClaimInspectionFinding(ctx, "test", now)
	if err != nil || work == nil {
		t.Fatalf("claim: %v %v", work, err)
	}
	if err = s.SetAutoRecoveryEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err = s.ApproveInspectionEligibility(ctx, *work); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("disable after claim: %v", err)
	}
	if err = s.SetAutoRecoveryEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err = s.ApproveInspectionEligibility(ctx, *work); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetAccountByID(ctx, id); err != nil || got.Sub2Policy != Sub2PolicyEligible {
		t.Fatalf("policy=%s err=%v", got.Sub2Policy, err)
	}
	next := now.Add(time.Minute)
	if err = s.SettleInspectionFinding(ctx, *work, "retry_wait", "dependency", &next, 0); err != nil {
		t.Fatal(err)
	}
	if work, err := s.ClaimInspectionFinding(ctx, "test", now); work != nil || err != nil {
		t.Fatalf("early retry: %v %v", work, err)
	}
	newer, err := s.ClaimInspectionFinding(ctx, "test", next)
	if newer == nil || err != nil {
		t.Fatalf("due retry: %v %v", newer, err)
	}
	if err = s.SettleInspectionFinding(ctx, *work, "completed", "stale_owner", nil, 0); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("old claimant: %v", err)
	}
	ob.ObservedAt = now.Add(2 * time.Minute)
	ob.ErrorIDs, ob.Findings = nil, nil
	if err = s.RecordInspectionInventory(ctx, ob); err != nil {
		t.Fatal(err)
	}
	if err = s.SettleInspectionFinding(ctx, *newer, "completed", "stale_owner", nil, 0); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("superseded claimant: %v", err)
	}
	var state string
	if err = s.db.QueryRow("SELECT task_state FROM sub2_inspection_findings WHERE id=?", newer.ID).Scan(&state); err != nil || state != "superseded" {
		t.Fatalf("archived running metadata: %s %v", state, err)
	}
}

func TestInspectionUnknownOperationBlocksSuccessor(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	f := InspectionFinding{RemoteID: 7, AccountID: 1, Category: "plus", State: "pending", Reason: "current_paid_workspace"}
	snap := InspectionInventory{Destination: "test", Instance: "fixture", ObservedAt: now, Complete: true, RemoteIDs: []int64{7}, ErrorIDs: []int64{7}, Findings: []InspectionFinding{f}}
	if err := s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err := s.SetInspectionScope(ctx, "test", InspectionScope{Mode: "pilot", Category: "plus", RemoteID: 7}); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimInspectionFinding(ctx, "test", now)
	if err != nil || work == nil {
		t.Fatalf("claim %v %v", work, err)
	}
	if err = s.SettleInspectionFinding(ctx, *work, "write_unknown", "unknown_receipt", nil, 0); err != nil {
		t.Fatal(err)
	}
	snap.ObservedAt = now.Add(time.Minute)
	snap.Findings[0].AccountID = 2
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if next, err := s.ClaimInspectionFinding(ctx, "test", snap.ObservedAt); err != nil || next != nil {
		t.Fatalf("successor %v %v", next, err)
	}
	inventory, err := s.LastInspectionInventory(ctx, "test")
	if err != nil || len(inventory.Findings) != 1 || len(inventory.UnresolvedWrites) != 1 ||
		inventory.Findings[0].ID == work.ID || inventory.UnresolvedWrites[0].ID != work.ID {
		t.Fatalf("historical receipt disappeared from inventory: %+v, %v", inventory, err)
	}
}

func TestInspectionPromotionRequiresLatestHealthyPilot(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	id := checkTestAccount(t, s, "verified")
	b, err := s.GetSub2Import(ctx, "test", id)
	if err != nil {
		t.Fatal(err)
	}
	account, err := s.GetAccountByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	f := InspectionFinding{AccountID: id, RemoteID: b.Sub2AccountID, SourceVersion: account.CredentialVersion, Binding: &b, TargetWorkspace: "workspace", Category: "plus", State: "pending", Reason: "same_workspace"}
	snap := InspectionInventory{Destination: "test", Instance: "instance", ObservedAt: at, Complete: true, RemoteIDs: []int64{f.RemoteID}, ErrorIDs: []int64{f.RemoteID}, Findings: []InspectionFinding{f}}
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	pilot := InspectionScope{Mode: "pilot", RemoteID: f.RemoteID, Category: "plus"}
	expand := InspectionScope{Mode: "category", Category: "plus"}
	if err = s.SetInspectionScope(ctx, "test", pilot); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimInspectionFinding(ctx, "test", at)
	if err != nil || work == nil {
		t.Fatalf("claim %+v %v", work, err)
	}
	task, _, err := s.CreateBoundAccountRecoveryTask(ctx, b, 0, true, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SettleInspectionFinding(ctx, *work, "retry_wait", "late_callback", &at, 0); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("late settlement dropped attached recovery: %v", err)
	}
	if _, err = s.db.Exec("UPDATE account_recovery_tasks SET state='completed',result_credential_attempt_id=? WHERE id=?", account.CredentialVersion, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("INSERT INTO account_recovery_rechecks(task_id,state,round,completed_at,updated_at) VALUES(?,'passed',2,?,?)", task.ID, at.UnixMilli(), at.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err = s.SetInspectionScope(ctx, "test", expand); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("pilot still in error: %v", err)
	}
	snap.ObservedAt = at.Add(time.Second)
	snap.Findings, snap.ErrorIDs = nil, nil
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if n, err := s.InspectionVerifiedCount(ctx, "test"); err != nil || n != 1 {
		t.Fatalf("verified=%d, err=%v", n, err)
	}
	if err = s.SetInspectionScope(ctx, "test", expand); err != nil {
		t.Fatal(err)
	}
	if err = s.SetInspectionScope(ctx, "test", pilot); err != nil {
		t.Fatal(err)
	}
	snap.ObservedAt = at.Add(2 * time.Second)
	snap.ErrorIDs, snap.Findings = []int64{f.RemoteID}, []InspectionFinding{f}
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if n, err := s.InspectionVerifiedCount(ctx, "test"); err != nil || n != 0 {
		t.Fatalf("recurrence verified=%d, err=%v", n, err)
	}
	if err = s.SetInspectionScope(ctx, "test", expand); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("old receipt expanded recurrence: %v", err)
	}
}

func TestInspectionUnknownOwnerVersionSurvivesInventory(t *testing.T) {
	ctx := context.Background()
	s, dir := testStore(t)
	accountID := checkTestAccount(t, s, "unknownowner")
	b, err := s.GetSub2Import(ctx, "test", accountID)
	if err != nil {
		t.Fatal(err)
	}
	account, err := s.GetAccountByID(ctx, accountID)
	if err != nil {
		t.Fatal(err)
	}
	f := InspectionFinding{AccountID: accountID, RemoteID: b.Sub2AccountID, Binding: &b, SourceVersion: account.CredentialVersion, Category: "plus", TargetWorkspace: "workspace", State: "pending", Reason: "current_paid_workspace"}
	snap := InspectionInventory{Destination: "test", Instance: "test", ObservedAt: time.Now().UTC(), Complete: true, RemoteIDs: []int64{b.Sub2AccountID}, ErrorIDs: []int64{b.Sub2AccountID}, Findings: []InspectionFinding{f}}
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	owner, _, err := s.CreateBoundAccountRecoveryTask(ctx, b, 0, true, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE sub2_inspection_findings SET operation_state='unknown' WHERE owner_task_id=?", owner.ID); err != nil {
		t.Fatal(err)
	}
	checkTestLogin(t, s, account.Email)
	result, err := s.GetAccountByID(ctx, accountID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE account_recovery_tasks SET result_credential_attempt_id=?,state='unknown' WHERE id=?", result.CredentialVersion, owner.ID); err != nil {
		t.Fatal(err)
	}
	snap.Findings[0].Category, snap.Findings[0].State, snap.Findings[0].SourceVersion = "normal", "observed", result.CredentialVersion
	snap.ObservedAt = snap.ObservedAt.Add(time.Second)
	if err = s.RecordInspectionInventory(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		reopen, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
		if err != nil {
			t.Fatal(err)
		}
		inv, err := reopen.LastInspectionInventory(ctx, "test")
		if err != nil || len(inv.Findings) != 1 || len(inv.UnresolvedWrites) != 1 {
			reopen.Close()
			t.Fatalf("inventory=%+v err=%v", inv, err)
		}
		row := inv.Findings[0]
		if row.Generation != 1 || row.SourceVersion != account.CredentialVersion || row.OwnerTaskID != owner.ID || row.ID != inv.UnresolvedWrites[0].ID || row.OperationState != "unknown" {
			reopen.Close()
			t.Fatalf("new observation replaced unresolved owner: %+v", row)
		}
		if err := reopen.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
