package store

import (
	"errors"
	"testing"
	"time"
)

func TestImageRecoveryCheckFences(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"exact", ""}, {"different_set", "evidence_incomplete"}, {"different_operation", "evidence_incomplete"}, {"identity", "evidence_incomplete"},
		{"review_required", ""}, {"pending", "pending_write"}, {"changed", "snapshot_changed"}, {"conflict", ""}, {"later_scan", "evidence_incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := directImageStore(t)
			r := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, directImageRequest(1)))
			if err := s.RecordImageConflict(ctx, "reconcile_conflict", ErrImageConflict, NewImageConflictEvent()); err != nil {
				t.Fatal(err)
			}
			if tc.name == "pending" {
				if _, err := s.db.ExecContext(ctx, "UPDATE image_tasks SET state='retry_wait' WHERE operation_id=?", r.OperationID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "review_required" {
				r.State = "review_required"
				if _, err := s.db.ExecContext(ctx, "UPDATE image_bindings SET state='review_required'"); err != nil {
					t.Fatal(err)
				}
			}
			pending, err := s.InspectImageStorage(ctx)
			if err != nil || pending != (tc.name == "pending") {
				t.Fatalf("storage check pending=%t err=%v", pending, err)
			}
			scan := func(seen map[int64]string) time.Time {
				t.Helper()
				g, err := s.BeginImageSync(ctx)
				if err != nil {
					t.Fatal(err)
				}
				now := time.Now().UTC()
				if err = s.CompleteImageSupplySync(ctx, now, seen, "", g); err != nil {
					t.Fatal(err)
				}
				return now
			}
			now := scan(map[int64]string{r.AccountID: r.OperationID})
			check, err := s.BeginImageRecoveryCheck(ctx, now)
			if err != nil || check == nil {
				t.Fatalf("missing check %v", err)
			}
			count := int64(1)
			block := ""
			switch tc.name {
			case "different_set":
				r.AccountID++
			case "different_operation":
				r.OperationID = "unrelated"
			case "identity":
				r.WebUserID = strptr("other")
			case "changed":
				_, err = s.db.ExecContext(ctx, "UPDATE image_bindings SET control_revision=control_revision+1")
			case "conflict":
				count++
				err = s.RecordImageConflict(ctx, "target_state_regressed", ErrImageStale, NewImageConflictEvent())
				block = "check_timeout"
			case "later_scan":
				now = scan(map[int64]string{})
				block = "snapshot_changed"
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = s.FinishImageRecoveryCheck(ctx, check, map[int64]ImageRemoteAccount{r.AccountID: r}, block); err != nil {
				t.Fatal(err)
			}
			cfg, err := s.ImageSupplySettings(ctx)
			cleared := tc.name == "exact" || tc.name == "review_required"
			wantCount := count
			if cleared {
				wantCount = 0
			}
			if err != nil || (cfg.PausedReason == "") != cleared || (cfg.PausedAt == nil) != cleared ||
				cfg.ConflictCount != wantCount || cfg.RecoveryBlockReason != tc.want || !cfg.LastReconciledAt.Equal(now) {
				t.Fatalf("unexpected diagnostics %+v %v", cfg, err)
			}
			if tc.name == "later_scan" || tc.name == "conflict" {
				if err = s.CompleteImageSupplySync(ctx, now.Add(time.Second), map[int64]string{}, block, &check.guard); !errors.Is(err, ErrImageStale) {
					t.Fatalf("accepted stale pass %v", err)
				}
			}
		})
	}
}

func TestImageRecoveryCheckQuotaLossPreservesReceipt(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	r := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, directImageRequest(1)))
	original, err := s.GetImageOperationHistory(ctx, r.OperationID)
	if err != nil || original == nil {
		t.Fatal(err)
	}
	checked := time.Now().UTC().Add(-2 * time.Hour)
	r.QuotaRemaining = nil
	r.CheckedAt, r.QuotaCheckedAt = &checked, &checked
	for _, mode := range []string{"unreported", ""} {
		r.QuotaMode = mode
		if err = s.ReconcileImageAccount(ctx, "image", r); err != nil {
			t.Fatal(err)
		}
		g, err := s.BeginImageSync(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.CompleteImageSupplySync(ctx, time.Now().UTC(), map[int64]string{r.AccountID: r.OperationID}, "", g); err != nil {
			t.Fatal(err)
		}
		got := imageSupplyBindingRow(t, s, ctx, r.AccountID).ImageSupply
		history, err := s.GetImageOperationHistory(ctx, r.OperationID)
		if err != nil || got.QuotaMode != mode || got.Schedulable != (mode == "unreported") || got.QuotaRemaining != nil || history.OperationOutcome != "installed" || !history.OperationObservedAt.Equal(*original.OperationObservedAt) {
			t.Fatalf("unexpected receipt mode=%q %+v %v", mode, got, err)
		}
	}
}
