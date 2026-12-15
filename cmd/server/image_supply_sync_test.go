package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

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
		body := `{"target_instance":"image-test","rows":` + rows + `,"next_after_account_id":null}`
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
	const first = `{"target_instance":"image-test","rows":[{"source_instance":"auth-test","account_id":1}],"next_after_account_id":1,"snapshot_revision":"v1"}`
	const second = `{"target_instance":"image-test","rows":[{"source_instance":"auth-test","account_id":2}]`
	for _, tc := range []struct {
		name, last, syncError, block string
	}{
		{"missing_cursor", second + `}`, "invalid_response", "cursor_invalid"},
		{"repeated_cursor", second + `,"next_after_account_id":1}`, "invalid_response", "cursor_invalid"},
		{"version_changed", second + `,"next_after_account_id":null,"snapshot_revision":"v2"}`, "snapshot_incomplete", "snapshot_changed"},
		{"legacy_version", second + `,"next_after_account_id":null}`, "", "snapshot_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
			last := time.Now().UTC().Add(-time.Minute)
			if err := s.store.SetImageSupplyStatus(s.ctx, "", &last); err != nil {
				t.Fatal(err)
			}
			s.syncFailure(s.ctx, "account", store.ErrImageConflict)
			calls := 0
			s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet || calls > 1 || r.URL.Query().Get("after_account_id") != fmt.Sprint(calls) {
					t.Fatal("unexpected page request")
				}
				body := first
				if calls == 1 {
					body = tc.last
				}
				calls++
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			s.reconcile()
			if calls != 2 || s.syncError.Load() != tc.syncError || s.storageFailed.Load() {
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
	row := store.ImageRemoteAccount{SourceInstance: s.client.source, AccountID: task.AccountID, OperationID: task.OperationID,
		DesiredState: "active", State: "ready", AcceptedRevision: task.ManagedRevision, ActiveRevision: task.ManagedRevision,
		CredentialRevision: 1, WebUserID: &web, WorkspaceID: &workspace, PlanType: &plan, QuotaRemaining: &balance}
	if err = history.ReconcileImageAccount(s.ctx, s.client.target, row); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return s, `{"target_instance":"image-test","rows":[` + string(raw) + `],"next_after_account_id":null}`
}

func TestImageSupplySyncRoundOrdering(t *testing.T) {
	const empty = `{"target_instance":"image-test","rows":[],"next_after_account_id":null}`
	const noCursor = `{"target_instance":"image-test","rows":[]}`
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
		body := `{"target_instance":"image-test","rows":[],"next_after_account_id":null}`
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
