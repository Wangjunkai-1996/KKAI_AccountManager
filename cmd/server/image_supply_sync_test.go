package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestImageSupplySyncConflictPreservesIntegrityPause(t *testing.T) {
	s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
	s.client.source = "other-source"
	rows := `[{"source_instance":"other-source","account_id":1}]`
	s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"target_instance":"image-test","rows":` + rows + `}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	s.reconcile()
	settings, err := s.store.ImageSupplySettings(s.ctx)
	if err != nil || settings.PausedReason != "reconcile_conflict" || settings.LastReconciledAt != nil ||
		s.storageFailed.Load() || s.syncError.Load() != "reconcile_conflict" {
		t.Fatalf("conflict status: %+v, sync error %v, error %v", settings, s.syncError.Load(), err)
	}
	rows = "[]"
	s.reconcile()
	settings, err = s.store.ImageSupplySettings(s.ctx)
	if err != nil || settings.PausedReason != "reconcile_conflict" || settings.LastReconciledAt == nil || s.syncError.Load() != "" {
		t.Fatalf("recovered sync status: %+v, sync error %v, error %v", settings, s.syncError.Load(), err)
	}
	if reason := store.ImageReconcileConflictReason(store.ErrImageConflict); reason != "" {
		t.Fatalf("unclassified conflict has an unexpected reason %q", reason)
	}
}

func TestImageSupplySyncSettingsDiagnostics(t *testing.T) {
	status := http.StatusServiceUnavailable
	s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
	s.client.http.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"target_instance":"image-test","rows":[]}`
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
