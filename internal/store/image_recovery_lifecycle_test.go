package store

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func finishImageRecoveryLifecycle(t *testing.T, s *Store, ctx context.Context, row ImageRemoteAccount) ImageSupplySettings {
	t.Helper()
	guard, err := s.BeginImageSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	if err = s.CompleteImageSupplySync(ctx, at, map[int64]string{row.AccountID: row.OperationID}, "", guard); err != nil {
		t.Fatal(err)
	}
	check, err := s.BeginImageRecoveryCheck(ctx, at)
	if err != nil || check == nil {
		t.Fatalf("missing recovery check: %v", err)
	}
	if err = s.FinishImageRecoveryCheck(ctx, check, map[int64]ImageRemoteAccount{row.AccountID: row}, ""); err != nil {
		t.Fatal(err)
	}
	settings, err := s.ImageSupplySettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return settings
}

func TestImageRecoveryLifecycleReauthorization(t *testing.T) {
	for _, kind := range []string{"trusted", "missing", "missing_identity", "wrong_revision", "wrong_identity"} {
		t.Run(kind, func(t *testing.T) {
			s, ctx, _ := directImageStore(t)
			row := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, directImageRequest(1)))
			if _, err := s.SetImageSupplyEnabled(ctx, true, 0); err != nil {
				t.Fatal(err)
			}
			history, err := s.GetImageOperationHistory(ctx, row.OperationID)
			if err != nil || history == nil || history.OperationOutcome != "installed" {
				t.Fatalf("missing installed history: %+v %v", history, err)
			}
			var originalResult string
			if err = s.db.QueryRowContext(ctx, "SELECT result_json FROM image_tasks WHERE operation_id=?", row.OperationID).Scan(&originalResult); err != nil {
				t.Fatal(err)
			}
			var initialTasks int
			if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM image_tasks").Scan(&initialTasks); err != nil {
				t.Fatal(err)
			}
			if err = s.RecordImageConflict(ctx, "reconcile_conflict", ErrImageConflict, NewImageConflictEvent()); err != nil {
				t.Fatal(err)
			}
			row.State = "reauth_required"
			status := 401
			row.Observation = &ImageObservation{ID: "lifecycle-auth-invalid", Kind: "auth_invalid", Stage: "plan", Code: "upstream_401",
				SourceEndpoint: strptr("web_accounts"), HTTPStatus: &status, ObservedWebUserID: row.WebUserID,
				ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision, CheckedAt: time.Now().UTC()}
			switch kind {
			case "missing":
				row.Observation = nil
			case "missing_identity":
				row.Observation.ObservedWebUserID = nil
			case "wrong_revision":
				row.Observation.CredentialRevision++
			case "wrong_identity":
				row.Observation.ObservedWebUserID = strptr("unrelated-user")
			}
			assertState := func(wantTasks, wantReauthorizations int, wantManaged int64) {
				t.Helper()
				var tasks, reauthorizations int
				var managed int64
				if err := s.db.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(t.reason='reauthorize'),0)
 FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id WHERE b.auth_account_id=?`, row.AccountID).Scan(&tasks, &reauthorizations); err != nil {
					t.Fatal(err)
				}
				if err := s.db.QueryRowContext(ctx, "SELECT managed_revision FROM image_bindings WHERE auth_account_id=?", row.AccountID).Scan(&managed); err != nil {
					t.Fatal(err)
				}
				if tasks != wantTasks || reauthorizations != wantReauthorizations || managed != wantManaged {
					t.Fatalf("tasks=%d reauthorizations=%d managed=%d; want %d/%d/%d", tasks, reauthorizations, managed, wantTasks, wantReauthorizations, wantManaged)
				}
				var currentResult string
				if err := s.db.QueryRowContext(ctx, "SELECT result_json FROM image_tasks WHERE operation_id=?", row.OperationID).Scan(&currentResult); err != nil || currentResult != originalResult {
					t.Fatalf("installed result changed: %v", err)
				}
				if got := imageSupplyBindingRow(t, s, ctx, row.AccountID).ImageSupply; got.Schedulable {
					t.Fatalf("authorization loss became schedulable: %+v", got)
				}
			}
			if err = s.ReconcileImageAccount(ctx, "image", row); err != nil {
				t.Fatal(err)
			}
			assertState(initialTasks, 0, row.ActiveRevision)
			settings := finishImageRecoveryLifecycle(t, s, ctx, row)
			if settings.PausedReason != "" || settings.RecoveryBlockReason != "" {
				t.Fatalf("installed receipt did not recover: %+v", settings)
			}
			assertState(initialTasks, 0, row.ActiveRevision)
			after, err := s.GetImageOperationHistory(ctx, row.OperationID)
			if err != nil || !reflect.DeepEqual(history, after) {
				t.Fatalf("recovery altered operation history: before=%+v after=%+v err=%v", history, after, err)
			}
			for i := 0; i < 2; i++ {
				if err = s.ReconcileImageAccount(ctx, "image", row); err != nil {
					t.Fatal(err)
				}
				if kind == "trusted" {
					assertState(initialTasks+1, 1, row.ActiveRevision+1)
				} else {
					assertState(initialTasks, 0, row.ActiveRevision)
				}
			}
			if kind == "trusted" {
				task := directImageClaim(t, s, ctx, "login")
				if task.Reason != "reauthorize" || !task.Automatic || task.ManagedRevision != row.ActiveRevision+1 {
					t.Fatalf("unexpected deferred reauthorization: %+v", task)
				}
			} else if task, err := s.ClaimImageTask(ctx, "login"); err != nil || task != nil {
				t.Fatalf("untrusted observation authorized login: %+v %v", task, err)
			}
		})
	}
}

func TestImageRecoveryLifecycleHistoricalEvidence(t *testing.T) {
	for _, name := range []string{"missing", "noninstalled", "accepted_revision", "active_revision", "credential_zero", "credential_future"} {
		t.Run(name, func(t *testing.T) {
			s, ctx, _ := directImageStore(t)
			row := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, directImageRequest(1)))
			var raw string
			if err := s.db.QueryRowContext(ctx, "SELECT result_json FROM image_tasks WHERE operation_id=?", row.OperationID).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var result imageOperationResult
			if err := json.Unmarshal([]byte(raw), &result); err != nil {
				t.Fatal(err)
			}
			switch name {
			case "noninstalled":
				result.Outcome = "validation_failed"
			case "accepted_revision":
				result.AcceptedRevision++
			case "active_revision":
				result.ActiveRevision++
			case "credential_zero":
				result.CredentialRevision = 0
			case "credential_future":
				result.CredentialRevision++
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if name == "missing" {
				encoded = []byte("{}")
			}
			if _, err = s.db.ExecContext(ctx, "UPDATE image_tasks SET result_json=? WHERE operation_id=?", string(encoded), row.OperationID); err != nil {
				t.Fatal(err)
			}
			if err = s.RecordImageConflict(ctx, "reconcile_conflict", ErrImageConflict, NewImageConflictEvent()); err != nil {
				t.Fatal(err)
			}
			row.State = "reauth_required"
			settings := finishImageRecoveryLifecycle(t, s, ctx, row)
			if settings.PausedReason != "reconcile_conflict" || settings.RecoveryBlockReason != "evidence_incomplete" {
				t.Fatalf("invalid installed history allowed recovery: %+v", settings)
			}
			var audits int
			if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM store_meta WHERE key LIKE 'image_supply_recovery_v1:%'").Scan(&audits); err != nil || audits != 0 {
				t.Fatalf("invalid recovery emitted an audit: %d %v", audits, err)
			}
		})
	}
}
