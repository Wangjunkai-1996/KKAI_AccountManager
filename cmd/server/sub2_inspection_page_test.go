package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func inspectionPageRows(ids []int64, status string) []map[string]any {
	rows := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, map[string]any{"id": id, "platform": "openai", "type": "oauth", "status": status})
	}
	return rows
}

func TestInspectionObserverDetailTimeoutKeepsInventory(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/accounts":
			writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{901, 902}, "error"), "page": 1, "pages": 1, "total": 2})
		case "/admin/accounts/902":
			close(started)
			<-r.Context().Done()
		default:
			f.handle(w, r)
		}
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	before, err := f.store.InspectionInventorySequence(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspectionWithBudget(ctx, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	default:
		t.Fatal("timed-out detail was never requested")
	}
	snap, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || !snap.Complete || snap.AttemptSeq != before+1 || len(snap.Findings) != 2 ||
		snap.Findings[0].State != "pending" || snap.Findings[1].State != "unverified" || !f.service.inspectionDispatchAllowed() {
		t.Fatalf("remote timeout poisoned healthy storage: %+v err=%v failed=%v", snap, err, f.service.inspectionStorageFailed.Load())
	}
	if !f.service.processNextInspection() {
		t.Fatal("healthy B did not receive an actual inspection claim")
	}
	after, err := f.store.ListInspectionFindings(ctx, "fixture")
	if err != nil || after[0].ClaimVersion <= snap.Findings[0].ClaimVersion || after[1].ClaimVersion != snap.Findings[1].ClaimVersion {
		t.Fatalf("unexpected claim after timeout: %+v %v", after, err)
	}
}

func TestInspectionObserverContinuesAfterFirstPageDetailTimeout(t *testing.T) {
	f := newMonitorFixture(t)
	ctx := context.Background()
	var lastPage atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/accounts" {
			<-r.Context().Done()
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		lastPage.Store(int64(page))
		status := "error"
		if page == 2 {
			status = "active"
		}
		writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{int64(page)}, status), "page": page, "pages": 2, "total": 2, "page_size": 1})
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if err := f.service.observeInspectionWithBudget(ctx, 100*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	first, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || first.Complete || first.FailureCode != "pagination_in_progress" || len(first.Findings) != 1 || first.Findings[0].State != "unverified" {
		t.Fatalf("timeout prevented page progress: %+v %v", first, err)
	}
	if err := f.service.observeInspection(ctx); err != nil || lastPage.Load() != 2 {
		t.Fatalf("did not continue to page two: page=%d err=%v", lastPage.Load(), err)
	}
	last, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || !last.Complete || last.AttemptSeq != first.AttemptSeq+1 || !reflect.DeepEqual(last.RemoteIDs, []int64{1, 2}) ||
		!reflect.DeepEqual(last.Findings, first.Findings) || f.service.inspectionStorageFailed.Load() {
		t.Fatalf("second page lost first-page observation: %+v %v", last, err)
	}
}

func TestInspectionObserverOnlyRefreshesCurrentPage(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("second_page_failure_%v", fail), func(t *testing.T) {
			ctx := context.Background()
			f := newMonitorFixture(t)
			if err := f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: f.service.monitorState.MonitorInstance,
				ObservedAt: time.Now(), Complete: true}); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/admin/accounts" {
					page, _ := strconv.Atoi(r.URL.Query().Get("page"))
					if page == 2 && fail {
						w.WriteHeader(503)
						return
					}
					writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{int64(page * 10)}, "error"), "page": page, "pages": 2, "total": 2, "page_size": 1})
					return
				}
				id, _ := strconv.ParseInt(r.URL.Path[len("/admin/accounts/"):], 10, 64)
				writeRecoveryEnvelope(w, inspectionPageRows([]int64{id}, "error")[0])
			}))
			defer server.Close()
			f.service.sub2.baseURL = server.URL
			if err := f.service.observeInspection(ctx); err != nil {
				t.Fatal(err)
			}
			first, err := f.store.LastInspectionInventory(ctx, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			if err := f.service.observeInspection(ctx); (err != nil) != fail {
				t.Fatalf("second page: %v", err)
			}
			last, err := f.store.LastInspectionInventory(ctx, "fixture")
			if err != nil || last.Complete == fail || !reflect.DeepEqual(first.Findings[0], last.Findings[0]) {
				t.Fatalf("early observation changed: first=%+v last=%+v err=%v", first, last, err)
			}
			if fail && (!last.LastCompleteAt.Equal(*first.LastCompleteAt) || len(last.Findings) != 1) || !fail && (len(last.Findings) != 2 || len(last.ErrorIDs) != 2) {
				t.Fatalf("unexpected cumulative inventory: %+v", last)
			}
		})
	}
}

