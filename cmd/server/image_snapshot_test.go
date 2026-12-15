package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestImageSupplySnapshotSettings(t *testing.T) {
	s, _, _ := newBatchLoginFixture(t, http.NotFoundHandler())
	conflict := s.store.ReconcileImageAccount(s.ctx, "image-test", store.ImageRemoteAccount{SourceInstance: "other-source", AccountID: 1})
	if !errors.Is(conflict, store.ErrImageConflict) {
		t.Fatal("expected a configuration mismatch")
	}
	event := store.NewImageConflictEvent()
	for range 2 {
		if err := s.store.RecordImageConflict(s.ctx, "reconcile_conflict", conflict, event); err != nil {
			t.Fatal(err)
		}
	}
	guard, guardErr := s.store.BeginImageSync(s.ctx)
	if guardErr != nil {
		t.Fatal(guardErr)
	}
	if err := s.store.SetImageRecoveryBlock(s.ctx, "snapshot_unavailable", guard); err != nil {
		t.Fatal(err)
	}
	s.syncError.Store("deadline_exceeded")
	s.storageFailed.Store(true)
	var first time.Time
	for i, method := range []string{http.MethodGet, http.MethodPut, http.MethodGet} {
		body := ""
		if method == http.MethodPut {
			body = `{"enabled":true,"expected_revision":0}`
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/api/image-supply/settings", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		s.handleSettings(w, r)
		checkBatchResponse(t, w, http.StatusOK)
		var got struct {
			store.ImageSupplySettings
			Paused bool   `json:"worker_paused"`
			Code   string `json:"sync_error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Enabled != (i > 0) || got.PausedReason != "reconcile_conflict" || got.PausedAt == nil || got.PausedAt.IsZero() ||
			got.ConflictCount != 1 || got.ConflictReason != "configuration_mismatch" || got.RecoveryBlockReason != "snapshot_unavailable" ||
			!got.Paused || got.Code != "deadline_exceeded" {
			t.Fatalf("%s lost pause diagnostics", method)
		}
		if i == 0 {
			first = *got.PausedAt
		} else if !got.PausedAt.Equal(first) {
			t.Fatal("switch changed pause time")
		}
		for _, private := range []string{"conflict_generation", "conflict_events", "other-source"} {
			if strings.Contains(w.Body.String(), private) {
				t.Fatal("internal diagnostic exposed")
			}
		}
	}
}

func TestImageSupplySnapshotAvailability(t *testing.T) {
	s, h, logins := newBatchLoginFixture(t, http.NotFoundHandler())
	batchAdmit(t, h)
	task := claimBatchWork(t, s, "login")
	if err := s.store.SettleImageTask(s.ctx, task, "review_required", "credentials_missing", nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := s.store.SetImageSupplyStatus(s.ctx, "", &now); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		paused bool
		code   string
	}{
		{"healthy", false, ""}, {"worker_paused", true, ""}, {"sync_error", false, "deadline_exceeded"}, {"recovered", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.storageFailed.Store(tc.paused)
			s.syncError.Store(tc.code)
			stale := tc.paused || tc.code != ""
			for _, q := range []string{"", "?view=bindings&q=no-match"} {
				w := httptest.NewRecorder()
				s.handleAccounts(w, httptest.NewRequest(http.MethodGet, "/api/image-supply/accounts"+q, nil))
				checkBatchResponse(t, w, http.StatusOK)
				var list store.ImageSupplyList
				if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
					t.Fatal(err)
				}
				if list.Overview == nil || list.Overview.Bindings != 1 || list.OverviewStale == nil || *list.OverviewStale != stale {
					t.Fatalf("wrong overview freshness for %q", q)
				}
				if q != "" {
					if len(list.Rows) != 0 {
						t.Fatal("expected empty search page")
					}
					continue
				}
				if len(list.Rows) != 1 || list.Rows[0].ImageSupply == nil {
					t.Fatal("missing stopped account")
				}
				status := list.Rows[0].ImageSupply
				if status.Stale != stale || status.Schedulable || status.CurrentTask == nil || !status.CurrentTask.Stopped ||
					status.CurrentTask.RequiredAction != "none" {
					t.Fatal("stopped account was actionable or freshness was incorrect")
				}
			}
			got := batchQueryTimeline(t, h, imageTestKey)
			if got.Relation != "current" || !got.Stopped() || got.RequiredAction != "none" || got.RetryAllowed ||
				got.NextRetryAt != nil || got.Stale != stale || got.Schedulable {
				t.Fatal("stopped receipt lost its protections")
			}
			for name, want := range map[string]string{"login": "unknown", "apply": "skipped", "verify": "skipped"} {
				if got.Timeline.Steps[name].State != want {
					t.Errorf("unexpected stopped step %s", name)
				}
			}
			// A stopped task is already unschedulable. Exercise the downgrade separately.
			probe := store.ImageLoginReceipt{Schedulable: true}
			s.applyLoginAvailability(&probe)
			if probe.Schedulable == stale || probe.Stale != stale {
				t.Fatal("service availability did not gate a positive snapshot")
			}
		})
	}
	if logins.Load() != 0 {
		t.Fatal("snapshot checks launched a login")
	}
}

func TestImageSupplySnapshotFreeAccounts(t *testing.T) {
	f := newConfirmationFixture(t)
	s := &imageSupplyService{store: f.store, ctx: t.Context()}
	previous := accountImageSupplyService
	accountImageSupplyService = s
	t.Cleanup(func() { accountImageSupplyService = previous })
	if err := f.store.ConfigureImageSupply(s.ctx, "auth-test", "image-test"); err != nil {
		t.Fatal(err)
	}
	id := f.account(t, "available@example.test", "free")
	if _, err := f.store.SetImageSupplyEnabled(s.ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := f.store.SetImageSupplyStatus(s.ctx, "", &now); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"", "deadline_exceeded", ""} {
		s.syncError.Store(code)
		w := f.call(t, "GET", fmt.Sprintf("/api/free-accounts?q=%d", id), "", 200)
		var list store.FreeAccountList
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		if len(list.Rows) != 1 || list.Rows[0].AccountID != id || list.Rows[0].Eligibility != "available" || list.Counts.Available != 1 {
			t.Fatal("snapshot health changed the Free eligibility")
		}
		status := list.Rows[0].ImageSupply
		if status == nil || status.Stale != (code != "") || status.Schedulable {
			t.Fatal("wrong Free row snapshot freshness")
		}
	}
}
