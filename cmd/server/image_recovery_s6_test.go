package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// This opt-in assessment reports observations, not an S6 acceptance verdict.
// The transport is in memory. All persistence is confined to disposable test databases.
func imageS6Assessment(t *testing.T) {
	t.Helper()
	if os.Getenv("KKAI_RUN_S6_ASSESSMENT") != "1" {
		t.Skip("synthetic assessment only: set KKAI_RUN_S6_ASSESSMENT=1; exit 0 does not certify S6")
	}
}

type imageS6Snapshot struct {
	pages          map[int64][]byte
	revision       string
	lastAfter      int64
	bytes, maxPage int
	preparation    time.Duration
}

func imageS6Rows(count, events int) []store.ImageRemoteAccount {
	rows := make([]store.ImageRemoteAccount, count)
	at := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	remaining, plan := 4, "free"
	for i := range rows {
		id := int64(i + 1)
		user, workspace := fmt.Sprintf("synthetic-user-%d", id), fmt.Sprintf("synthetic-workspace-%d", id)
		rows[i] = store.ImageRemoteAccount{SourceInstance: "src", AccountID: id, OperationID: fmt.Sprintf("synthetic-op-%d", id),
			DesiredState: "active", State: "ready", AcceptedRevision: 2, ActiveRevision: 2, CredentialRevision: 1,
			WebUserID: &user, WorkspaceID: &workspace, PlanType: &plan, QuotaRemaining: &remaining, CheckedAt: &at}
		for seq := 1; seq <= events; seq++ {
			rows[i].RecentUsage = append(rows[i].RecentUsage, store.ImageUsageEvent{
				Seq: int64(seq), At: at, Outcome: "success", Charge: "used"})
		}
		if events > 0 {
			revision := int64(events)
			rows[i].UsageRevision = &revision
		}
	}
	return rows
}

func imageS6Encode(t *testing.T, rows []store.ImageRemoteAccount) *imageS6Snapshot {
	t.Helper()
	return imageS6Fixture(t, rows, "")
}

// An explicit revision is an assumption supplied by a test scenario. The
// fixture does not establish that a real data source can make this guarantee.
func imageS6Fixture(t *testing.T, rows []store.ImageRemoteAccount, revision string) *imageS6Snapshot {
	t.Helper()
	started := time.Now()
	marshal := func(value any) []byte {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if revision == "" {
		revision = fmt.Sprintf("%x", sha256.Sum256(marshal([]any{"synthetic-content-v1", "src", rows})))
	}
	snapshot := &imageS6Snapshot{pages: make(map[int64][]byte), revision: revision}
	for start := 0; start < len(rows); start += 25 {
		end := min(start+25, len(rows))
		var after int64
		if start > 0 {
			after = rows[start-1].AccountID
		}
		var next *int64
		if end < len(rows) {
			id := rows[end-1].AccountID
			next = &id
		} else {
			snapshot.lastAfter = after
		}
		raw := marshal(struct {
			Target   string                     `json:"target_instance"`
			Rows     []store.ImageRemoteAccount `json:"rows"`
			Next     *int64                     `json:"next_after_account_id"`
			Revision string                     `json:"snapshot_revision"`
		}{"dst", rows[start:end], next, revision})
		snapshot.pages[after] = raw
		snapshot.bytes += len(raw)
		snapshot.maxPage = max(snapshot.maxPage, len(raw))
	}
	snapshot.preparation = time.Since(started)
	return snapshot
}

type imageS6ReadResult struct {
	imageRecoveryView
	reads, bytes, accepted int
	lastDelivered          bool
	elapsed                time.Duration
}

func imageS6Read(t *testing.T, view func(int) *imageS6Snapshot) imageS6ReadResult {
	t.Helper()
	return imageS6ReadObserved(t, view, nil)
}

func imageS6ReadObserved(t *testing.T, view func(int) *imageS6Snapshot, observe func()) imageS6ReadResult {
	t.Helper()
	var result imageS6ReadResult
	client := imageSupplyClient{base: "http://fixture.invalid", source: "src", target: "dst",
		http: &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
			if observe != nil {
				observe()
			}
			q := r.URL.Query()
			after, err := strconv.ParseInt(q.Get("after_account_id"), 10, 64)
			if err != nil || r.Method != http.MethodGet || r.URL.Path != "/internal/accounts" ||
				q.Get("source_instance") != "src" || q.Get("limit") != "25" || len(q) != 3 {
				t.Fatal("unexpected synthetic request")
			}
			snapshot := view(result.reads)
			raw, ok := snapshot.pages[after]
			if !ok {
				t.Fatal("synthetic fixture has no requested page")
			}
			result.reads++
			result.bytes += len(raw)
			result.lastDelivered = result.lastDelivered || after == snapshot.lastAfter
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw))}, nil
		})}}
	started := time.Now()
	result.imageRecoveryView = client.readRecoveryView(t.Context())
	result.accepted, result.elapsed = len(result.rows), time.Since(started)
	if result.block != "" && result.rows != nil {
		t.Fatal("rejected read retained partial evidence")
	}
	if observe != nil {
		observe()
		runtime.KeepAlive(result.rows)
	}
	return result
}