func TestInspectionObserverRejectsSupersededPage(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		t.Run(fmt.Sprintf("in_flight_%v", inFlight), func(t *testing.T) {
			ctx := context.Background()
			f := newRecoveryFixture(t, false)
			seedPendingInspection(t, f)
			pilotInspection(t, f)
			if !f.service.processNextInspection() || !f.service.processNextRecovery() {
				t.Fatal("initial recovery did not complete")
			}
			parent := f.state(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var pages []int
			var pagesMu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/admin/accounts" {
					f.handle(w, r)
					return
				}
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				pagesMu.Lock()
				pages = append(pages, page)
				pagesMu.Unlock()
				if page == 2 && inFlight {
					close(entered)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{int64(900 + page)}, "active"), "page": page, "pages": 2, "total": 2, "page_size": 1})
			}))
			defer server.Close()
			f.service.sub2.baseURL = server.URL
			if err := f.service.observeInspection(ctx); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			if inFlight {
				go func() { result <- f.service.observeInspection(ctx) }()
				<-entered
			}
			f.mu.Lock()
			f.probeBody = "data: {\"type\":\"error\",\"error\":\"Token revoked (401): Encountered invalidated oauth token for user, failing request\"}\n\n"
			f.mu.Unlock()
			forceDueRecheck(t, f)
			if !f.service.processNextRecheck() {
				t.Fatal("recheck did not run")
			}
			before, err := f.store.LastInspectionInventory(ctx, "fixture")
			if err != nil || before.Complete || before.FailureCode != "recheck_observed_error" || len(before.Findings) != 1 || before.Findings[0].OwnerTaskID == parent.ID {
				t.Fatalf("missing new recheck generation: %+v %v", before, err)
			}
			if inFlight {
				close(release)
				err = <-result
			} else {
				err = f.service.observeInspection(ctx)
			}
			if !errors.Is(err, store.ErrInspectionStale) {
				t.Fatalf("superseded page result: %v", err)
			}
			after, err := f.store.LastInspectionInventory(ctx, "fixture")
			if err != nil || !reflect.DeepEqual(before, after) || f.service.inspectionStorageFailed.Load() {
				t.Fatalf("stale page changed recheck: before=%+v after=%+v err=%v", before, after, err)
			}
			if err := f.service.observeInspection(ctx); err != nil {
				t.Fatal(err)
			}
			pagesMu.Lock()
			defer pagesMu.Unlock()
			if pages[len(pages)-1] != 1 {
				t.Fatalf("cursor not restarted: %v", pages)
			}
		})
	}
}

