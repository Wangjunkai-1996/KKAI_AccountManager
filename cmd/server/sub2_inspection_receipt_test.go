package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestInspectionApplyLostReplyRestartAndReplacement(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t, false)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	if !f.service.processNextInspection() {
		t.Fatal("missing inspection")
	}
	f.applyReplyLostOnce = true
	if !f.service.processNextRecovery() {
		t.Fatal("missing recovery")
	}
	task := f.state(t)
	if task.BindingSnapshot == nil || task.BindingSnapshot.ApplyFindingID == 0 || task.ApplyDispatchedVersion <= 0 ||
		task.ApplyDispatchedVersion != task.ResultCredentialAttemptID || f.applyCalls != 1 {
		t.Fatal("dispatch was not frozen on the original task")
	}
	original := task.BindingSnapshot.ApplyFindingID
	checkFinding := func(id int64, state string, owner int64) {
		t.Helper()
		var actual string
		var taskID int64
		if err := f.db.QueryRow("SELECT operation_state,owner_task_id FROM sub2_inspection_findings WHERE id=?", id).Scan(&actual, &taskID); err != nil {
			t.Fatal(err)
		}
		if actual != state || taskID != owner {
			t.Fatalf("generation %d receipt=%q owner=%d", id, actual, taskID)
		}
	}
	checkFinding(original, "unknown", task.ID)
	b, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.applyCredentials(ctx, task, b, recoveryOAuthCredentials{}); err == nil || f.applyCalls != 1 {
		t.Fatal("the original dispatch was replayable")
	}
	// Reopen both the store and service so no in-process flag can hold the fence.
	var dbPath string
	if err := f.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&dbPath); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(dbPath, filepath.Join(filepath.Dir(dbPath), "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var details, writes atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/admin/accounts" {
			writeRecoveryEnvelope(w, map[string]any{"items": []any{map[string]any{"id": 901, "platform": "openai", "type": "oauth", "status": "active"}}, "page": 1, "pages": 1, "total": 1})
			return
		}
		details.Add(1)
		f.handle(w, r)
	}))
	defer api.Close()
	importer := &sub2ImportService{store: db, baseURL: api.URL, adminAPIKey: "fixture-key", destinationKey: "fixture", client: api.Client()}
	svc := newSub2RecoveryService(db, nil, importer)
	defer svc.Stop()
	if _, err := f.db.Exec("UPDATE sub2_imports SET operation_id='replacement' WHERE id=?", b.ID); err != nil {
		t.Fatal(err)
	}
	f.detailOperation, f.detailStatus = "replacement", "error"
	replaced := svc.inspectErrorDetail(ctx, 901)
	if replaced.Binding == nil || replaced.Binding.OperationID != "replacement" {
		t.Fatal("replacement was not observed")
	}
	if err := db.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: svc.monitorState.MonitorInstance,
		ObservedAt: time.Now().UTC(), Complete: true, RemoteIDs: []int64{901}, ErrorIDs: []int64{901}, Findings: []store.InspectionFinding{replaced}}); err != nil {
		t.Fatal(err)
	}
	rows, err := db.ListInspectionFindings(ctx, "fixture")
	if err != nil || len(rows) != 1 || rows[0].ID == original {
		t.Fatal("no new generation")
	}
	next := rows[0].ID
	checkFinding(original, "unknown", task.ID)
	checkFinding(next, "", 0)
	if svc.inspectionBindingGate(ctx, *replaced.Binding) == nil || svc.setSchedulable(ctx, 901, true) == nil {
		t.Fatal("replacement escaped the outstanding write")
	}
	if err := svc.saveRecoverySetting(ctx, false); err != nil {
		t.Fatal(err)
	}
	// An active list row requires detail readback while any generation has an
	// open dispatch. Global write permission is unnecessary for this read.
	f.detailStatus = "active"
	observe := func() {
		t.Helper()
		start := details.Load()
		if err := svc.observeInspection(ctx); err != nil || details.Load() != start+1 || writes.Load() != 0 {
			t.Fatalf("read-only reconciliation: details=%d writes=%d err=%v", details.Load()-start, writes.Load(), err)
		}
	}
	observe() // matching task/version under a different import operation
	checkFinding(original, "unknown", task.ID)
	report := svc.inspectionSummary()
	if report.UnresolvedWrites == nil || *report.UnresolvedWrites != 1 || report.Counts == nil || report.Counts.Errors != 0 {
		t.Fatal("healthy inventory hid unresolved historical write")
	}
	manifest := inspectionAPIRequest(t, svc, http.MethodGet, "inspection?view=manifest", "", 200)
	if len(manifest["finding_ids"].([]any)) != 0 {
		t.Fatal("historical write polluted current error manifest")
	}
	page := inspectionAPIRequest(t, svc, http.MethodGet, "inspection", "", 200)
	if page["total"] != float64(1) || page["rows"].([]any)[0].(map[string]any)["state"] != "write_unknown" {
		t.Fatal("historical unresolved row vanished")
	}
	f.detailOperation, f.detailWorkspace = "operation", "foreign"
	observe()
	checkFinding(original, "unknown", task.ID)
	f.detailWorkspace = "workspace"
	f.recoveryMarker["credential_attempt_id"] = task.ResultCredentialAttemptID + 1
	observe()
	checkFinding(original, "unknown", task.ID)
	f.recoveryMarker["credential_attempt_id"] = task.ResultCredentialAttemptID
	observe()
	checkFinding(original, "", task.ID)
	checkFinding(next, "", 0)
	start := details.Load()
	if err := svc.observeInspection(ctx); err != nil || details.Load() != start || writes.Load() != 0 || f.applyCalls != 1 {
		t.Fatal("settled receipt triggered another readback or remote write")
	}
}