func imageS6AssertCoverage(t *testing.T, result imageS6ReadResult, expected []store.ImageRemoteAccount) {
	t.Helper()
	if result.block != "" || !result.lastDelivered || result.accepted != len(expected) {
		t.Fatalf("incomplete coverage: block=%q last_delivered=%t accepted=%d expected=%d",
			result.block, result.lastDelivered, result.accepted, len(expected))
	}
	// Compare against the source fixtures, independently of sameRecoveryReceipt.
	for i, want := range expected {
		if got, ok := result.rows[want.AccountID]; !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("unexpected member or contents at position %d", i)
		}
	}
}

func imageS6AssertStable(t *testing.T, result imageS6ReadResult, snapshot *imageS6Snapshot, expected []store.ImageRemoteAccount) {
	t.Helper()
	imageS6AssertCoverage(t, result, expected)
	wantReads, wantBytes := len(snapshot.pages), snapshot.bytes
	if wantReads > 1 {
		wantReads++
		wantBytes += len(snapshot.pages[0])
	}
	if result.reads != wantReads || result.bytes != wantBytes {
		t.Fatalf("stable control: reads=%d bytes=%d want_reads=%d want_bytes=%d", result.reads, result.bytes, wantReads, wantBytes)
	}
}

// Use only paused records in the local decision experiment. No accounts,
// credentials or workers are involved. Each trial starts from the same state.
func imageS6PausedRows() []store.ImageRemoteAccount {
	rows := make([]store.ImageRemoteAccount, 26)
	for i := range rows {
		rows[i] = store.ImageRemoteAccount{SourceInstance: "src", AccountID: int64(i + 1),
			OperationID: fmt.Sprintf("synthetic-op-%d", i+1), DesiredState: "paused", State: "paused",
			AcceptedRevision: 1, ActiveRevision: 1}
	}
	return rows
}

