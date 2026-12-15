package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestImageSupplyDiagnosticsConflictHistory(t *testing.T) {
	s, ctx, dir := directImageStore(t)
	first := NewImageConflictEvent()
	cause := &imageReconcileError{ErrImageConflict, "receipt_missing"}
	want := ImageSupplySettings{Configured: true, PausedReason: "reconcile_conflict", PausedAt: &first.at,
		ConflictCount: 1, ConflictReason: "receipt_missing"}
	check := func() {
		t.Helper()
		got, err := s.ImageSupplySettings(ctx)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("settings %+v, want %+v, err=%v", got, want, err)
		}
	}
	if err := s.RecordImageConflict(ctx, want.PausedReason, cause, first); err != nil {
		t.Fatal(err)
	}
	check()
	guard, guardErr := s.BeginImageSync(ctx)
	if guardErr != nil {
		t.Fatal(guardErr)
	}
	if err := s.SetImageRecoveryBlock(ctx, "pending_write", guard); err != nil {
		t.Fatal(err)
	}
	want.RecoveryBlockReason = "pending_write"
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.RecordImageConflict(ctx, want.PausedReason, cause, first); err != nil {
		t.Fatal(err)
	}
	check()
	for _, target := range []string{"other", "image"} {
		if err = s.ConfigureImageSupply(ctx, "auth", target); err != nil {
			t.Fatal(err)
		}
		want.Configured = target == "image"
		check()
	}
	for _, enabled := range []bool{true, false} {
		got, err := s.SetImageSupplyEnabled(ctx, enabled, want.Revision)
		want.Enabled, want.Revision = enabled, want.Revision+1
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("switch %+v, want %+v, err=%v", got, want, err)
		}
	}
	for _, code := range []string{"integration_auth", "target_instance_mismatch", ""} {
		if err = s.SetImageSupplyStatus(ctx, code, nil); err != nil {
			t.Fatal(err)
		}
		check()
	}
	now := time.Now().UTC()
	if err = s.SetImageSupplyStatus(ctx, "", &now); err != nil {
		t.Fatal(err)
	}
	want.LastReconciledAt = &now
	check()
	if err = s.RecordImageConflict(ctx, "target_state_regressed", &imageReconcileError{ErrImageStale, "revision_regressed"}, NewImageConflictEvent()); err != nil {
		t.Fatal(err)
	}
	want.PausedReason, want.ConflictReason = "target_state_regressed", "revision_regressed"
	want.ConflictCount, want.RecoveryBlockReason = 2, ""
	check()
	if err = s.RecordImageConflict(ctx, "reconcile_conflict", cause, first); err != nil {
		t.Fatal(err)
	}
	check()
	if err = s.RecordImageConflict(ctx, want.PausedReason, errors.New("unclassified"), NewImageConflictEvent()); err != nil {
		t.Fatal(err)
	}
	want.ConflictCount, want.ConflictReason = 3, ""
	check()
}

func TestImageSupplyDiagnosticsLegacyPause(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	previous := time.Now().UTC().Add(-time.Hour)
	// Writing the old shape simulates an active pause that predates diagnostics.
	cfg := imageConfig{Source: "auth", Target: "image", ImageSupplySettings: ImageSupplySettings{
		Configured: true, PausedReason: "reconcile_conflict", LastReconciledAt: &previous,
	}}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordImageConflict(ctx, cfg.PausedReason, &imageReconcileError{ErrImageConflict, "receipt_missing"}, NewImageConflictEvent()); err != nil {
		t.Fatal(err)
	}
	got, err := s.ImageSupplySettings(ctx)
	if err != nil || got.PausedReason != cfg.PausedReason || got.ConflictReason != "receipt_missing" ||
		got.LastReconciledAt == nil || !got.LastReconciledAt.Equal(previous) {
		t.Fatalf("legacy pause %+v err=%v", got, err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var public map[string]json.RawMessage
	if err = json.Unmarshal(raw, &public); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"paused_at", "conflict_count", "conflict_generation", "conflict_events"} {
		if _, ok := public[field]; ok {
			t.Errorf("unexpected field %s in legacy response", field)
		}
	}
}

func TestImageSupplyDiagnosticsReceiptCoverage(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	a, b := directImageRequest(1), directImageRequest(2)
	b.Email = "second@example.test"
	left := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, a))
	right := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, b))
	original, err := s.GetImageOperationHistory(ctx, right.OperationID)
	if err != nil || original == nil || original.OperationOutcome != "installed" {
		t.Fatalf("initial receipt %+v err=%v", original, err)
	}
	first := NewImageConflictEvent()
	if err = s.RecordImageConflict(ctx, "reconcile_conflict", &imageReconcileError{ErrImageConflict, "receipt_missing"}, first); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		seen  map[int64]string
		ready int64
		block string
	}{
		{"empty", map[int64]string{}, 0, "evidence_incomplete"},
		{"missing", map[int64]string{left.AccountID: left.OperationID}, 1, "evidence_incomplete"},
		{"wrong_operation", map[int64]string{left.AccountID: left.OperationID, right.AccountID: left.OperationID}, 1, "evidence_incomplete"},
		{"complete", map[int64]string{left.AccountID: left.OperationID, right.AccountID: right.OperationID}, 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			guard, err := s.BeginImageSync(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.CompleteImageSupplySync(ctx, now, tc.seen, "", guard); err != nil {
				t.Fatal(err)
			}
			cfg, err := s.ImageSupplySettings(ctx)
			if err != nil || cfg.LastReconciledAt == nil || !cfg.LastReconciledAt.Equal(now) ||
				cfg.PausedAt == nil || !cfg.PausedAt.Equal(first.at) || cfg.ConflictCount != 1 ||
				cfg.PausedReason != "reconcile_conflict" || cfg.ConflictReason != "receipt_missing" || cfg.RecoveryBlockReason != tc.block {
				t.Fatalf("diagnostics %+v err=%v", cfg, err)
			}
			list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{View: "bindings"})
			if err != nil || len(list.Rows) != 2 || list.Overview == nil || int64(list.Overview.Ready) != tc.ready ||
				list.Overview.QuotaRemaining != tc.ready*4 {
				t.Fatalf("overview %+v err=%v", list.Overview, err)
			}
			for _, row := range list.Rows {
				ready := tc.ready == 2 || tc.ready == 1 && row.AccountID == left.AccountID
				v := row.ImageSupply
				if v == nil || v.Stale == ready || v.Schedulable != ready || v.QuotaRemaining == nil || *v.QuotaRemaining != 4 {
					t.Fatalf("unexpected coverage %+v", v)
				}
			}
			history, err := s.GetImageOperationHistory(ctx, right.OperationID)
			if err != nil || !reflect.DeepEqual(history, original) {
				t.Fatalf("coverage changed history %+v err=%v", history, err)
			}
		})
	}
}
