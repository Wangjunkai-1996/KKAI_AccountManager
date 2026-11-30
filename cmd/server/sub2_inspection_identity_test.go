package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func recordFixtureInspection(t *testing.T, f *recoveryFixture, independent bool) store.Sub2Import {
	t.Helper()
	ctx := context.Background()
	b, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	category := "plus"
	if independent {
		category = "team"
	}
	if err := f.store.RecordInspectionInventory(ctx, store.InspectionInventory{
		Destination: b.DestinationKey, Instance: "identity-test", ObservedAt: time.Now(), Complete: true,
		RemoteIDs: []int64{b.Sub2AccountID}, ErrorIDs: []int64{b.Sub2AccountID},
		Findings: []store.InspectionFinding{{AccountID: f.account.ID, RemoteID: b.Sub2AccountID, SourceVersion: f.account.CredentialVersion,
			Binding: &b, TargetWorkspace: "workspace", Category: category, Independent: independent, State: "observed", Reason: "workspace_review"}},
	}); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestInspectionIdentityRejectsWrongWorkspaceBeforeSaving(t *testing.T) {
	ctx := context.Background()
	for _, plan := range []string{"free", "team"} {
		t.Run(plan, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			b := recordFixtureInspection(t, f, false)
			if err := f.store.ValidateRecoveryBindingDetail(ctx, f.task, b, "workspace", "operation"); err != nil {
				t.Fatal(err)
			}
			pinned := f.state(t)
			if pinned.BindingSnapshot == nil || pinned.BindingSnapshot.ExpectedWorkspace != "workspace" {
				t.Fatal("verified workspace was not persisted")
			}
			if err := f.store.ValidateRecoveryBindingDetail(ctx, f.task, b, "another", "operation"); !errors.Is(err, store.ErrRecoveryBindingChanged) {
				t.Fatalf("changed remote workspace accepted: %v", err)
			}
			lease, err := f.store.AcquireAccountRecovery(ctx, f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()
			_, attempt, err := lease.BeginAttempt(ctx, store.Credentials{Email: f.account.Email, Password: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			wrong := store.Result{AccessToken: "new-token", RefreshToken: "new-refresh", PlanType: plan, ChatGPTAccountID: "another"}
			if err := lease.FinishAttempt(ctx, f.task.ID, attempt.ID, true, &wrong, nil); !errors.Is(err, store.ErrRecoveryBindingChanged) {
				t.Fatalf("login commit returned %v", err)
			}
			if _, err := lease.UpdateOAuthResult(ctx, f.task.ID, wrong); !errors.Is(err, store.ErrRecoveryBindingChanged) {
				t.Fatalf("refresh commit returned %v", err)
			}
			a, err := f.store.GetAccountByID(ctx, f.account.ID)
			if err != nil || a.CredentialVersion != f.account.CredentialVersion || a.ChatGPTAccountID != f.account.ChatGPTAccountID {
				t.Fatalf("account workspace/version changed: id=%q version=%d err=%v", a.ChatGPTAccountID, a.CredentialVersion, err)
			}
		})
	}
}

func TestInspectionIdentityIndependentBindingSurvivesPersonalLogin(t *testing.T) {
	ctx := context.Background()
	for _, plan := range []string{"free", "plus"} {
		t.Run(plan, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			// The ordinary login freezes its cleanup authorization first. The
			// inspection establishes a separate workspace while login is in flight.
			attempt, err := f.store.StartAttempt(ctx, f.account.Email)
			if err != nil {
				t.Fatal(err)
			}
			defer attempt.Release()
			b := recordFixtureInspection(t, f, true)
			if err := f.store.ValidateRecoveryBindingDetail(ctx, f.task, b, "workspace", "operation"); !errors.Is(err, store.ErrRecoveryBindingChanged) {
				t.Fatalf("account recovery accepted independent workspace: %v", err)
			}
			result := &store.Result{AccessToken: "personal-token", RefreshToken: "personal-refresh", PlanType: plan, ChatGPTAccountID: "personal"}
			d, err := f.store.FinishAttemptAndQueueDelivery(ctx, attempt.ID, result, b.DestinationKey)
			if err != nil || d.State != "canceled" || d.ID != 0 {
				t.Fatalf("personal delivery was not suppressed: state=%s id=%d err=%v", d.State, d.ID, err)
			}
			current, err := f.store.GetSub2Import(ctx, b.DestinationKey, b.AccountID)
			if err != nil || current.State != "imported" || current.CredentialVersion != b.CredentialVersion {
				t.Fatalf("independent binding changed: state=%s version=%d err=%v", current.State, current.CredentialVersion, err)
			}
			a, err := f.store.GetAccountByID(ctx, f.account.ID)
			if err != nil || a.ChatGPTAccountID != "personal" || a.PlanType != plan {
				t.Fatalf("personal login was not saved: workspace=%q plan=%q err=%v", a.ChatGPTAccountID, a.PlanType, err)
			}
			if _, err = f.db.Exec("UPDATE sub2_imports SET state='cleanup_pending',credential_version=? WHERE id=?", attempt.ID, current.ID); err != nil {
				t.Fatal(err)
			}
			current.CredentialVersion, current.State = attempt.ID, "cleanup_pending"
			authorized, err := f.store.HasFreeSub2CleanupEvidence(ctx, current)
			if err != nil || authorized {
				t.Fatalf("old cleanup grant applies to independent workspace: %v %v", authorized, err)
			}
		})
	}
}

func TestInspectionIdentityPlusScopeOutlivesHealthyInventory(t *testing.T) {
	ctx := context.Background()
	f := newRecoveryFixture(t, true)
	b := recordFixtureInspection(t, f, false)
	if err := f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: b.DestinationKey, Instance: "identity-test", ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{b.Sub2AccountID}}); err != nil {
		t.Fatal(err)
	}
	// A later remote 401 can reach the ordinary queue before the next inventory.
	// The old source version is no longer current and the finding is archived.
	at, err := f.store.StartAttempt(ctx, f.account.Email)
	if err != nil {
		t.Fatal(err)
	}
	err = f.store.FinishAttempt(ctx, at.ID, true, &store.Result{AccessToken: "renewed", RefreshToken: "renewed-rt", PlanType: "plus", ChatGPTAccountID: "workspace"}, nil)
	at.Release()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.Exec("UPDATE account_recovery_tasks SET source_credential_attempt_id=?, binding_snapshot=NULL WHERE id=?", at.ID, f.task.ID); err != nil {
		t.Fatal(err)
	}
	task := f.state(t)
	if err = f.store.ValidateRecoveryBindingDetail(ctx, task, b, "different", "operation"); !errors.Is(err, store.ErrRecoveryBindingChanged) {
		t.Fatalf("archived target lost after credential rotation: %v", err)
	}
	if err = f.store.ValidateRecoveryBindingDetail(ctx, task, b, "workspace", "operation"); err != nil {
		t.Fatal(err)
	}
}
