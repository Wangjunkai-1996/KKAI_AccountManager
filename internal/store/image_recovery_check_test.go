package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestImageRecoveryCheckFences(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"exact", ""}, {"different_set", "evidence_incomplete"}, {"different_operation", "evidence_incomplete"}, {"identity", "evidence_incomplete"},
		{"review_required", ""}, {"pending", "pending_write"}, {"changed", "snapshot_changed"}, {"conflict", ""}, {"later_scan", "evidence_incomplete"},
		{"ready_to_quota_wait", ""}, {"quota_wait_to_ready", ""},
		{"ready_to_review", ""}, {"quota_wait_to_review", ""},
		{"review_to_ready", ""}, {"review_to_quota_wait", ""},
		{"ready_to_reauth", ""}, {"unknown_state", "evidence_incomplete"},
		{"pending_validation", "evidence_incomplete"}, {"draining", "evidence_incomplete"},
		{"legacy_exact", ""}, {"legacy_transition", ""},
		{"contradictory_history", "evidence_incomplete"},
		{"null_history", "evidence_incomplete"},
		{"workspace", "evidence_incomplete"}, {"accepted_revision", "evidence_incomplete"},
		{"active_revision", "evidence_incomplete"}, {"credential_revision", "evidence_incomplete"},
		{"permanent", "evidence_incomplete"}, {"terminal", "evidence_incomplete"},
		{"stale_scan", "evidence_incomplete"}, {"new_pending", "snapshot_changed"},
		{"remote_unavailable", "snapshot_unavailable"}, {"remote_changed", "snapshot_changed"},
		{"remote_incomplete", "evidence_incomplete"}, {"remote_timeout", "check_timeout"},
		{"audit_failure", ""}, {"settings_failure_after_audit", ""},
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
			if tc.name == "legacy_exact" || tc.name == "legacy_transition" || tc.name == "contradictory_history" || tc.name == "null_history" {
				result := "{}"
				if tc.name == "contradictory_history" {
					result = `{"outcome":"validation_failed"}`
				}
				if tc.name == "null_history" {
					result = "null"
				}
				if _, err := s.db.ExecContext(ctx, "UPDATE image_tasks SET result_json=? WHERE operation_id=?", result, r.OperationID); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "review_required", "review_to_ready", "review_to_quota_wait":
				r.State = "review_required"
			case "quota_wait_to_ready", "quota_wait_to_review":
				r.State = "quota_wait"
			}
			if r.State != "ready" {
				if err := s.ReconcileImageAccount(ctx, "image", r); err != nil {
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
				if tc.name == "stale_scan" {
					now = now.Add(-4 * time.Minute)
				}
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
			// Exercise receipt fences even when a quota-only state change is allowed.
			if r.State == "ready" {
				r.State = "quota_wait"
			}
			switch tc.name {
			case "exact", "quota_wait_to_ready", "review_to_ready", "legacy_exact", "contradictory_history", "null_history":
				r.State = "ready"
			case "remote_unavailable", "remote_changed", "remote_incomplete", "remote_timeout":
				r.State, block = "ready", tc.want
			case "ready_to_review", "quota_wait_to_review":
				r.State = "review_required"
			case "review_to_quota_wait":
				r.State = "quota_wait"
			case "ready_to_reauth":
				r.State = "reauth_required"
			case "unknown_state":
				r.State = "unknown"
			case "pending_validation", "draining":
				r.State = tc.name
			case "different_set":
				r.AccountID++
			case "different_operation":
				r.OperationID = "unrelated"
			case "identity":
				r.WebUserID = strptr("other")
			case "workspace":
				r.WorkspaceID = strptr("other")
			case "accepted_revision":
				r.AcceptedRevision++
			case "active_revision":
				r.ActiveRevision++
			case "credential_revision":
				r.CredentialRevision++
			case "permanent":
				r.Permanent = true
			case "terminal":
				r.TerminalBlocked = true
			case "audit_failure":
				_, err = s.db.ExecContext(ctx, `CREATE TRIGGER reject_recovery_audit BEFORE INSERT ON store_meta
 WHEN NEW.key LIKE 'image_supply_recovery_v1:%' BEGIN SELECT RAISE(ABORT, 'audit unavailable'); END`)
			case "settings_failure_after_audit":
				// Fail only after the same transaction has inserted its recovery audit.
				_, err = s.db.ExecContext(ctx, `CREATE TRIGGER reject_recovery_settings BEFORE INSERT ON store_meta
 WHEN NEW.key='image_supply_settings_v1'
 AND EXISTS(SELECT 1 FROM store_meta WHERE key LIKE 'image_supply_recovery_v1:%')
 BEGIN SELECT RAISE(ABORT, 'settings unavailable'); END`)
			case "new_pending":
				_, err = s.db.ExecContext(ctx, "UPDATE image_tasks SET state='retry_wait' WHERE operation_id=?", r.OperationID)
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
			before, err := s.ImageSupplySettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			writeFailure := tc.name == "audit_failure" || tc.name == "settings_failure_after_audit"
			remote := map[int64]ImageRemoteAccount{r.AccountID: r}
			if err = s.FinishImageRecoveryCheck(ctx, check, remote, block); (err != nil) != writeFailure {
				t.Fatalf("unexpected recovery error: %v", err)
			}
			if tc.name == "settings_failure_after_audit" && !strings.Contains(err.Error(), "settings unavailable") {
				t.Fatalf("recovery failed before the injected settings save: %v", err)
			}
			cfg, err := s.ImageSupplySettings(ctx)
			if writeFailure && !reflect.DeepEqual(cfg, before) {
				t.Fatal("failed recovery changed persisted settings")
			}
			if strings.HasPrefix(tc.name, "remote_") {
				before.RecoveryBlockReason = tc.want
				if !reflect.DeepEqual(cfg, before) {
					t.Fatal("blocked remote evidence changed settings beyond the diagnostic")
				}
			}
			cleared := tc.want == "" && tc.name != "conflict" && !writeFailure
			wantCount := count
			if cleared {
				wantCount = 0
			}
			if err != nil || (cfg.PausedReason == "") != cleared || (cfg.PausedAt == nil) != cleared ||
				cfg.ConflictCount != wantCount || cfg.RecoveryBlockReason != tc.want || !cfg.LastReconciledAt.Equal(now) {
				t.Fatalf("unexpected diagnostics %+v %v", cfg, err)
			}
			wantAudits := 0
			if cleared {
				wantAudits = 1
				if err = s.FinishImageRecoveryCheck(ctx, check, remote, block); err != nil {
					t.Fatal(err)
				}
				var cipher []byte
				if err = s.db.QueryRowContext(ctx, "SELECT value_cipher FROM store_meta WHERE key='image_supply_recovery_v1:1'").Scan(&cipher); err != nil {
					t.Fatal(err)
				}
				raw, err := s.open(cipher)
				var audit map[string]json.RawMessage
				if err != nil || json.Unmarshal([]byte(raw), &audit) != nil || len(audit) != 6 ||
					string(audit["paused_reason"]) != `"reconcile_conflict"` || string(audit["conflict_generation"]) != "1" ||
					string(audit["conflict_count"]) != "1" || string(audit["receipt_count"]) != "1" {
					t.Fatal("recovery audit does not match the cleared pause")
				}
				for _, key := range []string{"recovered_at", "paused_at"} {
					var at time.Time
					if json.Unmarshal(audit[key], &at) != nil || at.IsZero() {
						t.Fatalf("missing audit timestamp %s", key)
					}
				}
				tx, err := s.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := readImageRecoveryRows(ctx, tx, imageConfig{Source: "auth", Target: "image"})
				tx.Rollback()
				if err != nil || !reflect.DeepEqual(rows, check.local) {
					t.Fatal("recovery modified durable receipts")
				}
			}
			var audits int
			if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM store_meta WHERE key LIKE 'image_supply_recovery_v1:%'").Scan(&audits); err != nil || audits != wantAudits {
				t.Fatalf("unexpected audit count %d: %v", audits, err)
			}
			if tc.name == "new_pending" {
				if pending, err := s.InspectImageStorage(ctx); err != nil || !pending {
					t.Fatalf("rejected recovery changed the new pending write: %v", err)
				}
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

func TestImageSyncRetainsInstalledReceiptAfterIdentity401WithoutUser(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	var rows []ImageRemoteAccount
	stamp := time.Now().UTC()
	for i := 1; i <= 2; i++ {
		req := directImageRequest(i)
		req.Email = fmt.Sprintf("identity-401-%d@example.test", i)
		row := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, req))
		row.State, row.QuotaRemaining, row.QuotaUncertain = "reauth_required", nil, true
		status := 401
		row.Observation = &ImageObservation{ID: fmt.Sprintf("fixture-observation-%d", i), Kind: "auth_invalid", Code: "upstream_401",
			Stage: "identity", SourceEndpoint: strptr("web_me"), HTTPStatus: &status,
			ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision, CheckedAt: stamp}
		rows = append(rows, row)
	}
	config, err := s.ImageSupplySettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetImageSupplyEnabled(ctx, true, config.Revision); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordImageConflict(ctx, "reconcile_conflict", ErrImageConflict, NewImageConflictEvent()); err != nil {
		t.Fatal(err)
	}
	guard := imageInventoryTestGuard(t, s, ctx)
	seen := make(map[int64]string)
	remote := make(map[int64]ImageRemoteAccount)
	for _, row := range rows {
		before, err := s.GetImageOperationHistory(ctx, row.OperationID)
		if err != nil || before == nil || before.OperationOutcome != "installed" {
			t.Fatalf("original proof: %+v %v", before, err)
		}
		wrong := row
		ob := *row.Observation
		ob.ObservedWebUserID = strptr("different-user")
		wrong.Observation = &ob
		if err := s.ReconcileImageInventoryRow(ctx, "image", wrong, guard); ImageReconcileConflictReason(err) != "installed_state_invalid" {
			t.Fatalf("mismatched observation accepted: %v", err)
		}
		if err := s.ReconcileImageInventoryRow(ctx, "image", row, guard); err != nil {
			t.Fatal(err)
		}
		after, err := s.GetImageOperationHistory(ctx, row.OperationID)
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("installation history changed: before=%+v after=%+v err=%v", before, after, err)
		}
		cfg, err := s.imageSettings(ctx, s.db)
		if err != nil {
			t.Fatal(err)
		}
		view, err := imageSupplyRow(ctx, s.db, cfg, row.AccountID, false, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		got := view.ImageSupply
		if got.State != "reauth_required" || got.Schedulable || got.QuotaRemaining != nil {
			t.Fatalf("incorrect availability: %+v", got)
		}
		seen[row.AccountID], remote[row.AccountID] = row.OperationID, row
	}
	at := time.Now().UTC()
	if err := s.CompleteImageSupplySync(ctx, at, seen, "", guard); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.ImageSupplySettings(ctx)
	if err != nil || cfg.LastReconciledAt == nil || !cfg.LastReconciledAt.Equal(at) {
		t.Fatalf("complete sync did not advance: %+v %v", cfg, err)
	}
	check, err := s.BeginImageRecoveryCheck(ctx, at)
	if err != nil || check == nil {
		t.Fatalf("recovery check: %v", err)
	}
	if err := s.FinishImageRecoveryCheck(ctx, check, remote, ""); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
			t.Fatal(err)
		}
	}
	settings, err := s.ImageSupplySettings(ctx)
	if err != nil || settings.PausedReason != "" {
		t.Fatalf("verified inventory did not clear the fixture pause: %+v %v", settings, err)
	}
	for _, row := range rows {
		work := directImageClaim(t, s, ctx, "login")
		if work.AccountID != row.AccountID || work.Reason != "reauthorize" || work.ManagedRevision != row.ActiveRevision+1 || work.Sent {
			t.Fatalf("wrong recovery login: %+v", work)
		}
		if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
			t.Fatalf("same 401 during new login: %v", err)
		}
	}
	if work, err := s.ClaimImageTask(ctx, "login"); err != nil || work != nil {
		t.Fatalf("duplicate recovery login: task=%+v err=%v", work, err)
	}
}

