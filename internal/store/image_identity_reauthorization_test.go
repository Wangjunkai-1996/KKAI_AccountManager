package store

import (
	"testing"
	"time"
)

func TestImageDirectPlanConflictRetriesInstalledRevisionOnce(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	original := admitDirectImage(t, s, ctx, directImageRequest(1))
	row := directImageInstall(t, s, ctx, original)
	row.State = "review_required"
	row.Observation = &ImageObservation{ID: "plan-conflict", Kind: "plan_unconfirmed", Code: "plan_conflict", Stage: "plan",
		SourceEndpoint: strptr("web_accounts"), ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision,
		CheckedAt: time.Now().UTC()}
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatal(err)
	}
	if binding := imageSupplyBindingRow(t, s, ctx, original.AccountID).ImageSupply; binding.State != "review_required" {
		t.Fatalf("automation disabled: %+v", binding)
	}
	if _, err := s.SetImageSupplyEnabled(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	row.Observation.CredentialRevision++
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatal(err)
	}
	if task, err := s.ClaimImageTask(ctx, "login"); err != nil || task != nil {
		t.Fatalf("stale observation queued a login: %+v %v", task, err)
	}
	row.Observation.CredentialRevision--
	for range 2 {
		if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
			t.Fatal(err)
		}
	}
	login := directImageClaim(t, s, ctx, "login")
	if !login.Automatic || login.Reason != "reauthorize" || login.ManagedRevision != row.ActiveRevision+1 {
		t.Fatalf("unexpected retry: %+v", login)
	}
	if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "fresh-at", RefreshToken: "fresh-rt", ExpectedEmail: *original.Email}); err != nil {
		t.Fatal(err)
	}
	control := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, control); err != nil {
		t.Fatal(err)
	}
	row.OperationID, row.AcceptedRevision = control.OperationID, control.ManagedRevision
	row.Observation.ID, row.Observation.ManagedRevision = "retry-plan-conflict", control.ManagedRevision
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatal(err)
	}
	if task, err := s.ClaimImageTask(ctx, "login"); err != nil || task != nil {
		t.Fatalf("failed revalidation queued another login: %+v %v", task, err)
	}
	if binding := imageSupplyBindingRow(t, s, ctx, original.AccountID).ImageSupply; binding.State != "review_required" || binding.Schedulable {
		t.Fatalf("unverified replacement could dispatch: %+v", binding)
	}
}