func TestInspectionObserverRecheckCreatesInitialFence(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t, false)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	if !f.service.processNextInspection() || !f.service.processNextRecovery() {
		t.Fatal("initial recovery did not run")
	}
	if _, err := f.db.Exec("DELETE FROM sub2_inspection_inventory"); err != nil {
		t.Fatal(err)
	}
	seq, err := f.store.InspectionInventorySequence(ctx, "fixture")
	if err != nil || seq != 0 {
		t.Fatalf("expected absent inventory: %d %v", seq, err)
	}
	f.mu.Lock()
	f.probeBody = "data: {\"type\":\"error\",\"error\":\"Token revoked (401): Encountered invalidated oauth token for user, failing request\"}\n\n"
	f.mu.Unlock()
	forceDueRecheck(t, f)
	if !f.service.processNextRecheck() {
		t.Fatal("recheck did not run")
	}
	before, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || before.AttemptSeq != 1 || before.CompleteSeq != 0 || before.Complete || before.Instance != "" || before.FailureCode != "recheck_observed_error" || len(before.Findings) != 1 || before.Findings[0].OwnerTaskID == 0 {
		t.Fatalf("bad initial fence: %+v %v", before, err)
	}
	if _, err := f.store.RecordInspectionPage(ctx, store.InspectionInventory{Destination: "fixture", Instance: "new", ObservedAt: time.Now(), Complete: true}, nil, seq); !errors.Is(err, store.ErrInspectionStale) {
		t.Fatalf("first observer overwrote placeholder: %v", err)
	}
	after, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("failed first page changed recheck: %+v %v", after, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "1" {
			t.Errorf("new instance requested wrong page: %s", r.URL.RawQuery)
		}
		writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{901}, "active"), "page": 1, "pages": 2, "total": 2, "page_size": 1})
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	restarted := newSub2RecoveryService(f.store, nil, f.service.sub2)
	defer restarted.Stop()
	if err := restarted.observeInspection(ctx); err != nil {
		t.Fatal(err)
	}
	stub, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || stub.AttemptSeq != before.AttemptSeq+1 || stub.Complete || stub.Instance != restarted.monitorState.MonitorInstance || len(stub.Findings) != 1 || stub.Findings[0].ID != before.Findings[0].ID {
		t.Fatalf("restarted observer did not preserve the placeholder generation: %+v %v", stub, err)
	}
}

func TestInspectionObserverPersistenceFailureBlocksActualClaim(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/accounts" {
			writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{901}, "error"), "page": 1, "pages": 1, "total": 1})
			return
		}
		f.handle(w, r)
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if _, err := f.db.Exec(`CREATE TRIGGER reject_inventory BEFORE UPDATE ON sub2_inspection_inventory
		BEGIN SELECT RAISE(ABORT,'fixture persistence failure'); END`); err != nil {
		t.Fatal(err)
	}
	before, err := f.store.ListInspectionFindings(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspection(ctx); err == nil || !f.service.inspectionStorageFailed.Load() || f.service.processNextInspection() {
		t.Fatalf("storage fault did not block real claim: %v", err)
	}
	after, err := f.store.ListInspectionFindings(ctx, "fixture")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("storage fault changed task: %+v %v", after, err)
	}
	if _, err := f.db.Exec("DROP TRIGGER reject_inventory"); err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspection(ctx); err != nil || !f.service.processNextInspection() {
		t.Fatalf("recovery did not resume actual claim: %v", err)
	}
}

func TestInspectionObserverRestartAndCancel(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	var calls atomic.Int64
	var lastPage atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		lastPage.Store(int64(page))
		writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{int64(page)}, "active"), "page": page, "pages": 2, "total": 2, "page_size": 1})
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if err := f.service.observeInspection(ctx); err != nil {
		t.Fatal(err)
	}
	first, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	restarted := newSub2RecoveryService(f.store, nil, f.service.sub2)
	defer restarted.Stop()
	if restarted.inspectionDispatchAllowed() {
		t.Fatal("restart bypassed unconfirmed storage health")
	}
	if err := restarted.observeInspection(ctx); err != nil || lastPage.Load() != 1 || restarted.inspectionSummary().Counts != nil {
		t.Fatalf("restart reused old page or complete state: %v page=%d", err, lastPage.Load())
	}
	partial, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || partial.AttemptSeq != first.AttemptSeq+1 || partial.Instance == first.Instance {
		t.Fatalf("restart did not consume prior sequence: %+v %v", partial, err)
	}
	if err := restarted.observeInspection(ctx); err != nil || !restarted.inspectionSummary().Complete {
		t.Fatalf("new instance never completed: %v", err)
	}
	for _, failed := range []bool{false, true} {
		restarted.setInspectionStorageHealthy(!failed)
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		before := calls.Load()
		if err := restarted.observeInspection(canceled); !errors.Is(err, context.Canceled) || calls.Load() != before || restarted.inspectionCursor != nil || restarted.inspectionStorageFailed.Load() != failed {
			t.Fatalf("caller cancel changed storage or dispatched: %v", err)
		}
	}
}

