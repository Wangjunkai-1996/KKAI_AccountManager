package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestInspectionObserverFullRemoteInventory(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	rows := make([]map[string]any, 0, 60)
	details := make(map[string]map[string]any)
	for n := 1; n <= 60; n++ {
		id := int64(1000 + n)
		status := "active"
		if n <= 27 {
			status = "error"
			policy, localWorkspace, remoteWorkspace, localPlan, remotePlan := "unknown", "shared", "shared", "plus", "plus"
			switch {
			case n > 25:
				policy = "official_unavailable"
			case n > 20:
				policy = "discarded"
			case n > 4:
				policy, localWorkspace, remoteWorkspace, localPlan, remotePlan = "free_local", "personal", "team", "free", "team"
			}
			email := fmt.Sprintf("synthetic-%d@example.test", n)
			a, err := f.store.UpsertCredentials(ctx, store.Credentials{Email: email, Password: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := f.store.StartAttempt(ctx, email)
			if err != nil {
				t.Fatal(err)
			}
			err = f.store.FinishAttempt(ctx, attempt.ID, true, &store.Result{AccessToken: "fixture", RefreshToken: "fixture", PlanType: localPlan, ChatGPTAccountID: localWorkspace}, nil)
			attempt.Release()
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.store.LinkSub2Account(ctx, "fixture", a.ID, id, fmt.Sprintf("linked-inventory-%d", id))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.db.Exec("UPDATE accounts SET sub2_policy=? WHERE id=?", policy, a.ID); err != nil {
				t.Fatal(err)
			}
			details[strconv.FormatInt(id, 10)] = map[string]any{"id": id, "platform": "openai", "type": "oauth", "status": status, "schedulable": false,
				"credentials": map[string]any{"email": email, "chatgpt_account_id": remoteWorkspace, "plan_type": remotePlan}}
		}
		rows = append(rows, map[string]any{"id": id, "status": status, "platform": "openai", "type": "oauth"})
	}
	var calls, writes atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet {
			writes.Add(1)
			w.WriteHeader(405)
			return
		}
		var result any
		if r.URL.Path == "/admin/accounts" && r.URL.Query().Get("page") == "1" && r.URL.Query().Get("lite") == "1" {
			result = map[string]any{"items": rows, "total": 60, "page": 1, "pages": 1, "page_size": 100}
		} else if item := details[strings.TrimPrefix(r.URL.Path, "/admin/accounts/")]; item != nil {
			result = item
		} else {
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": result})
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if err := f.service.observeInspection(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || !snap.Complete || len(snap.RemoteIDs) != 60 || len(snap.ErrorIDs) != 27 || len(snap.Findings) != 27 {
		t.Fatalf("complete=%v ids=%d errors=%d findings=%d err=%v", snap.Complete, len(snap.RemoteIDs), len(snap.ErrorIDs), len(snap.Findings), err)
	}
	counts := map[string]int{}
	for _, finding := range snap.Findings {
		counts[finding.Reason]++
		if (finding.Category == "free") != finding.Independent {
			t.Errorf("unexpected scope for %s", finding.Category)
		}
	}
	for reason, want := range map[string]int{"current_paid_workspace": 4, "personal_free": 16, "local_discarded": 5, "official_unavailable": 2} {
		if counts[reason] != want {
			t.Errorf("reason %s count=%d want=%d", reason, counts[reason], want)
		}
	}
	if calls.Load() != 28 || writes.Load() != 0 {
		t.Fatalf("requests=%d writes=%d", calls.Load(), writes.Load())
	}
}

func TestInspectionObserverTerminalCleanupBinding(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	if _, err := f.db.Exec("UPDATE sub2_imports SET state='cleanup_pending' WHERE account_id=?", f.account.ID); err != nil {
		t.Fatal(err)
	}
	if got := f.service.inspectErrorDetail(ctx, 901); got.State != "unverified" || got.Reason != "binding_not_imported" {
		t.Fatalf("nonterminal cleanup binding became actionable: %+v", got)
	}
	if _, err := f.db.Exec("UPDATE accounts SET sub2_policy='official_unavailable',status='deleted_or_deactivated' WHERE id=?", f.account.ID); err != nil {
		t.Fatal(err)
	}
	got := f.service.inspectErrorDetail(ctx, 901)
	if got.Category != "retire" || got.State != "pending" || got.Reason != "official_unavailable" || got.AccountID != f.account.ID {
		t.Fatalf("official terminal cause hidden by retained cleanup binding: %+v", got)
	}
	if err := f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance,
		ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}, ErrorIDs: []int64{901}, Findings: []store.InspectionFinding{got}}); err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.ListInspectionFindings(ctx, "fixture")
	if err != nil || len(rows) != 1 || rows[0].Category != "retire" {
		t.Fatalf("terminal observation not persisted: %+v %v", rows, err)
	}
	visible := f.service.inspectionRows(ctx, rows)
	if visible[0].CleanupState != "awaiting_intent" || visible[0].Reason != "official_unavailable" {
		t.Fatalf("terminal cause not visible: %+v", visible)
	}
}

func TestInspectionObserverPagesAndFailedInventory(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	mode := "baseline"
	var listCalls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/admin/accounts" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
			return
		}
		listCalls.Add(1)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		total, pages, size := 3, 2, 2
		ids := []int64{10, 20}
		if page == 2 {
			ids = []int64{30}
		}
		if mode == "baseline" {
			total, pages, ids = 1, 1, []int64{5}
		}
		if mode == "duplicate" && page == 2 {
			ids = []int64{20}
		}
		if mode == "drift" && page == 2 {
			total, ids = 4, []int64{30, 40}
		}
		if mode == "missing" && page == 2 {
			ids = nil
		}
		if mode == "wrongpage" && page == 2 {
			page = 1
		}
		if mode == "failure" {
			w.WriteHeader(503)
			return
		}
		rows := []map[string]any{}
		for _, id := range ids {
			rows = append(rows, map[string]any{"id": id, "status": "active", "type": "oauth", "platform": "openai"})
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": rows, "total": total, "page": page, "pages": pages, "page_size": size}})
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if err := f.service.observeInspection(ctx); err != nil {
		t.Fatal(err)
	}
	for _, fail := range []string{"duplicate", "drift", "missing", "wrongpage"} {
		mode = fail
		count := listCalls.Load()
		if err := f.service.observeInspection(ctx); err != nil {
			t.Fatal(err)
		}
		partial, err := f.store.LastInspectionInventory(ctx, "fixture")
		if err != nil || partial.Complete || len(partial.RemoteIDs) != 2 || len(partial.LastCompleteIDs) != 1 {
			t.Fatalf("bad partial snapshot %v (%v)", partial, err)
		}
		if err := f.service.observeInspection(ctx); err == nil {
			t.Fatalf("accepted %s", fail)
		}
		failed, err := f.store.LastInspectionInventory(ctx, "fixture")
		if err != nil || failed.Complete || len(failed.LastCompleteIDs) != 1 || failed.LastCompleteIDs[0] != 5 || listCalls.Load() != count+2 {
			t.Fatalf("lost previous inventory after %s: %+v", fail, failed)
		}
	}
	mode = "success"
	if err := f.service.observeInspection(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspection(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || !after.Complete || len(after.RemoteIDs) != 3 || after.RemoteIDs[2] != 30 {
		t.Fatalf("bad complete inventory: %+v err=%v", after, err)
	}
	mode = "failure"
	if err := f.service.observeInspection(ctx); err == nil {
		t.Fatal("list failure marked complete")
	}
	after, err = f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || after.Complete || len(after.LastCompleteIDs) != 3 {
		t.Fatalf("lost last complete inventory: %+v err=%v", after, err)
	}
}

func TestInspectionObserverPersistenceFailureMarksOverviewUnknown(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeRecoveryEnvelope(w, map[string]any{"items": []any{}, "page": 1, "pages": 1, "total": 0})
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if err := f.service.observeInspection(ctx); err != nil || !f.service.inspectionSummary().Complete {
		t.Fatalf("baseline inventory: %v", err)
	}
	if _, err := f.db.Exec(`CREATE TRIGGER reject_inventory BEFORE UPDATE ON sub2_inspection_inventory
		BEGIN SELECT RAISE(ABORT,'fixture persistence failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspection(ctx); err == nil {
		t.Fatal("failed write returned success")
	}
	if report := f.service.inspectionSummary(); report.Complete || report.Counts != nil {
		t.Fatal("old inventory continued to report a known zero")
	}
	if _, err := f.db.Exec("DROP TRIGGER reject_inventory"); err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspection(ctx); err != nil || !f.service.inspectionSummary().Complete {
		t.Fatalf("fresh inventory did not restore overview: %v", err)
	}
}

func TestInspectionObserverRetainsUnverifiedErrors(t *testing.T) {
	f := newMonitorFixture(t)
	ctx := context.Background()
	b, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.store.UpsertCredentials(ctx, store.Credentials{Email: "conflict@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.LinkSub2Account(ctx, "fixture", other.ID, b.Sub2AccountID, "linked-conflict"); err != nil {
		t.Fatal(err)
	}
	rows := []map[string]any{}
	for _, id := range []int{901, 902, 903} {
		rows = append(rows, map[string]any{"id": id, "platform": "openai", "type": "oauth", "status": "error"})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s", r.Method)
			w.WriteHeader(405)
			return
		}
		var data any
		switch r.URL.Path {
		case "/admin/accounts":
			data = map[string]any{"items": rows, "page": 1, "pages": 1, "total": 3}
		case "/admin/accounts/901":
			data = rows[0]
		case "/admin/accounts/902":
			data = rows[1]
		default:
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": data})
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if err = f.service.observeInspection(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || !snap.Complete || len(snap.ErrorIDs) != 3 || len(snap.Findings) != 3 {
		t.Fatalf("unexpected incomplete inventory %+v, %v", snap, err)
	}
	for i, want := range []string{"binding_conflict", "remote_unmapped", "detail_unavailable"} {
		item := snap.Findings[i]
		if item.Reason != want || item.State != "unverified" || item.Binding != nil {
			t.Errorf("wrong finding: %+v", item)
		}
	}
}
