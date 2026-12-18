package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type imageRemotePoint struct {
	Target string                    `json:"target_instance"`
	Row    *store.ImageRemoteAccount `json:"row"`
}

const imageSyncTestEpoch = "52f0c8af91234e5aa01072bc319bb422"
const imageSyncTestVersion = `,"as_of":"2026-12-16T02:10:00Z","inventory_revision":"` + imageSyncTestEpoch + `:1","snapshot_revision":"v1"`
const imageSyncTestRowRevision = `,"row_revision":1,"usage_revision":0`

func establishImageSyncTestEpoch(t *testing.T, s *imageSupplyService) {
	t.Helper()
	guard, err := s.store.BeginImageSync(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.store.BeginImageInventoryEpoch(s.ctx, "image-test", "auth-test", imageSyncTestEpoch, guard); err != nil {
		t.Fatal(err)
	}
	guard, err = s.store.BeginImageSync(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.store.CompleteImageInventoryEpoch(s.ctx, time.Now().UTC().Add(-time.Hour), imageSyncTestEpoch, nil, guard); err != nil {
		t.Fatal(err)
	}
}

func captureImageSyncLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	old := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(old) })
	return &output
}

func imageSyncSummaries(t *testing.T, output string) []map[string]string {
	t.Helper()
	var summaries []map[string]string
	for _, line := range strings.Split(output, "\n") {
		_, body, found := strings.Cut(line, "生图供应同步摘要 ")
		if !found {
			continue
		}
		values := make(map[string]string)
		for _, field := range strings.Fields(body) {
			key, value, ok := strings.Cut(field, "=")
			if !ok || values[key] != "" {
				t.Fatalf("invalid summary field %q", field)
			}
			values[key] = value
		}
		if len(values) != 8 || values["result"] == "" || values["stage"] == "" || values["reason"] == "" {
			t.Fatalf("unexpected summary shape %v", values)
		}
		for _, key := range []string{"round", "page", "completed_pages", "completed_rows", "elapsed_ms"} {
			if n, err := strconv.ParseUint(values[key], 10, 64); err != nil || key == "round" && n == 0 {
				t.Fatalf("invalid numeric summary %s=%q", key, values[key])
			}
		}
		summaries = append(summaries, values)
	}
	return summaries
}

func TestImageSupplySyncSummary(t *testing.T) {
	logs := captureImageSyncLogs(t)
	s, full := imageSyncRoundFixture(t)
	var initial struct {
		Rows []json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal([]byte(full), &initial); err != nil || len(initial.Rows) != 1 {
		t.Fatalf("invalid confirmed fixture: %v", err)
	}
	var confirmed store.ImageRemoteAccount
	if err := json.Unmarshal(initial.Rows[0], &confirmed); err != nil {
		t.Fatal(err)
	}
	history, err := s.store.GetImageOperationHistory(s.ctx, confirmed.OperationID)
	if err != nil || history == nil {
		t.Fatalf("missing installed history: %v", err)
	}
	rows := append([]json.RawMessage(nil), initial.Rows...)
	ids := []int64{confirmed.AccountID}
	for i := 1; i < 2308; i++ {
		id := int64(100000 + i)
		ids = append(ids, id)
		rows = append(rows, json.RawMessage(fmt.Sprintf(`{"source_instance":"auth-test","account_id":%d,"row_revision":%d,"usage_revision":%d,"access_token":"must-not-appear-in-logs"}`, id, i+1, i)))
	}
	last := time.Now().UTC().Add(-time.Minute)
	if err := s.store.SetImageSupplyStatus(s.ctx, "", &last); err != nil {
		t.Fatal(err)
	}
	for run, accountCount := range []int{1154, 1154, 2308, 2308} {
		changed := run%2 == 1
		calls := 0
		s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
			offset := calls * 25
			after := int64(0)
			if offset > 0 {
				after = ids[offset-1]
			}
			if r.Method != http.MethodGet || r.URL.Query().Get("after_account_id") != strconv.FormatInt(after, 10) || r.URL.Query().Get("limit") != "25" {
				t.Fatal("unexpected synthetic page request")
			}
			calls++
			end := min(offset+25, accountCount)
			var next *int64
			if end < accountCount {
				next = &ids[end-1]
			}
			inventory := imageSyncTestEpoch + ":1"
			if changed && calls == 45 {
				inventory = imageSyncTestEpoch + ":2"
			}
			version := fmt.Sprintf("snapshot-secret-%d", calls)
			body, err := json.Marshal(map[string]any{"target_instance": "image-test", "rows": rows[offset:end], "next_after_account_id": next, "snapshot_revision": version, "inventory_revision": inventory, "as_of": time.Now().UTC()})
			if err != nil {
				t.Fatal(err)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})
		s.reconcile()
		settings, err := s.store.ImageSupplySettings(s.ctx)
		if err != nil || settings.LastReconciledAt == nil || settings.PausedReason != "" || s.storageFailed.Load() {
			t.Fatalf("unexpected synchronization protection: %+v %v", settings, err)
		}
		wantPages, wantRows := strconv.Itoa((accountCount+24)/25), strconv.Itoa(accountCount)
		wantResult, wantReason, wantStage := "complete", "none", "complete"
		wantPage, wantError := wantPages, ""
		if changed {
			wantPage, wantPages, wantRows, wantResult, wantReason, wantStage = "45", "44", "1100", "incomplete", "inventory_changed", "list"
			wantError = "snapshot_incomplete"
			if !settings.LastReconciledAt.Equal(last) {
				t.Fatal("partial scan advanced the successful timestamp")
			}
		} else {
			if !settings.LastReconciledAt.After(last) {
				t.Fatalf("complete scan did not advance its successful timestamp: last=%s current=%s sync=%v logs=%s",
					last, settings.LastReconciledAt, s.syncError.Load(), logs.String())
			}
			last = *settings.LastReconciledAt
		}
		summaries := imageSyncSummaries(t, logs.String())
		if len(summaries) != run+1 {
			t.Fatalf("expected one summary per scan: %v", summaries)
		}
		got := summaries[run]
		if got["round"] != strconv.Itoa(run+1) || got["result"] != wantResult || got["stage"] != wantStage || got["reason"] != wantReason ||
			got["page"] != wantPage || got["completed_pages"] != wantPages || got["completed_rows"] != wantRows || strconv.Itoa(calls) != wantPage || s.syncError.Load() != wantError {
			t.Fatalf("incorrect scan summary: %v", got)
		}
		current, err := s.store.GetImageOperationHistory(s.ctx, confirmed.OperationID)
		if err != nil || !reflect.DeepEqual(current, history) {
			t.Fatalf("replayed scan changed installed operation history: %v", err)
		}
	}
	for _, secret := range []string{"snapshot-secret", "must-not-appear-in-logs", confirmed.OperationID, "fixture-user", "fixture-workspace", "fixture-access"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("synchronization logs leaked remote data")
		}
	}
}

