package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestImageOperationHistoryRetainsDiagnosis(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	old, err := s.ClaimImageTask(ctx, "login")
	if err != nil || old == nil {
		t.Fatalf("claim login: %v", err)
	}
	if err := s.SettleImageTask(ctx, *old, "review_required", "fixture-secret: upstream detail", nil); err != nil {
		t.Fatal(err)
	}
	binding := imageSupplyBindingRow(t, s, ctx, account.ID)
	remove, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{
		RequestKey: "operation-history-remove", AccountID: account.ID, Action: "remove",
		ExpectedRevision: binding.ImageSupply.Revision, ExpectedSourceVersion: binding.SourceVersion,
	})
	if err != nil || remove.Operation == nil || remove.Operation.TaskReason != nil {
		t.Fatalf("new operation inherited old diagnosis: %+v, %v", remove.Operation, err)
	}
	if err := s.SettleImageTask(ctx, *old, "review_required", "invalid_totp", nil); !errors.Is(err, ErrImageStale) {
		t.Fatalf("old worker could settle again: %v", err)
	}
	history, err := s.GetImageOperationHistory(ctx, old.OperationID)
	if err != nil || history == nil || history.TaskReason == nil || *history.TaskReason != "unknown_error" ||
		history.TaskPhase != "login" || history.OperationOutcome != "unknown" || !history.Superseded {
		t.Fatalf("original diagnosis not retained safely: %+v, %v", history, err)
	}
}