func imageS6Trial(t *testing.T, initial []store.ImageRemoteAccount, view func(int) *imageS6Snapshot) (imageS6ReadResult, bool) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "synthetic.db")
	s, err := store.Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.ConfigureImageSupply(ctx, "src", "dst"); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seen := make(map[int64]string, len(initial))
	for _, row := range initial {
		seen[row.AccountID] = row.OperationID
		if _, err := db.ExecContext(ctx, `INSERT INTO image_bindings
(id,source_instance,target_instance,auth_account_id,managed_revision,accepted_revision,active_revision,desired_state,state,remote_json,updated_at)
VALUES (?1,'src','dst',?1,1,1,1,'paused','paused',json_object('operation_id',?2),1)`, row.AccountID, row.OperationID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO image_tasks
(binding_id,operation_id,managed_revision,desired_state,state,phase,sent,created_at,updated_at)
SELECT id,json_extract(remote_json,'$.operation_id'),1,'paused','done','apply',1,1,1 FROM image_bindings`); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordImageConflict(ctx, "reconcile_conflict", store.ErrImageConflict, store.NewImageConflictEvent()); err != nil {
		t.Fatal(err)
	}
	guard, err := s.BeginImageSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	if err := s.CompleteImageSupplySync(ctx, at, seen, "", guard); err != nil {
		t.Fatal(err)
	}
	check, err := s.BeginImageRecoveryCheck(ctx, at)
	if err != nil || check == nil {
		t.Fatalf("missing synthetic pause: %v", err)
	}
	result := imageS6Read(t, view)
	evidence, block := result.evidence()
	if block != "" && evidence != nil {
		t.Fatal("blocked check retained evidence")
	}
	if err := s.FinishImageRecoveryCheck(ctx, check, evidence, block); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.ImageSupplySettings(ctx)
	if err != nil || cfg.LastReconciledAt == nil || !cfg.LastReconciledAt.Equal(at) {
		t.Fatalf("unexpected local scan timestamp: %v", err)
	}
	var audits int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM store_meta WHERE key LIKE 'image_supply_recovery_v1:%'").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if cfg.PausedReason == "" {
		if block != "" || cfg.PausedAt != nil || audits != 1 {
			t.Fatal("blocked or unaudited synthetic clearance")
		}
		return result, true
	}
	if cfg.PausedReason != "reconcile_conflict" || cfg.PausedAt == nil || audits != 0 ||
		cfg.RecoveryBlockReason != block {
		t.Fatal("rejected check lost pause or recorded a clearance")
	}
	return result, false
}

func TestImageRecoveryS6EvidenceAssessment(t *testing.T) {
	imageS6Assessment(t)
	t.Run("single_page_control", func(t *testing.T) {
		rows := imageS6PausedRows()[:25]
		snapshot := imageS6Encode(t, rows)
		result, cleared := imageS6Trial(t, rows, func(int) *imageS6Snapshot { return snapshot })
		imageS6AssertStable(t, result, snapshot, rows)
		if !cleared {
			t.Fatal("stable single-page control did not complete the local check")
		}
	})
	for _, count := range []int{1154, 2308} {
		t.Run(fmt.Sprintf("display_churn_%d", count), func(t *testing.T) {
			// Alternate two plans on every read, including the final reread.
			// All rows change, even on pages that have already been read.
			initial, updated := imageS6Rows(count, 0), imageS6Rows(count, 0)
			at := time.Date(2026, 12, 16, 0, 1, 0, 0, time.UTC)
			for i := range updated {
				updated[i].NextCheckAt = &at
			}
			for _, model := range []string{"content", "versioned_fixture"} {
				revision := ""
				if model == "versioned_fixture" {
					revision = "synthetic-epoch-1-change-0"
				}
				a, b := imageS6Fixture(t, initial, revision), imageS6Fixture(t, updated, revision)
				if (a.revision == b.revision) != (revision != "") {
					t.Fatal("invalid fixture versions")
				}
				completed, delivered := 0, 0
				var longest, gap time.Duration
				for round := 0; round < 3; round++ {
					views := [2]*imageS6Snapshot{a, b}
					if round%2 == 1 {
						views[0], views[1] = b, a
					}
					result := imageS6Read(t, func(read int) *imageS6Snapshot { return views[read%2] })
					if result.lastDelivered {
						delivered++
					}
					if result.block == "" {
						expected := make([]store.ImageRemoteAccount, count)
						for i := range expected {
							expected[i] = initial[i]
							if (i/25+round)%2 == 1 {
								expected[i] = updated[i]
							}
						}
						imageS6AssertCoverage(t, result, expected)
						if result.reads != len(a.pages)+1 {
							t.Fatal("unexpected page count including reread")
						}
						completed++
						gap = 0
					} else {
						gap += result.elapsed
						longest = max(longest, gap)
					}
					t.Logf("model=%s round=%d reads=%d accepted=%d last_delivered=%t block=%q read_ms=%.3f",
						model, round+1, result.reads, result.accepted, result.lastDelivered, result.block, float64(result.elapsed)/float64(time.Millisecond))
				}
				t.Logf("model=%s rows=%d display_completed=%d/3 last_delivered=%d/3 longest_failed_reads_ms=%.3f no_waits=true",
					model, count, completed, delivered, float64(longest)/float64(time.Millisecond))
				if revision != "" && completed != 3 {
					t.Fatal("display-only control did not complete three exact traversals")
				}
			}
		})
	}

	for _, model := range []string{"content", "versioned_fixture"} {
		t.Run(model, func(t *testing.T) { imageS6EvidenceWindow(t, model == "versioned_fixture") })
	}
	t.Run("frozen_copy_control", func(t *testing.T) {
		initial, changed := imageS6PausedRows(), imageS6PausedRows()
		changed[25].State, changed[25].TerminalBlocked = "removed", true
		frozen := imageS6Fixture(t, initial, "epoch-1-change-0")
		live := imageS6Fixture(t, changed, "epoch-1-change-1")
		for _, mode := range []string{"frozen", "fresh"} {
			result, cleared := imageS6Trial(t, initial, func(read int) *imageS6Snapshot {
				// In both cases the source changes after delivering the last page.
				if read >= 2 && mode == "fresh" {
					return live
				}
				return frozen
			})
			if result.reads != 3 || !result.lastDelivered {
				t.Fatal("comparison did not reach the final reread")
			}
			if mode == "fresh" && result.block != "snapshot_changed" {
				t.Fatal("fresh read did not reject the changed version")
			}
			if result.block == "" {
				imageS6AssertCoverage(t, result, initial)
			}
			_, block := result.evidence()
			t.Logf("reread=%s reads=%d accepted=%d last_delivered=%t read_block=%q evidence_block=%q synthetic_false_clearance=%t",
				mode, result.reads, result.accepted, result.lastDelivered, result.block, block, cleared)
			if cleared {
				t.Fatal("changed source cleared a synthetic pause")
			}
		}
	})
	t.Log("Synthetic reads and local decisions only. Source guarantees remain unverified.")
}

func imageS6EvidenceWindow(t *testing.T, versioned bool) {
	t.Helper()
	// The event schedule is independent of the responses. Read 1 is the
	// first page, read 2 the last page, and read 3 the first-page reread.
	// Distinct source epochs are simulated labels, never real restarts.
	fixture := func(rows []store.ImageRemoteAccount, label string) *imageS6Snapshot {
		if !versioned {
			label = ""
		}
		return imageS6Fixture(t, rows, label)
	}
	initial := imageS6PausedRows()
	first := fixture(initial, "epoch-1-change-0")
	stable, stableCleared := imageS6Trial(t, initial, func(int) *imageS6Snapshot { return first })
	imageS6AssertStable(t, stable, first, initial)
	if _, block := stable.evidence(); stableCleared || block != "snapshot_unavailable" {
		t.Fatal("identical pages alone must not clear a pause")
	}
	t.Log("stable_multipage=read_complete evidence_block=snapshot_unavailable cleared=false")
	cases := []struct {
		name       string
		beforeRead int
		afterLabel string
	}{
		{"equal_count_member_replacement", 2, "epoch-1-change-1"},
		{"terminal_change_visible", 2, "epoch-1-change-1"},
		{"key_change_then_restore", 2, "epoch-1-change-2"},
		{"terminal_after_last_page", 3, "epoch-1-change-1"},
		{"restart_identical_payload", 2, "epoch-2-change-0"},
		{"store_switch_identical_payload", 2, "epoch-3-change-0"},
		{"backup_restore_identical_payload", 3, "epoch-4-change-0"},
	}
	accepted, delivered, cleared := 0, 0, 0
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := imageS6PausedRows()
			switch tc.name {
			case "equal_count_member_replacement":
				changed[25].AccountID = 27
			case "terminal_change_visible", "terminal_after_last_page":
				changed[25].State, changed[25].TerminalBlocked = "removed", true
			case "key_change_then_restore":
				changed[25].ActiveRevision++
				if imageS6Encode(t, changed).revision == imageS6Encode(t, initial).revision {
					t.Fatal("intermediate change was not observable")
				}
				changed[25].ActiveRevision--
			}
			after := fixture(changed, tc.afterLabel)
			result, falseClearance := imageS6Trial(t, initial, func(read int) *imageS6Snapshot {
				if read+1 < tc.beforeRead {
					return first
				}
				return after
			})
			if result.reads != tc.beforeRead && result.reads != 3 {
				t.Fatal("fixture did not reach the scheduled change")
			}
			if result.lastDelivered {
				delivered++
			}
			if result.block == "" {
				imageS6AssertCoverage(t, result, initial)
				accepted++
			}
			if falseClearance {
				cleared++
			}
			_, block := result.evidence()
			t.Logf("before_read=%d reads=%d accepted=%d last_delivered=%t read_block=%q evidence_block=%q synthetic_false_clearance=%t",
				tc.beforeRead, result.reads, result.accepted, result.lastDelivered, result.block, block, falseClearance)
			if versioned && (result.block != "snapshot_changed" || result.reads != tc.beforeRead) {
				t.Error("changed evidence was not rejected at the first observation")
			}
		})
	}
	t.Logf("counterexamples=%d last_delivered=%d insufficient_evidence_accepted=%d synthetic_false_clearances=%d",
		len(cases), delivered, accepted, cleared)
	if cleared != 0 {
		t.Error("insufficient evidence cleared a synthetic pause")
	}
}

func TestImageRecoveryS6CostAssessment(t *testing.T) {
	imageS6Assessment(t)
	for _, count := range []int{1154, 2308} {
		for _, events := range []int{0, 64} {
			t.Run(fmt.Sprintf("rows_%d_events_%d", count, events), func(t *testing.T) {
				rows := imageS6Rows(count, events)
				snapshot := imageS6Encode(t, rows)
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				result := imageS6Read(t, func(int) *imageS6Snapshot { return snapshot })
				runtime.ReadMemStats(&after)
				imageS6AssertStable(t, result, snapshot, rows)
				t.Logf("assessment_only=true rows=%d events_per_row=%d pages=%d scan_bytes=%d max_page_bytes=%d reads=%d received_bytes=%d accepted=%d block=%q fixture_encode_ms=%.3f read_ms=%.3f process_alloc_delta_bytes=%d",
					count, events, len(snapshot.pages), snapshot.bytes, snapshot.maxPage, result.reads, result.bytes, result.accepted, result.block,
					float64(snapshot.preparation)/float64(time.Millisecond), float64(result.elapsed)/float64(time.Millisecond), after.TotalAlloc-before.TotalAlloc)

				// Use a separate pass so ReadMemStats does not affect the timed read.
				// Request boundaries include the previous page's decoding and merge;
				// the final sample retains the returned rows. These are process-wide
				// samples, not a continuous peak or an isolated client-memory bound.
				runtime.GC()
				var memory runtime.MemStats
				runtime.ReadMemStats(&memory)
				baseline, high, samples := memory.HeapAlloc, memory.HeapAlloc, 1
				observe := func() {
					runtime.ReadMemStats(&memory)
					high = max(high, memory.HeapAlloc)
					samples++
				}
				sampled := imageS6ReadObserved(t, func(int) *imageS6Snapshot { return snapshot }, observe)
				imageS6AssertStable(t, sampled, snapshot, rows)
				if samples != sampled.reads+2 {
					t.Fatalf("heap sampling missed a boundary: samples=%d reads=%d", samples, sampled.reads)
				}
				t.Logf("assessment_only=true heap_measurement=separate_pass heap_samples=%d process_heap_baseline_bytes=%d process_heap_sampled_high_bytes=%d process_heap_sampled_increase_bytes=%d",
					samples, baseline, high, high-baseline)
			})
		}
	}
	t.Run("response_limit", func(t *testing.T) {
		rows := imageS6Rows(1, 0)
		const limit = 1 << 20
		base := imageS6Encode(t, rows)
		padded := *rows[0].WebUserID + strings.Repeat("x", limit-base.maxPage)
		rows[0].WebUserID = &padded
		for _, size := range []int{limit, limit + 1} {
			snapshot := imageS6Encode(t, rows)
			if snapshot.maxPage != size {
				t.Fatalf("unexpected fixture size %d", snapshot.maxPage)
			}
			result := imageS6Read(t, func(int) *imageS6Snapshot { return snapshot })
			if size == limit {
				imageS6AssertStable(t, result, snapshot, rows)
			} else if result.reads != 1 || result.accepted != 0 || result.block != "evidence_incomplete" {
				t.Fatalf("oversized response: reads=%d accepted=%d block=%q", result.reads, result.accepted, result.block)
			}
			t.Logf("assessment_only=true response_bytes=%d accepted=%d block=%q", snapshot.maxPage, result.accepted, result.block)
			padded += "x"
		}
	})
	t.Log("Costs exclude network, Python projection/hash, remote storage and AUTH commits; allocation delta and sampled heap high water are process-wide observations, not peak memory or a worst-case capacity bound")
}