func TestInspectionApplyRecurrenceCreatesIndependentGeneration(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t, false)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	if !f.service.processNextInspection() || !f.service.processNextRecovery() {
		t.Fatal("initial work did not run")
	}
	parent := f.state(t)
	if parent.State != store.RecoveryCompleted {
		t.Fatal(parent.State)
	}
	if err := f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance,
		ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}}); err != nil {
		t.Fatal(err)
	}
	f.probeBody = "data: {\"type\":\"error\",\"error\":\"Token revoked (401): Encountered invalidated oauth token for user, failing request\"}\n\n"
	forceDueRecheck(t, f)
	if !f.service.processNextRecheck() {
		t.Fatal("recheck did not run")
	}
	child, err := f.store.GetLatestAccountRecoveryTaskForDestination(ctx, f.account.ID, "fixture")
	if err != nil || child.ID == parent.ID || child.State != store.RecoveryQueued || child.ResultCredentialAttemptID != 0 {
		t.Fatalf("missing fresh authorization task: %+v %v", child, err)
	}
	rows, err := f.store.ListInspectionFindings(ctx, "fixture")
	if err != nil || len(rows) != 1 || rows[0].ID == parent.BindingSnapshot.ApplyFindingID || rows[0].OwnerTaskID != child.ID {
		t.Fatalf("new generation missing: %+v %v", rows, err)
	}
	if f.service.inspectionSummary().Complete {
		t.Fatal("new probe reused old healthy inventory")
	}
	f.probeBody = ""
	if !f.service.processNextRecovery() {
		t.Fatal("child did not run")
	}
	result, err := f.store.GetAccountRecoveryTaskByID(ctx, child.ID)
	if err != nil || result.State != store.RecoveryCompleted || result.ResultCredentialAttemptID <= parent.ResultCredentialAttemptID || f.loginCalls != 2 || f.applyCalls != 2 {
		t.Fatalf("recurrence failed: state=%s code=%s login=%d writes=%d err=%v", result.State, result.ErrorCode, f.loginCalls, f.applyCalls, err)
	}
	if result.BindingSnapshot.ExpectedWorkspace != "workspace" || result.BindingSnapshot.ApplyFindingID == parent.BindingSnapshot.ApplyFindingID {
		t.Fatal("child reused parent write intent")
	}
}