func TestImageSupplySyncUnreportedQuota(t *testing.T) {
	for _, scenario := range []string{"single", "consecutive", "unavailable", "inventory_changed", "settings_changed", "pause_write_failed"} {
		t.Run(scenario, func(t *testing.T) { checkImageSyncUnreportedQuota(t, scenario) })
	}
}

func checkImageSyncUnreportedQuota(t *testing.T, scenario string) {
	logs := captureImageSyncLogs(t)
	path := filepath.Join(t.TempDir(), "accounts.db")
	history, err := store.Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	s := &imageSupplyService{ctx: t.Context(), store: history, client: &imageSupplyClient{
		base: "http://fixture.invalid", source: "auth-test", target: "image-test", http: &http.Client{}}}
	if err = history.ConfigureImageSupply(s.ctx, s.client.source, s.client.target); err != nil {
		t.Fatal(err)
	}
	establishImageSyncTestEpoch(t, s)
	before, err := history.ImageSupplySettings(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Page 8, row 5 has an unfinished receipt. Follow it with real local
	// bindings both on the same page and after the next cursor.
	wantStates := map[int]string{180: "retry_wait", 181: "done", 201: "done"}
	wantRows, wantConflicts, wantPages := 200, 1, 9
	wantReason, wantError := "reconcile_conflict", "reconcile_conflict"
	switch scenario {
	case "consecutive":
		wantStates[179], wantRows, wantConflicts = "retry_wait", 199, 2
	case "unavailable", "inventory_changed", "settings_changed":
		wantStates[201], wantRows = "retry_wait", 199
		wantReason, wantError = "inventory_changed", "snapshot_incomplete"
		if scenario == "unavailable" {
			wantReason, wantError = "target_unavailable", "target_unavailable"
		}
	case "pause_write_failed":
		wantStates[181], wantStates[201] = "retry_wait", "retry_wait"
		wantRows, wantConflicts, wantPages, wantReason = 179, 0, 8, "worker_paused"
		if _, err = db.Exec(`CREATE TRIGGER reject_pause BEFORE INSERT ON store_meta
 WHEN NEW.key='image_supply_settings_v1' BEGIN SELECT RAISE(ABORT,'fixture-write-error'); END`); err != nil {
			t.Fatal(err)
		}
	}
	for id := range wantStates {
		if _, err = db.Exec(`INSERT INTO image_bindings
 (id,source_instance,target_instance,auth_account_id,managed_revision,desired_state,state,updated_at,enrollment_source)
 VALUES(?1,'auth-test','image-test',?1,1,'active','validating',1,'direct_image')`, id); err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(`INSERT INTO image_tasks
 (binding_id,operation_id,desired_state,reason,managed_revision,state,phase,sent,created_at,updated_at,enrollment_source)
 VALUES(?,?,'active','enroll',1,'retry_wait','verify',1,1,1,'direct_image')`, id, fmt.Sprintf("fixture-op-%d", id)); err != nil {
			t.Fatal(err)
		}
	}
	pages := 0
	s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet || r.URL.Query().Get("after_account_id") != strconv.Itoa(pages*25) {
			t.Fatal("unexpected request during inventory scan")
		}
		version := imageSyncTestEpoch + ":1"
		if pages == 8 {
			switch scenario {
			case "unavailable":
				pages++
				return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
			case "inventory_changed":
				version = imageSyncTestEpoch + ":2"
			case "settings_changed":
				if _, err := history.SetImageSupplyEnabled(s.ctx, !before.Enabled, before.Revision); err != nil {
					t.Fatal(err)
				}
			}
		}
		var rows []store.ImageRemoteAccount
		rev, usage, zero := int64(1), int64(0), 0
		plan, user, workspace := "free", "fixture-user", "fixture-workspace"
		checked := time.Now().UTC()
		for id := pages*25 + 1; id <= min(201, (pages+1)*25); id++ {
			row := store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: int64(id), RowRevision: &rev,
				ImageUsageSnapshot: store.ImageUsageSnapshot{UsageRevision: &usage}, OperationID: fmt.Sprintf("fixture-op-%d", id),
				DesiredState: "active", State: "quota_wait", ActiveRevision: 1, AcceptedRevision: 1, CredentialRevision: 1,
				PlanType: &plan, WebUserID: &user, WorkspaceID: &workspace, QuotaRemaining: &zero, CheckedAt: &checked, QuotaCheckedAt: &checked}
			if id == 180 || (scenario == "consecutive" && id == 179) {
				row.State, row.QuotaMode, row.QuotaRemaining = "ready", "unreported", nil
			}
			rows = append(rows, row)
		}
		pages++
		var next *int64
		if pages < 9 {
			next = &rows[len(rows)-1].AccountID
		}
		body, err := json.Marshal(map[string]any{"rows": rows, "next_after_account_id": next, "target_instance": "image-test",
			"inventory_revision": version, "snapshot_revision": "fixture", "as_of": checked})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	s.reconcile()
	after, err := history.ImageSupplySettings(s.ctx)
	if err != nil || pages != wantPages || after.LastReconciledAt == nil || !after.LastReconciledAt.Equal(*before.LastReconciledAt) ||
		int(after.ConflictCount) != wantConflicts || !s.snapshotUnavailable() || s.syncError.Load() != wantError ||
		s.storageFailed.Load() != (scenario == "pause_write_failed") {
		t.Fatalf("pages=%d settings=%+v err=%v logs=%s", pages, after, err, logs)
	}
	if wantConflicts > 0 && (after.PausedReason != "reconcile_conflict" || after.ConflictReason != "quota_unreported") {
		t.Fatalf("lost conflict: %+v", after)
	}
	for id, want := range wantStates {
		var state string
		if err = db.QueryRow("SELECT state FROM image_tasks WHERE binding_id=?", id).Scan(&state); err != nil || state != want {
			t.Fatalf("row %d: state=%q want %q err=%v", id, state, want, err)
		}
	}
	w := httptest.NewRecorder()
	s.handleAccounts(w, httptest.NewRequest(http.MethodGet, "/api/image-supply/accounts?q=180", nil))
	var list store.ImageSupplyList
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK || len(list.Rows) != 1 ||
		list.OverviewStale == nil || !*list.OverviewStale {
		t.Fatalf("expected stale account view: status=%d err=%v", w.Code, err)
	}
	got := list.Rows[0].ImageSupply
	if got == nil || got.Reason != "quota_unreported" || got.State != "validating" || !got.Stale ||
		got.Schedulable || got.QuotaRemaining != nil || got.CheckedAt != nil {
		t.Fatalf("missing diagnostic or unverified receipt accepted: %+v", got)
	}
	summaries := imageSyncSummaries(t, logs.String())
	if len(summaries) != 1 || summaries[0]["result"] != "incomplete" || summaries[0]["completed_rows"] != strconv.Itoa(wantRows) ||
		summaries[0]["reason"] != wantReason || strings.Contains(logs.String(), "fixture-") ||
		!strings.Contains(logs.String(), "rejected_rows="+strconv.Itoa(max(1, wantConflicts))) {
		t.Fatalf("unexpected diagnostics: %s", logs)
	}
}