// Return a complete authenticated response while expiring only its HTTP context
// at EOF. This deterministically separates remote timeout from local receipt work.
type inspectionDeadlineBody struct {
	*bytes.Reader
	ctx context.Context
}

func (b *inspectionDeadlineBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		<-b.ctx.Done()
	}
	return n, err
}
func (b *inspectionDeadlineBody) Close() error { return nil }

func TestInspectionObserverReceiptLocalBudget(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("receipt_write_failure_%v", fail), func(t *testing.T) {
			ctx := context.Background()
			f := newRecoveryFixture(t, false)
			seedPendingInspection(t, f)
			pilotInspection(t, f)
			if !f.service.processNextInspection() {
				t.Fatal("missing initial inspection")
			}
			f.applyReplyLostOnce = true
			if !f.service.processNextRecovery() {
				t.Fatal("missing initial apply")
			}
			task := f.state(t)
			original := task.BindingSnapshot.ApplyFindingID
			checkReceipt := func(want string) {
				t.Helper()
				var actual string
				if err := f.db.QueryRow("SELECT operation_state FROM sub2_inspection_findings WHERE id=?", original).Scan(&actual); err != nil || actual != want {
					t.Fatalf("receipt=%q want=%q err=%v", actual, want, err)
				}
			}
			checkReceipt("unknown")
			f.detailStatus = "active"
			f.service.sub2.client = &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				if r.URL.Path == "/admin/accounts" {
					writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{901}, "active"), "page": 1, "pages": 1, "total": 1})
					return w.Result(), nil
				}
				f.handle(w, r)
				resp := w.Result()
				resp.Body = &inspectionDeadlineBody{Reader: bytes.NewReader(w.Body.Bytes()), ctx: r.Context()}
				return resp, nil
			})}
			before, err := f.store.LastInspectionInventory(ctx, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			if fail {
				if _, err := f.db.Exec(`CREATE TRIGGER reject_receipt BEFORE UPDATE OF operation_state ON sub2_inspection_findings
					WHEN OLD.operation_state IN ('dispatched','unknown') AND NEW.operation_state=''
					BEGIN SELECT RAISE(ABORT,'receipt persist failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			err = f.service.observeInspectionWithBudget(ctx, 30*time.Millisecond)
			after, readErr := f.store.LastInspectionInventory(ctx, "fixture")
			if readErr != nil {
				t.Fatal(readErr)
			}
			if fail {
				var persist *inspectionReceiptPersistenceError
				if !errors.As(err, &persist) || !f.service.inspectionStorageFailed.Load() || after.Complete || after.FailureCode != "receipt_persist_failed" ||
					after.AttemptSeq != before.AttemptSeq+1 || after.CompleteSeq != before.CompleteSeq || !after.LastCompleteAt.Equal(*before.LastCompleteAt) || len(after.Findings) != 1 {
					t.Fatalf("receipt failure hidden by page success: before=%+v after=%+v err=%v", before, after, err)
				}
				checkReceipt("unknown")
				if _, err := f.db.Exec("DROP TRIGGER reject_receipt"); err != nil {
					t.Fatal(err)
				}
				if err := f.service.observeInspectionWithBudget(ctx, 30*time.Millisecond); err != nil {
					t.Fatal(err)
				}
			} else if err != nil || !after.Complete {
				t.Fatalf("remote timeout prevented local confirmation: %+v %v", after, err)
			}
			checkReceipt("")
			if !f.service.inspectionDispatchAllowed() || !f.service.inspectionSummary().Complete || f.applyCalls != 1 {
				t.Fatal("receipt did not settle without replay")
			}
		})
	}
}

func TestInspectionObserverCancellationStopsDetails(t *testing.T) {
	for _, stop := range []string{"caller", "service", "deadline"} {
		t.Run(stop, func(t *testing.T) {
			f := newMonitorFixture(t)
			started := make(chan struct{})
			var once sync.Once
			var details atomic.Int64
			ids := make([]int64, 20)
			for i := range ids {
				ids[i] = int64(i + 1)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/admin/accounts" {
					writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows(ids, "error"), "page": 1, "pages": 1, "total": len(ids)})
					return
				}
				details.Add(1)
				once.Do(func() { close(started) })
				<-r.Context().Done()
			}))
			defer server.Close()
			f.service.sub2.baseURL = server.URL
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if stop == "deadline" {
				var deadlineCancel context.CancelFunc
				ctx, deadlineCancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer deadlineCancel()
			}
			result := make(chan error, 1)
			go func() { result <- f.service.observeInspection(ctx) }()
			<-started
			if stop == "service" {
				f.service.cancel()
			} else if stop == "caller" {
				cancel()
			}
			err := <-result
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("cancel returned %v", err)
			}
			seq, err := f.store.InspectionInventorySequence(context.Background(), "fixture")
			if err != nil || seq != 0 || f.service.inspectionCursor != nil || f.service.inspectionStorageFailed.Load() || f.service.inspectionStoreReady.Load() || details.Load() > 8 {
				t.Fatalf("cancel persisted or dispatched more work: seq=%d details=%d err=%v", seq, details.Load(), err)
			}
		})
	}
}

func TestInspectionObserverLocalReadFailureBoundaries(t *testing.T) {
	ctx := context.Background()
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/admin/accounts" {
			writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{901}, "error"), "page": 1, "pages": 1, "total": 1})
			return
		}
		f.handle(w, r)
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if _, err := f.db.Exec("ALTER TABLE sub2_inspection_inventory RENAME TO hidden_inventory"); err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspection(ctx); err == nil || calls.Load() != 0 || !f.service.inspectionStorageFailed.Load() {
		t.Fatalf("sequence read failure did not stop page: %v calls=%d", err, calls.Load())
	}
	if _, err := f.db.Exec("ALTER TABLE hidden_inventory RENAME TO sub2_inspection_inventory"); err != nil {
		t.Fatal(err)
	}
	// A missing account referenced by one binding is an individual evidence
	// failure, not a reason to stop independently verifiable targets globally.
	if _, err := f.db.Exec("UPDATE sub2_imports SET account_id=999999 WHERE account_id=?", f.account.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspection(ctx); err != nil || f.service.inspectionStorageFailed.Load() {
		t.Fatalf("single account evidence failure poisoned storage: %v", err)
	}
	snap, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || !snap.Complete || len(snap.Findings) != 1 || snap.Findings[0].ObservationReason != "account_unavailable" {
		t.Fatalf("single account not recorded as unverified: %+v %v", snap, err)
	}
}

func TestInspectionObserverAccountIDPrecision(t *testing.T) {
	f := newMonitorFixture(t)
	ctx := context.Background()
	ids := []int64{9007199254740995, 9007199254740996}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin/accounts" {
			rows := inspectionPageRows(ids, "error")
			rows[0]["id"] = strconv.FormatInt(ids[0], 10)
			writeRecoveryEnvelope(w, map[string]any{"items": rows, "page": 1, "pages": 1, "total": 2})
			return
		}
		id, err := strconv.ParseInt(r.URL.Path[len("/admin/accounts/"):], 10, 64)
		if err != nil || id != ids[0] && id != ids[1] {
			t.Errorf("rounded detail URL: %s", r.URL.Path)
		}
		writeRecoveryEnvelope(w, inspectionPageRows([]int64{id}, "error")[0])
	}))
	defer server.Close()
	f.service.sub2.baseURL = server.URL
	if err := f.service.observeInspection(ctx); err != nil {
		t.Fatal(err)
	}
	snap, err := f.store.LastInspectionInventory(ctx, "fixture")
	if err != nil || !snap.Complete || !reflect.DeepEqual(snap.RemoteIDs, ids) || !reflect.DeepEqual(snap.ErrorIDs, ids) || len(snap.Findings) != 2 {
		t.Fatalf("large/string account IDs lost precision: %+v %v", snap, err)
	}
}

// apiJSONStatus closes the body after decoding; cancel at that boundary to prove
// that already acquired remote evidence cannot outlive caller cancellation.
type inspectionCancelBody struct {
	io.Reader
	cancel context.CancelFunc
}

func (b inspectionCancelBody) Close() error { b.cancel(); return nil }

func TestInspectionObserverCancelBeforeReceipt(t *testing.T) {
	f := newRecoveryFixture(t, false)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	if !f.service.processNextInspection() {
		t.Fatal("initial inspection missing")
	}
	f.applyReplyLostOnce = true
	if !f.service.processNextRecovery() {
		t.Fatal("initial apply missing")
	}
	original := f.state(t).BindingSnapshot.ApplyFindingID
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.detailStatus = "active"
	f.service.sub2.client = &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.URL.Path == "/admin/accounts" {
			writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{901}, "active"), "page": 1, "pages": 1, "total": 1})
			return w.Result(), nil
		}
		f.handle(w, r)
		resp := w.Result()
		resp.Body = inspectionCancelBody{Reader: bytes.NewReader(w.Body.Bytes()), cancel: cancel}
		return resp, nil
	})}
	before, err := f.store.LastInspectionInventory(context.Background(), "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.observeInspection(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation before local receipt: %v", err)
	}
	after, err := f.store.LastInspectionInventory(context.Background(), "fixture")
	var state string
	readErr := f.db.QueryRow("SELECT operation_state FROM sub2_inspection_findings WHERE id=?", original).Scan(&state)
	if err != nil || readErr != nil || state != "unknown" || !reflect.DeepEqual(before, after) || f.service.inspectionStorageFailed.Load() || f.service.inspectionCursor != nil {
		t.Fatalf("cancellation confirmed receipt or poisoned storage: state=%q err=%v read=%v", state, err, readErr)
	}
}

func TestInspectionObserverReceiptFailureClosesGateBeforeSlowDetail(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t, false)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	if !f.service.processNextInspection() {
		t.Fatal("initial inspection missing")
	}
	f.applyReplyLostOnce = true
	if !f.service.processNextRecovery() {
		t.Fatal("initial apply missing")
	}
	f.service.setInspectionStorageHealthy(true)
	if _, err := f.db.Exec(`CREATE TRIGGER reject_receipt BEFORE UPDATE OF operation_state ON sub2_inspection_findings
		WHEN OLD.operation_state IN ('dispatched','unknown') AND NEW.operation_state=''
		BEGIN SELECT RAISE(ABORT,'receipt persist failure'); END`); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/accounts":
			writeRecoveryEnvelope(w, map[string]any{"items": inspectionPageRows([]int64{901, 902}, "error"), "page": 1, "pages": 1, "total": 2})
		case "/admin/accounts/902":
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(503)
		default:
			f.handle(w, r)
		}
	}))
	defer server.Close()
	defer releaseOnce.Do(func() { close(release) })
	f.service.sub2.baseURL = server.URL
	result := make(chan error, 1)
	go func() { result <- f.service.observeInspection(ctx) }()
	<-entered
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for !f.service.inspectionStorageFailed.Load() {
		select {
		case <-deadline.C:
			t.Fatal("receipt write failure waited for another remote detail before closing health gate")
		case err := <-result:
			t.Fatalf("observer returned before slow detail was released: %v", err)
		case <-tick.C:
		}
	}
	if f.service.inspectionDispatchAllowed() {
		t.Fatal("known receipt persistence fault allowed confirmation dispatch")
	}
	releaseOnce.Do(func() { close(release) })
	var persist *inspectionReceiptPersistenceError
	if err := <-result; !errors.As(err, &persist) {
		t.Fatalf("lost receipt error: %v", err)
	}
}
