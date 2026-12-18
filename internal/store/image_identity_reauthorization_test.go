package store

import (
	"testing"
	"time"
)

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