func TestImageSupplySyncSummaryFailures(t *testing.T) {
	for _, tc := range []struct {
		name, reason, stage, page, pages, syncError string
		workerPaused                                bool
	}{
		{"cursor", "cursor_invalid", "list", "1", "0", "invalid_response", false},
		{"timeout", "check_timeout", "list", "1", "0", "transport", false},
		{"conflict", "reconcile_conflict", "account", "1", "0", "reconcile_conflict", false},
		{"local_change", "local_state_changed", "complete", "1", "1", "snapshot_incomplete", false},
		{"commit", "commit_failed", "complete", "1", "1", "sqlite_19", true},
		{"canceled", "canceled", "begin", "0", "0", "prior_error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureImageSyncLogs(t)
			path := filepath.Join(t.TempDir(), "accounts.db")
			history, err := store.Open(path, "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = history.Close() })
			ctx := t.Context()
			if err = history.ConfigureImageSupply(ctx, "auth-test", "image-test"); err != nil {
				t.Fatal(err)
			}
			last := time.Now().UTC().Add(-time.Minute)
			if err = history.SetImageSupplyStatus(ctx, "", &last); err != nil {
				t.Fatal(err)
			}
			s := &imageSupplyService{ctx: ctx, store: history, client: &imageSupplyClient{
				base: "http://fixture.invalid", source: "auth-test", target: "image-test", http: &http.Client{}}}
			guard, err := history.BeginImageSync(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := history.BeginImageInventoryEpoch(ctx, "image-test", "auth-test", imageSyncTestEpoch, guard); err != nil {
				t.Fatal(err)
			}
			guard, err = history.BeginImageSync(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// Promote the baseline before recording the previous successful time.
			if err := history.CompleteImageInventoryEpoch(ctx, last.Add(time.Second), imageSyncTestEpoch, nil, guard); err != nil {
				t.Fatal(err)
			}
			last = last.Add(time.Second)
			if tc.name == "commit" {
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				if _, err = db.Exec(`CREATE TRIGGER reject_sync_commit BEFORE INSERT ON store_meta
WHEN NEW.key='image_supply_settings_v1' BEGIN SELECT RAISE(ABORT,'raw-storage-secret'); END`); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "conflict" {
				s.client.source = "other-source"
			}
			if tc.name == "canceled" {
				canceled, stop := context.WithCancel(ctx)
				stop()
				s.ctx = canceled
				s.syncError.Store("prior_error")
			}
			s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
				body := `{"target_instance":"image-test","rows":[],"next_after_account_id":null` + imageSyncTestVersion + `}`
				switch tc.name {
				case "cursor":
					body = `{"target_instance":"image-test","rows":[]` + imageSyncTestVersion + `}`
				case "timeout":
					return nil, context.DeadlineExceeded
				case "conflict":
					body = `{"target_instance":"image-test","rows":[{"source_instance":"other-source","account_id":1` + imageSyncTestRowRevision + `}],"next_after_account_id":null` + imageSyncTestVersion + `}`
				case "local_change":
					cfg, err := history.ImageSupplySettings(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if _, err = history.SetImageSupplyEnabled(ctx, !cfg.Enabled, cfg.Revision); err != nil {
						t.Fatal(err)
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			s.reconcile()
			entries := imageSyncSummaries(t, logs.String())
			if len(entries) != 1 {
				t.Fatalf("expected one failure summary: %v", entries)
			}
			got := entries[0]
			wantResult := "incomplete"
			if tc.name == "canceled" {
				wantResult = "canceled"
			}
			if got["round"] != "1" || got["result"] != wantResult || got["reason"] != tc.reason || got["stage"] != tc.stage ||
				got["page"] != tc.page || got["completed_pages"] != tc.pages || got["completed_rows"] != "0" ||
				s.syncError.Load() != tc.syncError || s.storageFailed.Load() != tc.workerPaused {
				t.Fatalf("incorrect failure summary: %v sync=%v paused=%v", got, s.syncError.Load(), s.storageFailed.Load())
			}
			cfg, err := history.ImageSupplySettings(ctx)
			if err != nil || cfg.LastReconciledAt == nil || !cfg.LastReconciledAt.Equal(last) {
				t.Fatalf("failed scan changed successful timestamp: %v", err)
			}
			if strings.Contains(logs.String(), "raw-storage-secret") {
				t.Fatal("storage error details leaked into logs")
			}
			if tc.name == "conflict" && !strings.Contains(logs.String(), "生图供应同步未完成 stage=account code=reconcile_conflict reason=configuration_mismatch") {
				t.Fatal("existing conflict diagnostic was removed")
			}
		})
	}
}

func TestImageInventoryProtocolConflictDoesNotPauseWorker(t *testing.T) {
	s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
	code := s.syncFailureGuarded(s.ctx, "account", store.ErrImageInventoryProtocol, nil)
	if code != "snapshot_incomplete" || s.syncError.Load() != code || s.storageFailed.Load() {
		t.Fatalf("row protocol conflict paused synchronization: code=%q sync_error=%v paused=%v", code, s.syncError.Load(), s.storageFailed.Load())
	}
}

func TestImageSupplyListPage(t *testing.T) {
	const row = `{"source_instance":"src","account_id":7}`
	const prefix = `{"target_instance":"dst","rows":[` + row + `]`
	const cursor = `,"next_after_account_id":`
	const end = prefix + cursor + `null}`
	const empty = `{"target_instance":"dst","rows":[],"next_after_account_id":null}`
	var body string
	client := imageSupplyClient{base: "http://fixture.invalid", source: "src", target: "dst",
		http: &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
	ctx := context.Background()
	body = empty
	if rows, next, err := client.list(ctx, 0); err != nil || len(rows) != 0 || next != nil {
		t.Fatalf("empty first page %v", err)
	}
	body = end
	if rows, next, version, err := client.listPage(ctx, 4); err != nil || len(rows) != 1 || rows[0].AccountID != 7 || next != nil || version != "" {
		t.Fatalf("legacy final page %v", err)
	}
	body = prefix + cursor + `7,"snapshot_revision":"epoch-1"}`
	if rows, next, version, err := client.listPage(ctx, 0); err != nil || len(rows) != 1 || next == nil || *next != 7 || version != "epoch-1" {
		t.Fatalf("next page %v", err)
	}
	var page []string
	for i := 1; i <= 26; i++ {
		page = append(page, fmt.Sprintf(`{"source_instance":"src","account_id":%d}`, i))
	}
	body = strings.Replace(end, row, strings.Join(page[:25], ","), 1)
	if rows, next, err := client.list(ctx, 0); err != nil || len(rows) != 25 || next != nil {
		t.Fatalf("full final page %v", err)
	}
	for _, tc := range []struct {
		name, response string
		after          int64
		cursorInvalid  bool
	}{
		{"missing_cursor", prefix + `}`, 0, true},
		{"duplicate_cursor", prefix + cursor + `7,"next_after_account_\u0069d":null}`, 0, true},
		{"wrong_cursor", prefix + cursor + `6}`, 0, true},
		{"empty_continuation", empty, 3, true},
		{"empty_with_next", strings.Replace(empty, "null", "7", 1), 0, true},
		{"duplicate_rows", prefix + `,"rows":[]` + cursor + `null}`, 0, false},
		{"duplicate_target", prefix + `,"target_instance":"dst"` + cursor + `null}`, 0, false},
		{"missing_target", `{"rows":[],"next_after_account_id":null}`, 0, false},
		{"wrong_target", strings.Replace(end, "dst", "wrong", 1), 0, false},
		{"missing_rows", `{"target_instance":"dst","next_after_account_id":null}`, 0, false},
		{"null_rows", strings.Replace(empty, "[]", "null", 1), 0, false},
		{"wrong_source", strings.Replace(end, "src", "other", 1), 0, false},
		{"repeat_id", strings.Replace(end, row, row+","+row, 1), 0, false},
		{"out_of_order", strings.Replace(end, row, row+","+page[0], 1), 0, false},
		{"duplicate_id", strings.Replace(end, `"account_id"`, `"account_id":1,"account_id"`, 1), 0, false},
		{"out_of_range", strings.Replace(end, "7", "9007199254740992", 1), 0, false},
		{"backwards", end, 8, false},
		{"oversize", strings.Replace(end, row, strings.Join(page, ","), 1), 0, false},
		{"duplicate_version", prefix + `,"snapshot_revision":"a","snapshot_revision":"a"` + cursor + `null}`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body = tc.response
			rows, next, err := client.list(ctx, tc.after)
			code := "invalid_response"
			if tc.name == "wrong_target" {
				code = "target_instance_mismatch"
			}
			var failure *imageManagementError
			if !errors.As(err, &failure) || failure.code != code || failure.cursorInvalid != tc.cursorInvalid || rows != nil || next != nil {
				t.Fatalf("unexpected page result %v, %v", next, err)
			}
		})
	}
	for _, value := range []string{`"7"`, "true", "7.0", "7e0", "0", "-1", "9007199254740992", "[]", "{}"} {
		body = prefix + cursor + value + "}"
		_, _, err := client.list(ctx, 0)
		var failure *imageManagementError
		if !errors.As(err, &failure) || !failure.cursorInvalid {
			t.Errorf("unrecognized invalid cursor %s", value)
		}
	}
	for _, value := range []string{`""`, `"v\u30001"`, "null", "true", "42", "[]", "{}"} {
		body = prefix + `,"snapshot_revision":` + value + cursor + "null}"
		if _, _, err := client.list(ctx, 0); err == nil {
			t.Errorf("accepted invalid snapshot version %s", value)
		}
	}
}

func TestImageSupplySyncConflictPreservesIntegrityPause(t *testing.T) {
	s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
	s.client.source = "other-source"
	rows := `[{"source_instance":"other-source","account_id":1}]`
	s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"target_instance":"image-test","rows":` + rows + `,"next_after_account_id":null`
		if rows == "[]" {
			body += imageSyncTestVersion
		}
		body += "}"
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	s.reconcile()
	settings, err := s.store.ImageSupplySettings(s.ctx)
	if err != nil || settings.PausedReason != "reconcile_conflict" || settings.LastReconciledAt != nil ||
		settings.PausedAt == nil || settings.ConflictCount != 1 || settings.ConflictReason != "configuration_mismatch" ||
		s.storageFailed.Load() || s.syncError.Load() != "reconcile_conflict" {
		t.Fatalf("conflict status: %+v, sync error %v, error %v", settings, s.syncError.Load(), err)
	}
	first := *settings.PausedAt
	s.client.source = "auth-test"
	rows = "[]"
	s.reconcile()
	settings, err = s.store.ImageSupplySettings(s.ctx)
	if err != nil || settings.PausedReason != "reconcile_conflict" || settings.LastReconciledAt == nil ||
		settings.PausedAt == nil || !settings.PausedAt.Equal(first) || settings.ConflictCount != 1 ||
		settings.ConflictReason != "configuration_mismatch" || settings.RecoveryBlockReason != "evidence_incomplete" ||
		s.syncError.Load() != "" {
		t.Fatalf("recovered sync status: %+v, sync error %v, error %v", settings, s.syncError.Load(), err)
	}
	if reason := store.ImageReconcileConflictReason(store.ErrImageConflict); reason != "" {
		t.Fatalf("unclassified conflict has an unexpected reason %q", reason)
	}
}

func TestImageSupplySyncWriteFailure(t *testing.T) {
	s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
	s.remoteError(store.ImageTask{}, recoveryTestSQLiteError(10))
	s.inspectPausedStorage()
	cfg, err := s.store.ImageSupplySettings(s.ctx)
	if err != nil || cfg.ConflictCount != 0 || cfg.PausedReason != "" || !s.storageFailed.Load() {
		t.Fatalf("storage read changed protection %+v err=%v", cfg, err)
	}
}

func TestImageSupplySyncDeadline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		expired bool
		code    string
		stopped bool
	}{
		{"context", context.DeadlineExceeded, true, "deadline_exceeded", false},
		{"transport", &imageManagementError{code: "transport"}, true, "deadline_exceeded", false},
		{"rollback", sql.ErrTxDone, true, "deadline_exceeded", false},
		{"interrupt", recoveryTestSQLiteError(9), true, "deadline_exceeded", false},
		{"storage_interrupt", recoveryTestSQLiteError(9), false, "sqlite_9", true},
		{"unexpected_rollback", sql.ErrTxDone, false, "storage_error", true},
		{"io_despite_timeout", recoveryTestSQLiteError(10), true, "sqlite_10", true},
		{"conflict_despite_timeout", store.ErrImageConflict, true, "reconcile_conflict", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
			ctx := s.ctx
			if tc.expired {
				expired, cancel := context.WithDeadline(ctx, time.Time{})
				defer cancel()
				ctx = expired
			}
			s.syncFailure(ctx, "account", tc.failure)
			if s.syncError.Load() != tc.code || s.storageFailed.Load() != tc.stopped {
				t.Fatalf("sync=%v worker_paused=%v", s.syncError.Load(), s.storageFailed.Load())
			}
			got, err := s.store.ImageSupplySettings(s.ctx)
			if err != nil || got.LastReconciledAt != nil {
				t.Fatalf("unexpected sync completion %+v err=%v", got, err)
			}
			if tc.code == "reconcile_conflict" {
				if got.PausedReason != tc.code || got.PausedAt == nil || got.ConflictCount != 1 {
					t.Fatalf("conflict lost at deadline %+v", got)
				}
			} else if got.PausedReason != "" || got.PausedAt != nil || got.ConflictCount != 0 {
				t.Fatalf("unexpected integrity pause %+v", got)
			}
		})
	}
}

func TestImageSupplySyncPaginationDiagnostics(t *testing.T) {
	const first = `{"target_instance":"image-test","rows":[{"source_instance":"auth-test","account_id":1` + imageSyncTestRowRevision + `}],"next_after_account_id":1` + imageSyncTestVersion + `}`
	const second = `{"target_instance":"image-test","rows":[{"source_instance":"auth-test","account_id":2` + imageSyncTestRowRevision + `}]`
	const changed = `,"as_of":"2026-12-16T02:10:00Z","inventory_revision":"` + imageSyncTestEpoch + `:2","snapshot_revision":"v2"`
	for _, tc := range []struct {
		name, last, syncError, block string
	}{
		{"missing_cursor", second + imageSyncTestVersion + `}`, "invalid_response", "cursor_invalid"},
		{"repeated_cursor", second + `,"next_after_account_id":1` + imageSyncTestVersion + `}`, "invalid_response", "cursor_invalid"},
		{"version_changed", second + `,"next_after_account_id":null` + changed + `}`, "snapshot_incomplete", "snapshot_changed"},
		{"legacy_version", `{"target_instance":"image-test","rows":[{"source_instance":"auth-test","account_id":2}],"next_after_account_id":null}`, "snapshot_incomplete", "snapshot_unavailable"},
		{"stable_content_only", second + `,"next_after_account_id":null` + imageSyncTestVersion + `}`, "", "evidence_incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
			establishImageSyncTestEpoch(t, s)
			last := time.Now().UTC().Add(-time.Minute)
			if err := s.store.SetImageSupplyStatus(s.ctx, "", &last); err != nil {
				t.Fatal(err)
			}
			s.syncFailure(s.ctx, "account", store.ErrImageConflict)
			cursors := []string{"0", "1"}
			if tc.name == "stable_content_only" {
				// A complete ordinary scan supplies the baseline for one recovery read.
				cursors = append(cursors, "0", "1")
			}
			calls := 0
			s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || calls >= len(cursors) || r.URL.Query().Get("after_account_id") != cursors[calls] {
					t.Fatal("unexpected page request")
				}
				body := first
				if cursors[calls] == "1" {
					body = tc.last
				}
				calls++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			s.reconcile()
			if calls != len(cursors) || s.syncError.Load() != tc.syncError || s.storageFailed.Load() {
				t.Fatalf("pages=%d sync=%v worker_paused=%v", calls, s.syncError.Load(), s.storageFailed.Load())
			}
			got, err := s.store.ImageSupplySettings(s.ctx)
			if err != nil || got.LastReconciledAt == nil || got.PausedReason != "reconcile_conflict" ||
				got.ConflictCount != 1 || got.RecoveryBlockReason != tc.block {
				t.Fatalf("unexpected pause %+v err=%v", got, err)
			}
			if tc.syncError == "" && !got.LastReconciledAt.After(last) || tc.syncError != "" && !got.LastReconciledAt.Equal(last) {
				t.Fatalf("unexpected last successful sync %v", got.LastReconciledAt)
			}
		})
	}
}

func imageSyncRoundFixture(t *testing.T) (*imageSupplyService, string) {
	t.Helper()
	history, err := store.Open(":memory:", filepath.Join(t.TempDir(), "fixture.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = history.Close() })
	s := &imageSupplyService{ctx: t.Context(), store: history, client: &imageSupplyClient{
		base: "http://fixture.invalid", source: "auth-test", target: "image-test", http: &http.Client{}}}
	if err = history.ConfigureImageSupply(s.ctx, s.client.source, s.client.target); err != nil {
		t.Fatal(err)
	}
	establishImageSyncTestEpoch(t, s)
	// Seed one confirmed binding entirely in the local store.
	const email = "fixture@example.test"
	if _, _, err = history.SubmitImageLoginRequest(s.ctx, store.ImageLoginRequest{
		RequestKey: imageTestKey, Email: email, Password: "fixture-password"}); err != nil {
		t.Fatal(err)
	}
	if err = history.SaveImageLoginResult(s.ctx, claimBatchWork(t, s, "login"), store.ImageCredentials{
		AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpectedEmail: email}); err != nil {
		t.Fatal(err)
	}
	task := claimBatchWork(t, s, "control")
	if err = history.MarkImageTaskSent(s.ctx, task); err != nil {
		t.Fatal(err)
	}
	web, workspace, plan, balance := "fixture-user", "fixture-workspace", "free", 4
	rowRevision, usageRevision := int64(1), int64(0)
	asOf := time.Date(2026, 12, 16, 2, 10, 0, 0, time.UTC)
	row := store.ImageRemoteAccount{InventoryEpoch: imageSyncTestEpoch, RowRevision: &rowRevision, ProjectionAt: &asOf,
		ImageUsageSnapshot: store.ImageUsageSnapshot{UsageRevision: &usageRevision}, SourceInstance: s.client.source, AccountID: task.AccountID, OperationID: task.OperationID,
		DesiredState: "active", State: "ready", AcceptedRevision: task.ManagedRevision, ActiveRevision: task.ManagedRevision,
		CredentialRevision: 1, WebUserID: &web, WorkspaceID: &workspace, PlanType: &plan, QuotaRemaining: &balance}
	if err = history.ReconcileImageAccount(s.ctx, s.client.target, row); err != nil {
		t.Fatal(err)
	}
	// The source wire publishes the two protocol revisions, not AUTH's
	// internal comparison digests or epoch cache.
	row.InventoryEpoch, row.InventoryRowDigest, row.InventoryUsageDigest = "", "", ""
	row.InventoryUsageRevision, row.ProjectionAt = nil, nil
	row.ProjectionStale, row.ProjectionRowRevision = false, 0
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return s, `{"target_instance":"image-test","rows":[` + string(raw) + `],"next_after_account_id":null` + imageSyncTestVersion + `}`
}

func TestImageSupplySyncRoundOrdering(t *testing.T) {
	const empty = `{"target_instance":"image-test","rows":[],"next_after_account_id":null` + imageSyncTestVersion + `}`
	const noCursor = `{"target_instance":"image-test","rows":[]` + imageSyncTestVersion + `}`
	for _, tc := range []struct {
		name        string
		delayAt     int32
		newer       string
		lateFailure bool
	}{
		{"scan_then_error", 1, "error", false},
		{"scan_then_gap", 1, "gap", false},
		{"error_then_gap", 1, "gap", true},
		{"check_then_error", 2, "error", true},
		{"check_then_gap", 2, "gap", true},
		{"check_then_conflict", 2, "conflict", true},
		{"check_then_worker_pause", 2, "paused", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, full := imageSyncRoundFixture(t)
			logs := captureImageSyncLogs(t)
			last := time.Now().UTC().Add(-time.Minute)
			if err := s.store.SetImageSupplyStatus(s.ctx, "", &last); err != nil {
				t.Fatal(err)
			}
			if tc.delayAt == 2 {
				s.recordImagePause(s.ctx, "reconcile_conflict", store.ErrImageConflict)
			}
			ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
			s.ctx = ctx
			started, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || r.URL.Query().Get("after_account_id") != "0" {
					t.Error("unexpected request during overlapping scans")
					return nil, context.Canceled
				}
				body, status := full, http.StatusOK
				switch n := calls.Add(1); {
				case n == tc.delayAt:
					close(started)
					select {
					case <-resume:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					if tc.lateFailure {
						body = noCursor
					}
				case n > tc.delayAt:
					body = empty
					if tc.newer == "error" {
						status = http.StatusServiceUnavailable
					}
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			go func() {
				defer close(done)
				s.reconcile()
			}()
			defer func() { cancel(); <-done }()
			select {
			case <-started:
			case <-done:
				t.Fatal("old read exited before the expected request")
			case <-ctx.Done():
				t.Fatal("old read never started")
			}
			wantError, wantBlock := "", ""
			switch tc.newer {
			case "error":
				s.reconcile()
				wantError = "target_unavailable"
			case "gap":
				s.reconcile()
				if tc.delayAt == 2 {
					wantBlock = "evidence_incomplete"
				}
			case "conflict":
				s.recordImagePause(ctx, "target_state_regressed", store.ErrImageStale)
			case "paused":
				s.storageError(recoveryTestSQLiteError(10))
			}
			current, err := s.store.ImageSupplySettings(ctx)
			if err != nil || current.LastReconciledAt == nil || current.RecoveryBlockReason != wantBlock ||
				tc.newer == "error" && tc.delayAt == 1 && !current.LastReconciledAt.Equal(last) ||
				tc.newer == "gap" && !current.LastReconciledAt.After(last) ||
				tc.newer == "conflict" && (current.ConflictCount != 2 || current.PausedReason != "target_state_regressed") {
				t.Fatalf("newer result not published: %v", err)
			}
			close(resume)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("delayed read failed to finish")
			}
			final, err := s.store.ImageSupplySettings(ctx)
			if err != nil || !reflect.DeepEqual(final, current) || s.syncError.Load() != wantError || s.storageFailed.Load() != (tc.newer == "paused") {
				t.Fatalf("delayed result overwrote current diagnostics: sync=%v block=%q err=%v", s.syncError.Load(), final.RecoveryBlockReason, err)
			}
			summaries := imageSyncSummaries(t, logs.String())
			wantSummaries := 1
			if tc.newer == "gap" || tc.newer == "error" {
				wantSummaries++
			}
			if len(summaries) != wantSummaries {
				t.Fatalf("expected one summary per ordinary scan: %v", summaries)
			}
			if tc.delayAt == 1 {
				old := summaries[len(summaries)-1]
				if summaries[0]["round"] != "2" || old["round"] != "1" || old["result"] != "discarded" || old["reason"] != "superseded" ||
					old["completed_pages"] != "0" || old["completed_rows"] != "0" {
					t.Fatalf("late scan reported as a current outcome: %v", summaries)
				}
			} else if summaries[0]["round"] != "1" || summaries[0]["result"] != "complete" {
				t.Fatalf("independent recovery changed the prior scan summary: %v", summaries)
			}
			if tc.newer == "gap" {
				list, err := s.store.ListImageSupplyAccounts(ctx, store.ImageSupplyFilter{View: "bindings"})
				if err != nil || list.Overview == nil || list.Overview.Ready != 0 || list.Overview.QuotaRemaining != 0 ||
					len(list.Rows) != 1 || list.Rows[0].ImageSupply == nil || !list.Rows[0].ImageSupply.Stale || list.Rows[0].ImageSupply.Schedulable {
					t.Fatal("delayed read restored the missing binding")
				}
			}
		})
	}
}

func TestImageSupplySyncSettingsDiagnostics(t *testing.T) {
	status := http.StatusServiceUnavailable
	s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
	s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"target_instance":"image-test","rows":[],"next_after_account_id":null` + imageSyncTestVersion + `}`
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	check := func(code string, paused, reconciled bool) {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleSettings(w, httptest.NewRequest(http.MethodGet, "/api/image-supply/settings", nil))
		var got struct {
			Code   *string    `json:"sync_error"`
			Paused *bool      `json:"worker_paused"`
			Last   *time.Time `json:"last_reconciled_at"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil ||
			got.Code == nil || *got.Code != code || got.Paused == nil || *got.Paused != paused ||
			(got.Last != nil) != reconciled {
			t.Fatalf("settings %d: %s", w.Code, w.Body.String())
		}
	}
	s.reconcile()
	check("target_unavailable", false, false)
	status = http.StatusOK
	s.reconcile()
	check("", false, true)
	s.storageError(recoveryTestSQLiteError(10))
	check("", true, true)
}

func TestImageInventoryWorkerPausesWhenReceiptEpochChanges(t *testing.T) {
	const newEpoch = "f2f0c8af91234e5aa01072bc319bb422"
	for _, changedAt := range []string{"point", "put_response", "put_precondition"} {
		t.Run(changedAt, func(t *testing.T) {
			var points, writes int
			target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				epoch := imageSyncTestEpoch
				var row *store.ImageRemoteAccount
				switch r.Method {
				case http.MethodGet:
					points++
					if changedAt == "point" || changedAt == "put_precondition" && points == 2 {
						epoch = newEpoch
					}
				case http.MethodPut:
					writes++
					var payload map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
						t.Error(err)
					}
					if string(payload["expected_inventory_epoch"]) != strconv.Quote(imageSyncTestEpoch) {
						t.Error("missing epoch precondition")
					}
					if changedAt == "put_precondition" {
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"code":"inventory_epoch_changed"}`)
						return
					}
					var accountID int64
					var op string
					if _, err := fmt.Sscanf(filepath.Base(r.URL.Path), "%d", &accountID); err != nil {
						t.Error(err)
					}
					if err := json.Unmarshal(payload["operation_id"], &op); err != nil {
						t.Error(err)
					}
					epoch = newEpoch
					rowRev, usageRev := int64(1), int64(0)
					row = &store.ImageRemoteAccount{AccountID: accountID, SourceInstance: "auth-test", OperationID: op,
						RowRevision: &rowRev, ImageUsageSnapshot: store.ImageUsageSnapshot{UsageRevision: &usageRev},
						AcceptedRevision: 1, DesiredState: "active", State: "pending_validation"}
				default:
					t.Error("unexpected worker request")
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"target_instance": "image-test", "row": row,
					"inventory_revision": epoch + ":1", "as_of": time.Now().UTC()})
			})
			s, h, _ := newBatchLoginFixture(t, target)
			establishImageSyncTestEpoch(t, s)
			batchAdmit(t, h)
			s.executeLogin(claimBatchWork(t, s, "login"))
			control := claimBatchWork(t, s, "control")
			s.executeControl(control)
			wantWrites, wantReads := 1, 1
			switch changedAt {
			case "point":
				wantWrites = 0
			case "put_precondition":
				wantReads = 2
			}
			if points != wantReads || writes != wantWrites {
				t.Fatalf("worker calls points=%d writes=%d", points, writes)
			}
			guard, err := s.store.BeginImageSync(s.ctx)
			if err != nil || !guard.InventoryEpochPending || guard.InventoryEpoch != imageSyncTestEpoch ||
				guard.InventoryEpochCandidate != newEpoch || s.storageFailed.Load() || s.syncError.Load() != "snapshot_incomplete" {
				t.Fatalf("unexpected gate after worker receipt: %v", err)
			}
			receipt := batchQueryReceipt(t, h, imageTestKey)
			if receipt.OperationOutcome != "unknown" || receipt.Schedulable {
				t.Fatalf("receipt from candidate was used: %+v", receipt)
			}
			if task, err := s.store.ClaimImageTask(s.ctx, "control"); err != nil || task != nil {
				t.Fatalf("pending epoch allowed work: %v", err)
			}
		})
	}
}