func TestImageOperationHistoryArchivesSupersededReceipts(t *testing.T) {
	for _, tc := range []struct {
		name           string
		settleOld      bool
		higherReceipt  bool
		desiredOutcome string
	}{
		{name: "installed before superseding", settleOld: true, desiredOutcome: "installed"},
		{name: "installed after superseding", desiredOutcome: "installed"},
		{name: "old acceptance unconfirmed", higherReceipt: true, desiredOutcome: "superseded_unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, account := imageSupplyConfigured(t, true)
			claim := func(lane string) ImageTask {
				t.Helper()
				task, err := s.ClaimImageTask(ctx, lane)
				if err != nil || task == nil {
					t.Fatalf("claim %s: %v", lane, err)
				}
				return *task
			}
			login := claim("login")
			if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "fixture-at", RefreshToken: "fixture-rt", ExpectedEmail: account.Email}); err != nil {
				t.Fatal(err)
			}
			old := claim("control")
			if err := s.MarkImageTaskSent(ctx, old); err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC()
			installed := ImageRemoteAccount{SourceInstance: "auth", AccountID: account.ID, OperationID: old.OperationID,
				DesiredState: "active", State: "ready", AcceptedRevision: old.ManagedRevision, ActiveRevision: old.ManagedRevision,
				CredentialRevision: 1, WebUserID: strptr("fixture-user"), CheckedAt: &at}
			if tc.settleOld {
				if err := s.ReconcileImageAccount(ctx, "image", installed); err != nil {
					t.Fatal(err)
				}
			}
			binding := imageSupplyBindingRow(t, s, ctx, account.ID)
			pause, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{
				RequestKey: "operation-history-pause", AccountID: account.ID, Action: "pause",
				ExpectedRevision: binding.ImageSupply.Revision, ExpectedSourceVersion: binding.SourceVersion,
			})
			if err != nil {
				t.Fatal(err)
			}
			pending, err := s.NextSupersededImageTask(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tc.settleOld {
				if pending != nil {
					t.Fatal("an operation with a known historical result was rescheduled")
				}
			} else {
				if pending == nil || pending.OperationID != old.OperationID || pending.Credentials != nil {
					t.Fatalf("unexpected superseded operation: %+v", pending)
				}
				if err := s.ReconcileSupersededImageTask(ctx, *pending, nil, at.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				pauseTask := claim("control")
				if pauseTask.OperationID != pause.OperationID {
					t.Fatal("new pause was blocked by unknown old result")
				}
				row := installed
				row.State = "reauth_required"
				if err := s.ReconcileSupersededImageTask(ctx, *pending, &row, at.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				unverified, err := s.GetImageOperationHistory(ctx, old.OperationID)
				if err != nil || unverified == nil || unverified.OperationOutcome != "unknown" {
					t.Fatalf("unverified authentication loss counted as installed: %+v, %v", unverified, err)
				}
				if _, err := s.db.ExecContext(ctx, `UPDATE image_bindings SET web_user_id=? WHERE id=?`, *installed.WebUserID, old.BindingID); err != nil {
					t.Fatal(err)
				}
				row = installed
				row.WebUserID = strptr("different-fixture-identity")
				if err := s.ReconcileSupersededImageTask(ctx, *pending, &row, at.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				unverified, err = s.GetImageOperationHistory(ctx, old.OperationID)
				if err != nil || unverified == nil || unverified.OperationOutcome != "unknown" {
					t.Fatalf("unrelated web user counted as installed: %+v, %v", unverified, err)
				}
				row = installed
				if tc.higherReceipt {
					if err := s.MarkImageTaskSent(ctx, pauseTask); err != nil {
						t.Fatal(err)
					}
					row.OperationID, row.AcceptedRevision, row.ActiveRevision = pauseTask.OperationID, pauseTask.ManagedRevision, pauseTask.ManagedRevision
					row.DesiredState, row.State = "paused", "paused"
				}
				if err := s.ReconcileSupersededImageTask(ctx, *pending, &row, at.Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				binding = imageSupplyBindingRow(t, s, ctx, account.ID)
				if binding.ImageSupply.State == "ready" || binding.ImageSupply.State == "paused" {
					t.Fatalf("archival read published a different operation's binding state: %+v", binding.ImageSupply)
				}
			}
			history, err := s.GetImageOperationHistory(ctx, old.OperationID)
			if err != nil || history == nil || history.OperationOutcome != tc.desiredOutcome || !history.Superseded {
				t.Fatalf("historical outcome: %+v, %v", history, err)
			}
		})
	}
}

func TestImageOperationHistoryMigratesLegacyTask(t *testing.T) {
	s, dir := testStore(t)
	if _, err := s.db.Exec(`ALTER TABLE image_tasks DROP COLUMN last_reason;
 ALTER TABLE image_tasks DROP COLUMN result_json;
 INSERT INTO image_bindings(id,source_instance,target_instance,auth_account_id,managed_revision,updated_at)
 VALUES(1,'auth','image',1,1,1);
 INSERT INTO image_tasks(binding_id,operation_id,desired_state,reason,managed_revision,state,phase,created_at,updated_at)
 VALUES(1,'00000000-0000-4000-8000-000000000001','active','enroll',1,'done','apply',1,1);`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := t.Context()
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	history, err := s.GetImageOperationHistory(ctx, "00000000-0000-4000-8000-000000000001")
	if err != nil || history == nil || history.TaskState != "done" || history.OperationOutcome != "unknown" || history.TaskReason != nil {
		t.Fatalf("legacy operation invented history: %+v, %v", history, err)
	}
}

func TestImageOperationHistorySurvivesReopen(t *testing.T) {
	s, dir := testStore(t)
	ctx := t.Context()
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetImageSupplyEnabled(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	account := imageSupplyOAuth(t, s, "history-reopen@example.test", "free", "fixture-account-at", "fixture-account-rt")
	claim := func(lane string) ImageTask {
		t.Helper()
		task, err := s.ClaimImageTask(ctx, lane)
		if err != nil || task == nil {
			t.Fatalf("claim %s: %v", lane, err)
		}
		return *task
	}
	action := func(name string) {
		t.Helper()
		b := imageSupplyBindingRow(t, s, ctx, account.ID)
		if _, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "history-reopen-" + name,
			AccountID: account.ID, Action: name, ExpectedRevision: b.ImageSupply.Revision, ExpectedSourceVersion: b.SourceVersion}); err != nil {
			t.Fatal(err)
		}
	}
	enrollment := claim("login")
	if err := s.SaveImageLoginResult(ctx, enrollment, ImageCredentials{ExpectedEmail: account.Email, AccessToken: "fixture-at", RefreshToken: "fixture-rt"}); err != nil {
		t.Fatal(err)
	}
	install := claim("control")
	if err := s.MarkImageTaskSent(ctx, install); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := s.ReconcileImageAccount(ctx, "image", ImageRemoteAccount{SourceInstance: "auth", AccountID: account.ID,
		DesiredState: "active", OperationID: install.OperationID, AcceptedRevision: install.ManagedRevision,
		ActiveRevision: install.ManagedRevision, CredentialRevision: 1, State: "ready", WebUserID: strptr("fixture-user"), CheckedAt: &now}); err != nil {
		t.Fatal(err)
	}
	action("pause")
	pause := claim("control")
	if err := s.MarkImageTaskSent(ctx, pause); err != nil {
		t.Fatal(err)
	}
	pause.Sent = true
	if err := s.SettleImageTask(ctx, pause, "retry_wait", "timeout", &now); err != nil {
		t.Fatal(err)
	}
	action("remove")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	pending, err := reopened.NextSupersededImageTask(ctx)
	if err != nil || pending == nil || pending.OperationID != pause.OperationID || pending.Credentials != nil {
		t.Fatalf("unresolved operation after restart: %+v, %v", pending, err)
	}
	oldPause, err := reopened.GetImageOperationHistory(ctx, pause.OperationID)
	if err != nil || oldPause == nil || oldPause.TaskReason == nil || *oldPause.TaskReason != "timeout" ||
		oldPause.OperationOutcome != "unknown" || oldPause.TaskState != "superseded_pending" {
		t.Fatalf("diagnosis after restart: %+v, %v", oldPause, err)
	}
	oldInstall, err := reopened.GetImageOperationHistory(ctx, install.OperationID)
	if err != nil || oldInstall == nil || oldInstall.OperationOutcome != "installed" || !oldInstall.Superseded ||
		oldInstall.OperationObservedAt == nil || !oldInstall.OperationObservedAt.Equal(now) {
		t.Fatalf("confirmed evidence after restart: %+v, %v", oldInstall, err)
	}
}

func TestImageOperationHistoryRejectsContradictoryProof(t *testing.T) {
	now := time.Now().UTC()
	created := now.Add(-time.Minute).UnixMilli()
	stale := now.Add(-24 * time.Hour)
	binding := imageBinding{WebUserID: "u", Remote: ImageRemoteAccount{WorkspaceID: strptr("w")}}
	zero := 0
	base := ImageRemoteAccount{DesiredState: "active", State: "ready", AcceptedRevision: 3, ActiveRevision: 3,
		CredentialRevision: 4, WebUserID: strptr("u"), WorkspaceID: strptr("w"), PlanType: strptr("free"), CheckedAt: &stale}
	for _, change := range []func(*ImageRemoteAccount){
		func(r *ImageRemoteAccount) { r.WebUserID = strptr("  ") },
		func(r *ImageRemoteAccount) { r.WorkspaceID = strptr("unrelated") },
		func(r *ImageRemoteAccount) { r.WorkspaceID = strptr(" ") },
		func(r *ImageRemoteAccount) { r.PlanType = strptr("team") },
		func(r *ImageRemoteAccount) { r.QuotaRemaining = &zero },
	} {
		row := base
		change(&row)
		if result := imageReceiptResult(binding, row, created, now); result.Outcome != "" {
			t.Fatalf("inconsistent proof accepted: %+v", result)
		}
	}
	for _, state := range []string{"active", "paused", "removed"} {
		row := base
		row.DesiredState = state
		if state != "active" {
			row.State = state
		}
		result := imageReceiptResult(binding, row, created, now)
		if result.Outcome == "" || result.ObservedAt == nil || !result.ObservedAt.Equal(now) {
			t.Fatalf("stale quota check used as time of %s: %+v", state, result)
		}
	}
	base.State, base.AcceptedRevision = "review_required", 5
	validatedAt := now.Add(-time.Second)
	base.Observation = &ImageObservation{ManagedRevision: 5, CredentialRevision: 4, Code: "paid_plan", CheckedAt: validatedAt}
	result := imageReceiptResult(binding, base, created, now)
	if result.Outcome != "validation_failed" || result.ObservedAt == nil || !result.ObservedAt.Equal(validatedAt) {
		t.Fatalf("lost version-matched validation evidence: %+v", result)
	}
}

func TestImageOperationHistoryKeepsActiveProofDuringReplacement(t *testing.T) {
	s, ctx, a := imageSupplyConfigured(t, true)
	old, err := s.ClaimImageTask(ctx, "login")
	if err != nil || old == nil {
		t.Fatalf("claim old: %v", err)
	}
	// Keep both durable operation identities and model their dispatched state.
	binding := imageSupplyBindingRow(t, s, ctx, a.ID)
	if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET phase='apply',sent=1 WHERE id=?`, old.ID); err != nil {
		t.Fatal(err)
	}
	rec, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "test-newer-action", AccountID: a.ID,
		Action: "pause", ExpectedRevision: binding.ImageSupply.Revision, ExpectedSourceVersion: binding.SourceVersion})
	if err != nil {
		t.Fatal(err)
	}
	// A replacement active operation is accepted while its own proof is pending.
	if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET desired_state='active',sent=1 WHERE operation_id=?`, rec.OperationID); err != nil {
		t.Fatal(err)
	}
	pending, err := s.NextSupersededImageTask(ctx)
	if err != nil || pending == nil {
		t.Fatalf("read old checkpoint: %v", err)
	}
	before := time.Now().UTC()
	stale := before.Add(-time.Hour)
	row := ImageRemoteAccount{SourceInstance: pending.SourceInstance, AccountID: a.ID, OperationID: rec.OperationID,
		DesiredState: "active", State: "pending_validation", AcceptedRevision: rec.Operation.ManagedRevision,
		ActiveRevision: old.ManagedRevision, CredentialRevision: 5, WebUserID: strptr("web-user"), WorkspaceID: strptr("workspace"),
		PlanType: strptr("free"), CheckedAt: &stale}
	if err := s.ReconcileSupersededImageTask(ctx, *pending, &row, before.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	h, err := s.GetImageOperationHistory(ctx, old.OperationID)
	if err != nil || h == nil || !h.Superseded || h.OperationOutcome != "installed" ||
		h.OperationObservedAt == nil || h.OperationObservedAt.Before(before) {
		t.Fatalf("higher acceptance lost installed proof or used stale timestamp: %+v, %v", h, err)
	}
}

func TestImageOperationHistoryPreservesIntegrityPause(t *testing.T) {
	s, ctx, _ := imageSupplyConfigured(t, false)
	for _, strong := range []string{"reconcile_conflict", "target_state_regressed"} {
		if err := s.SetImageSupplyStatus(ctx, strong, nil); err != nil {
			t.Fatal(err)
		}
		for _, transient := range []string{"configuration", "integration_auth", "target_instance_mismatch", "target_unavailable"} {
			if err := s.SetImageSupplyStatus(ctx, transient, nil); err != nil {
				t.Fatal(err)
			}
		}
		now := time.Now()
		if err := s.SetImageSupplyStatus(ctx, "", &now); err != nil {
			t.Fatal(err)
		}
		cfg, err := s.ImageSupplySettings(ctx)
		if err != nil || cfg.PausedReason != strong {
			t.Fatalf("connectivity update cleared %q: %+v, %v", strong, cfg, err)
		}
	}
}

func TestImageOperationHistoryRejectsContradictoryCurrentReceipt(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	login, err := s.ClaimImageTask(ctx, "login")
	if err != nil || login == nil {
		t.Fatalf("claim: %v", err)
	}
	if err := s.SaveImageLoginResult(ctx, *login, ImageCredentials{AccessToken: "fixture-at", RefreshToken: "fixture-rt", ExpectedEmail: account.Email}); err != nil {
		t.Fatal(err)
	}
	control, err := s.ClaimImageTask(ctx, "control")
	if err != nil || control == nil {
		t.Fatalf("claim control: %v", err)
	}
	if err := s.MarkImageTaskSent(ctx, *control); err != nil {
		t.Fatal(err)
	}
	quota := 3
	row := ImageRemoteAccount{SourceInstance: "auth", AccountID: account.ID, OperationID: control.OperationID,
		DesiredState: "active", State: "ready", AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision,
		CredentialRevision: 1, WebUserID: strptr("fixture-user"), WorkspaceID: strptr("fixture-workspace"), PlanType: strptr("team"), QuotaRemaining: &quota}
	if err := s.ReconcileImageAccount(ctx, "image", row); !errors.Is(err, ErrImageConflict) ||
		ImageReconcileConflictReason(err) != "installed_state_invalid" {
		t.Fatalf("paid ready receipt accepted or misclassified: %v (%q)", err, ImageReconcileConflictReason(err))
	}
	row.PlanType = strptr("free")
	quota = 0
	if err := s.ReconcileImageAccount(ctx, "image", row); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("ready without quota accepted: %v", err)
	}
	history, err := s.GetImageOperationHistory(ctx, control.OperationID)
	if err != nil || history.OperationOutcome != "unknown" || history.TaskState != "running" {
		t.Fatalf("contradictory receipt changed persisted outcome: %+v, %v", history, err)
	}
	row.State = "quota_wait"
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatalf("valid zero quota rejected: %v", err)
	}
	history, err = s.GetImageOperationHistory(ctx, control.OperationID)
	if err != nil || history.OperationOutcome != "installed" || history.TaskState != "done" {
		t.Fatalf("valid installation did not converge: %+v, %v", history, err)
	}
}
