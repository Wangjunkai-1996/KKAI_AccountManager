package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// Exercise the registered recovery router. Everything here uses the fixture's isolated DB.
func inspectionAPIRequest(t *testing.T, s *sub2RecoveryService, method, suffix, body string, want int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(method, "/api/account-recovery/"+suffix, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	out := httptest.NewRecorder()
	s.handleAction(out, req)
	if out.Code != want {
		t.Fatalf("%s: got %d, want %d (%s)", suffix, out.Code, want, out.Body)
	}
	var result map[string]any
	if err := json.Unmarshal(out.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestInspectionAPIManifestAndUnknown(t *testing.T) {
	f := newMonitorFixture(t)
	f.service.monitorState.MonitorInstance = "current"
	now := time.Now().UTC()
	tests := []struct {
		instance       string
		when           time.Time
		complete, want bool
	}{
		{"current", now.Add(-5 * time.Minute), true, false},
		{"previous", now.Add(-time.Second), true, false},
		{"current", now.Add(-time.Millisecond), true, true},
		{"current", now, false, false},
	}
	for _, test := range tests {
		in := store.InspectionInventory{Destination: "fixture", Instance: test.instance, ObservedAt: test.when, Complete: test.complete,
			RemoteIDs: []int64{10, 20, 30}, ErrorIDs: []int64{20}}
		if !test.complete {
			in.FailureCode = "pagination_in_progress"
		}
		if err := f.store.RecordInspectionInventory(context.Background(), in); err != nil {
			t.Fatal(err)
		}
		manifest := inspectionAPIRequest(t, f.service, http.MethodGet, "inspection?view=manifest", "", 200)
		report := inspectionAPIRequest(t, f.service, http.MethodGet, "settings", "", 200)["inspection"].(map[string]any)
		if complete, ok := report["complete"].(bool); !ok || complete != test.want || manifest["complete"] != complete ||
			manifest["destination"] != "fixture" || manifest["complete_seq"] != report["complete_seq"] {
			t.Fatalf("wrong inventory identity or completeness: %+v", report)
		}
		counts, present := report["counts"]
		if !present || (counts != nil) != test.want {
			t.Fatalf("unknown counts became known: %+v", report)
		}
		if !test.want {
			continue
		}
		for key, want := range map[string][]int64{"remote_ids": {10, 20, 30}, "error_ids": {20}, "finding_ids": {20}} {
			got := make([]int64, 0)
			for _, v := range manifest[key].([]any) {
				got = append(got, int64(v.(float64)))
			}
			if !slices.Equal(want, got) {
				t.Fatalf("wrong %s: %v", key, got)
			}
		}
		rows := inspectionAPIRequest(t, f.service, http.MethodGet, "inspection?page=1&page_size=50", "", 200)
		row := rows["rows"].([]any)[0].(map[string]any)
		if rows["total"] != float64(1) || row["remote_id"] != float64(20) || row["state"] != "unverified" ||
			row["last_seen_at"] == nil || row["reason"] == nil || rows["complete_seq"] != report["complete_seq"] {
			t.Fatalf("incomplete finding row: %+v", rows)
		}
	}
	inspectionAPIRequest(t, f.service, http.MethodGet, "inspection?page=0", "", 400)
}

func TestInspectionAPIScopeGuards(t *testing.T) {
	f := newMonitorFixture(t)
	const pilot = `{"mode":"pilot","category":"plus","remote_id":44,"destination":"fixture"}`
	inspectionAPIRequest(t, f.service, http.MethodPut, "inspection/scope", pilot, http.StatusConflict)
	f.service.monitorState.MonitorInstance = "current"
	now := time.Now().UTC()
	snap := store.InspectionInventory{Instance: "previous", Destination: "fixture", ObservedAt: now.Add(-time.Second), Complete: true,
		RemoteIDs: []int64{44}, ErrorIDs: []int64{44}, Findings: []store.InspectionFinding{{RemoteID: 44, Category: "plus", State: "pending", Reason: "current_paid_workspace"}}}
	if err := f.store.RecordInspectionInventory(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	inspectionAPIRequest(t, f.service, http.MethodPut, "inspection/scope", pilot, http.StatusConflict)
	snap.Instance, snap.ObservedAt = "current", now
	if err := f.store.RecordInspectionInventory(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"mode":"pilot","category":"plus","remote_id":1,"destination":"other"}`,
		`{"mode":"pilot","category":"unverified","remote_id":1,"destination":"fixture"}`,
		`{"mode":"category","category":"plus","destination":"fixture"}`,
	} {
		inspectionAPIRequest(t, f.service, http.MethodPut, "inspection/scope", body, http.StatusConflict)
	}
	scope, err := f.store.GetInspectionScope(context.Background(), "fixture")
	if err != nil || scope.Mode != "observe" {
		t.Fatalf("rejected request changed scope: %+v %v", scope, err)
	}
	inspectionAPIRequest(t, f.service, http.MethodPut, "inspection/scope", pilot, 200)
	if f.service.processNextInspection() {
		t.Fatal("disabled automatic recovery dispatched a finding")
	}
	inspectionAPIRequest(t, f.service, http.MethodPut, "inspection/scope", `{"mode":"observe","destination":"fixture"}`, 200)
}

func TestInspectionDispositionAPIDistinguishesCurrentFromHistory(t *testing.T) {
	f := newMonitorFixture(t)
	ctx := context.Background()
	seedPendingInspection(t, f)
	findings, err := f.store.ListInspectionFindings(ctx, "fixture")
	if err != nil || len(findings) != 1 {
		t.Fatalf("seed: %v", err)
	}
	if err = f.store.ConfigureImageSupply(ctx, "fixture-auth", "fixture-images"); err != nil {
		t.Fatal(err)
	}
	_, err = f.db.Exec(`UPDATE sub2_inspection_findings SET category='free',reason='personal_free' WHERE id=?;
 INSERT INTO account_lifecycle_events(email,source,status,dedupe_key,observed_at) VALUES('fixture@example.test','inspection_retirement','authorized','api-disposition',1);
 INSERT INTO sub2_inspection_retirements(event_id,finding_id,phase,reason) VALUES(last_insert_rowid(),?,'pending','');
 INSERT INTO image_bindings(source_instance,target_instance,auth_account_id,state,reason,updated_at) VALUES('fixture-auth','fixture-images',?,'quota_wait','quota_exhausted',1)`, findings[0].ID, findings[0].ID, f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	check := func(current bool, phase string, cleaning, cleaned int) {
		t.Helper()
		response := inspectionAPIRequest(t, f.service, http.MethodGet, "inspection", "", 200)
		rows := response["rows"].([]any)
		if len(rows) != 1 {
			t.Fatalf("duplicate disposition: %+v", rows)
		}
		row := rows[0].(map[string]any)
		if row["current"] != current || row["cleanup_state"] != phase || row["reason"] != "personal_free" || row["image_state"] != "quota_wait" || row["image_reason"] != "quota_exhausted" {
			t.Fatalf("row lost independent disposition: %+v", row)
		}
		counts := f.service.inspectionSummary().Counts
		manifest := inspectionAPIRequest(t, f.service, http.MethodGet, "inspection?view=manifest", "", 200)
		if counts == nil || counts.Cleaning != cleaning || counts.Cleaned != cleaned || counts.ImageSupplied != 1 || counts.ImageAttention != 0 || (len(manifest["finding_ids"].([]any)) == 1) != current {
			t.Fatalf("summary or manifest counts conflate cleanup with errors: %+v, %+v", counts, manifest)
		}
	}
	check(true, "pending", 1, 0)
	if _, err = f.db.Exec("UPDATE sub2_inspection_retirements SET phase='review_required',reason='dispatch_budget_exhausted' WHERE finding_id=?", findings[0].ID); err != nil {
		t.Fatal(err)
	}
	check(true, "review_required", 0, 0)
	if counts := f.service.inspectionSummary().Counts; counts == nil || counts.Blocked != 1 || counts.Classified != 1 || counts.Interaction != 0 {
		t.Fatalf("cleanup review was not counted once: %+v", counts)
	}
	if _, err = f.db.Exec("UPDATE sub2_inspection_retirements SET phase='completed',reason='remote_not_found' WHERE finding_id=?", findings[0].ID); err != nil {
		t.Fatal(err)
	}
	if err = f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance, ObservedAt: time.Now(), Complete: true}); err != nil {
		t.Fatal(err)
	}
	check(false, "completed", 0, 1)
}

func TestInspectionDispositionCountsExcludeRetiredImageAccount(t *testing.T) {
	oldFree := store.InspectionFinding{ID: 1, AccountID: 2341, RemoteID: 17592, Category: "free", ImageState: "removed",
		Binding: &store.Sub2Import{ID: 787, OperationID: "original"}, CleanupState: "completed"}
	retired := oldFree
	retired.ID, retired.Category = 4, "retire"
	ready := store.InspectionFinding{ID: 2, AccountID: 2336, RemoteID: 17591, Category: "free", ImageState: "ready",
		Binding: &store.Sub2Import{ID: 786, OperationID: "ready"}, CleanupState: "completed"}
	broken := store.InspectionFinding{ID: 3, AccountID: 2351, RemoteID: 17594, Category: "free", ImageState: "review_required",
		Binding: &store.Sub2Import{ID: 789, OperationID: "broken"}, CleanupState: "completed"}
	for _, history := range [][]store.InspectionFinding{{oldFree, retired, ready, broken}, {retired, ready, broken, oldFree}} {
		counts := &inspectionCounts{}
		inspectionDispositionCounts(counts, store.InspectionInventory{RetirementHistory: history})
		if counts.Cleaned != 3 || counts.ImageSupplied != 1 || counts.ImageAttention != 1 {
			t.Fatalf("retirement counted as a supply failure or real failure hidden: %+v", counts)
		}
	}
}