func TestImageRecoveryCheckAcceptsAppliedEnrollmentWhileQuotaUnknown(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := admitDirectImage(t, s, ctx, directImageRequest(1))
	if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET phase='verify',sent=1,state='retry_wait' WHERE operation_id=?;
UPDATE image_bindings SET state='validating',accepted_revision=managed_revision`, req.OperationID); err != nil {
		t.Fatal(err)
	}
	row := ImageRemoteAccount{SourceInstance: "auth", AccountID: req.AccountID, OperationID: req.OperationID,
		DesiredState: "active", State: "ready", AcceptedRevision: req.ManagedRevision, ActiveRevision: req.ManagedRevision,
		CredentialRevision: 1, WebUserID: strptr("fixture"), WorkspaceID: strptr("fixture"), PlanType: strptr("free"), QuotaMode: "unreported"}
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatal(err)
	}
	h, err := s.GetImageOperationHistory(ctx, req.OperationID)
	if err != nil || h == nil || h.OperationOutcome != "applied" {
		t.Fatalf("applied fixture: %+v %v", h, err)
	}
	if err := s.RecordImageConflict(ctx, "reconcile_conflict", ErrImageConflict, NewImageConflictEvent()); err != nil {
		t.Fatal(err)
	}
	guard := imageInventoryTestGuard(t, s, ctx)
	at := time.Now().UTC()
	if err := s.CompleteImageSupplySync(ctx, at, map[int64]string{row.AccountID: row.OperationID}, "", guard); err != nil {
		t.Fatal(err)
	}
	check, err := s.BeginImageRecoveryCheck(ctx, at)
	if err != nil || check == nil {
		t.Fatalf("recovery check: %v", err)
	}
	wrong := row
	wrong.WorkspaceID = strptr("different-workspace")
	if check.local[row.AccountID].matches(wrong) {
		t.Fatal("applied proof matched a different workspace")
	}
	if err := s.FinishImageRecoveryCheck(ctx, check, map[int64]ImageRemoteAccount{row.AccountID: row}, ""); err != nil {
		t.Fatal(err)
	}
	settings, err := s.ImageSupplySettings(ctx)
	if err != nil || settings.PausedReason != "" {
		t.Fatalf("verified applied revision did not satisfy recovery: %+v %v", settings, err)
	}
	got := imageSupplyBindingRow(t, s, ctx, row.AccountID).ImageSupply
	if got.State != "quota_wait" || got.Schedulable || got.QuotaRemaining != nil {
		t.Fatalf("applied proof altered availability: %+v", got)
	}
}