func TestImageInventoryRestartFromZeroAfterEpochChangesOnLaterPage(t *testing.T) {
	const newEpoch = "f2f0c8af91234e5aa01072bc319bb422"
	s, full := imageSyncRoundFixture(t)
	var payload struct{ Rows []json.RawMessage }
	if err := json.Unmarshal([]byte(full), &payload); err != nil {
		t.Fatal(err)
	}
	var stored store.ImageRemoteAccount
	if err := json.Unmarshal(payload.Rows[0], &stored); err != nil {
		t.Fatal(err)
	}
	firstPageRow := strings.ReplaceAll(string(payload.Rows[0]), `"quota_remaining":4`, `"quota_remaining":9`)
	firstPageRow = strings.ReplaceAll(firstPageRow, `"row_revision":1`, `"row_revision":2`)
	firstPageRow = strings.ReplaceAll(firstPageRow, `"usage_revision":0`, `"usage_revision":1`)
	firstPageExtra := int64(stored.AccountID + 1)
	prior, err := s.store.ImageSupplySettings(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	failCandidate, failRetry := true, true
	s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		epoch, row, cursor := newEpoch, json.RawMessage(firstPageRow), (*int64)(nil)
		expected := "0"
		switch calls {
		case 1:
			epoch, row, cursor = imageSyncTestEpoch, payload.Rows[0], &stored.AccountID
		case 2:
			row = json.RawMessage(fmt.Sprintf(`{"source_instance":"auth-test","account_id":%d,"row_revision":1,"usage_revision":0}`, firstPageExtra))
			expected = strconv.FormatInt(stored.AccountID, 10)
		}
		if r.URL.Query().Get("after_account_id") != expected {
			t.Fatal("candidate did not begin at cursor zero")
		}
		if calls == 3 && failCandidate || calls == 4 && failRetry {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
		}
		body, err := json.Marshal(map[string]any{"target_instance": "image-test", "rows": []json.RawMessage{row},
			"next_after_account_id": cursor, "inventory_revision": epoch + ":1",
			"snapshot_revision": "content", "as_of": time.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	s.reconcile()
	mid, err := s.store.ImageSupplySettings(s.ctx)
	if err != nil || !mid.InventoryEpochPending || calls != 3 || !mid.LastReconciledAt.Equal(*prior.LastReconciledAt) {
		t.Fatalf("failed candidate changed committed coverage: %v", err)
	}
	staleGuard, err := s.store.BeginImageSync(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	failCandidate = false
	s.reconcile()
	if err != nil || calls != 4 {
		t.Fatalf("second candidate scan did not fail at the expected page: calls=%d err=%v", calls, err)
	}
	if err = s.store.CompleteImageInventoryEpoch(s.ctx, time.Now().UTC(), newEpoch, nil, staleGuard); !errors.Is(err, store.ErrImageStale) {
		t.Fatalf("previous retry guard was not fenced: %v", err)
	}
	failRetry = false
	s.reconcile()
	final, err := s.store.ImageSupplySettings(s.ctx)
	if err != nil || final.InventoryEpochPending || calls != 5 || !final.LastReconciledAt.After(*mid.LastReconciledAt) {
		t.Fatalf("retry did not commit the candidate: settings=%+v calls=%d err=%v", final, calls, err)
	}
}