func TestImageIdentity401RecoveryDisposition(t *testing.T) {
	for _, tc := range []struct {
		name     string
		authFree bool
		failure  Failure
		remove   bool
	}{
		{name: "new credential with unreported quota"},
		{name: "password rejected", failure: Failure{Stage: "password", Code: "password_rejected", HTTPStatus: 403}, remove: true},
		{name: "legacy free TOTP rejected", authFree: true, failure: Failure{Stage: "mfa", Code: "totp_rejected", HTTPStatus: 403}, remove: true},
		{name: "temporary response with password code", failure: Failure{Stage: "password", Code: "password_rejected", HTTPStatus: 503}},
		{name: "ambiguous MFA response", failure: Failure{Stage: "refresh", Code: "totp_rejected", HTTPStatus: 403}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := directImageStore(t)
			cfg, err := s.ImageSupplySettings(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.SetImageSupplyEnabled(ctx, true, cfg.Revision); err != nil {
				t.Fatal(err)
			}
			var original ImageLoginReceipt
			if tc.authFree {
				imageSupplyOAuth(t, s, "legacy@example.test", "team", "fixture-team-at", "fixture-team-rt")
				account := imageSupplyOAuth(t, s, "legacy@example.test", "free", "fixture-auth-at", "fixture-auth-rt")
				original.AccountID, original.Email = account.ID, &account.Email
			} else {
				original = admitDirectImage(t, s, ctx, directImageRequest(1))
			}
			row := directImageInstall(t, s, ctx, original)
			row.State, row.QuotaRemaining, row.QuotaUncertain = "reauth_required", nil, true
			now, status := time.Now().UTC(), 401
			row.Observation = &ImageObservation{ID: "exact-identity-401", Kind: "auth_invalid", Code: "upstream_401", Stage: "identity",
				SourceEndpoint: strptr("web_me"), HTTPStatus: &status, ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision, CheckedAt: now}
			if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
				t.Fatal(err)
			}
			login := directImageClaim(t, s, ctx, "login")
			if login.Reason != "reauthorize" || login.ManagedRevision != row.ActiveRevision+1 {
				t.Fatalf("unexpected recovery: %+v", login)
			}
			if err := s.MarkImageLoginStarted(ctx, login); err != nil {
				t.Fatal(err)
			}
			if err := s.BeginImageLoginBrowserAttempt(ctx, login); err != nil {
				t.Fatal(err)
			}
			if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
				t.Fatal(err)
			}
			if tc.failure.Code == "" {
				if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "fresh-at", RefreshToken: "fresh-rt", ExpectedEmail: *original.Email}); err != nil {
					t.Fatal(err)
				}
				control := directImageClaim(t, s, ctx, "control")
				if err := s.MarkImageTaskSent(ctx, control); err != nil {
					t.Fatal(err)
				}
				row.OperationID, row.AcceptedRevision, row.ActiveRevision = control.OperationID, control.ManagedRevision, control.ManagedRevision
				row.State, row.QuotaMode, row.QuotaUncertain, row.Observation = "ready", "unreported", false, nil
				row.CredentialRevision++
				row.QuotaCheckedAt, row.CheckedAt = &now, &now
				wrong := row
				wrong.WorkspaceID = strptr("foreign-workspace")
				if err := s.ReconcileImageAccount(ctx, "image", wrong); err == nil {
					t.Fatal("foreign workspace installed")
				}
				if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
					t.Fatal(err)
				}
				guard := imageInventoryTestGuard(t, s, ctx)
				if err := s.CompleteImageSupplySync(ctx, time.Now().UTC(), map[int64]string{row.AccountID: row.OperationID}, "", guard); err != nil {
					t.Fatal(err)
				}
				got := imageSupplyBindingRow(t, s, ctx, original.AccountID).ImageSupply
				if !got.Schedulable || got.QuotaRemaining != nil || got.QuotaMode != "unreported" {
					t.Fatalf("incorrect recovery availability: %+v", got)
				}
				return
			}
			stopped, err := s.SettleImageLoginFailure(ctx, login, tc.failure, tc.failure.Code)
			if err != nil || !stopped {
				t.Fatalf("failure disposition=%t %v", stopped, err)
			}
			if !tc.remove {
				if control, err := s.ClaimImageTask(ctx, "control"); err != nil || control != nil {
					t.Fatalf("unexpected removal: %+v %v", control, err)
				}
				return
			}
			control := directImageClaim(t, s, ctx, "control")
			if control.DesiredState != "removed" || !control.Automatic || control.Permanent {
				t.Fatalf("unexpected removal %+v", control)
			}
			if err := s.ReconcileImageTaskReceipt(ctx, control, row); err != nil {
				t.Fatal(err)
			}
			if err := s.MarkImageTaskSent(ctx, control); err != nil {
				t.Fatal(err)
			}
			row.OperationID, row.AcceptedRevision, row.ActiveRevision = control.OperationID, control.ManagedRevision, control.ManagedRevision
			row.State, row.DesiredState, row.QuotaUncertain, row.Observation = "removed", "removed", false, nil
			if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
				t.Fatal(err)
			}
			h, err := s.GetImageOperationHistory(ctx, control.OperationID)
			if err != nil || h == nil || h.TaskState != "done" || h.OperationOutcome != "removed" {
				t.Fatalf("unconfirmed removal %+v %v", h, err)
			}
			if _, err := s.GetCredentialsByID(ctx, original.AccountID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestImageResumeAcceptsVerifiedUnreportedQuota(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	cfg, err := s.ImageSupplySettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetImageSupplyEnabled(ctx, true, cfg.Revision); err != nil {
		t.Fatal(err)
	}
	original := admitDirectImage(t, s, ctx, directImageRequest(1))
	row := directImageInstall(t, s, ctx, original)
	act := func(action string) {
		t.Helper()
		current := imageSupplyBindingRow(t, s, ctx, original.AccountID)
		_, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{
			RequestKey: "verified-unreported-" + action, AccountID: original.AccountID, Action: action,
			ExpectedRevision: current.ImageSupply.Revision, ExpectedSourceVersion: current.SourceVersion})
		if err != nil {
			t.Fatal(err)
		}
	}
	act("pause")
	pause := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, pause); err != nil {
		t.Fatal(err)
	}
	row.OperationID, row.AcceptedRevision, row.ActiveRevision = pause.OperationID, pause.ManagedRevision, pause.ManagedRevision
	row.State, row.DesiredState = "paused", "paused"
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatal(err)
	}
	act("resume")
	login := directImageClaim(t, s, ctx, "login")
	if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{
		AccessToken: "resume-at", RefreshToken: "resume-rt", ExpectedEmail: *original.Email}); err != nil {
		t.Fatal(err)
	}
	control := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, control); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	row.OperationID, row.AcceptedRevision, row.ActiveRevision = control.OperationID, control.ManagedRevision, control.ManagedRevision
	row.State, row.DesiredState, row.QuotaMode, row.QuotaRemaining = "ready", "active", "unreported", nil
	row.CredentialRevision++
	row.QuotaCheckedAt, row.CheckedAt = &now, &now
	for _, invalid := range []string{"foreign_workspace", "uncertain", "missing_check"} {
		wrong := row
		switch invalid {
		case "foreign_workspace":
			wrong.WorkspaceID = strptr("other-workspace")
		case "uncertain":
			wrong.QuotaUncertain = true
		case "missing_check":
			wrong.QuotaCheckedAt = nil
		}
		if err := s.ReconcileImageAccount(ctx, "image", wrong); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	for range 2 {
		if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
			t.Fatal(err)
		}
	}
	guard := imageInventoryTestGuard(t, s, ctx)
	if err := s.CompleteImageSupplySync(ctx, now, map[int64]string{row.AccountID: row.OperationID}, "", guard); err != nil {
		t.Fatal(err)
	}
	got := imageSupplyBindingRow(t, s, ctx, original.AccountID).ImageSupply
	history, err := s.GetImageOperationHistory(ctx, control.OperationID)
	if err != nil || history == nil || history.TaskState != "done" || history.OperationOutcome != "installed" ||
		!got.Schedulable || got.State != "ready" || got.QuotaRemaining != nil || got.QuotaMode != "unreported" {
		t.Fatalf("resume did not finish: binding=%+v history=%+v err=%v", got, history, err)
	}
}
