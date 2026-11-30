package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestAutomaticPlanInteractionSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		source, stage, code string
	}{
		{"inspection", "password", "password_rejected"},
		{"inspection", "email", "credentials_rejected"},
		{"image", "email", "email_verification_required"},
		{"inspection", "mfa", "account_deactivated"},
	} {
		t.Run(tc.source+"/"+tc.code, func(t *testing.T) {
			ctx := context.Background()
			var s *Store
			var lease *AccountRecoveryLease
			var work PlanConfirmationWork
			var binding *Sub2Import
			if tc.source == "image" {
				imageStore, _, account, _ := imageAccountReviewFixture(t, false)
				s = imageStore
				lease, work = beginImageAccountReview(t, s, ctx, account)
			} else {
				inspectionStore, f := inspectionPlanFixture(t)
				s, binding = inspectionStore, f.Binding
				if _, err := s.CreateInspectionPlanConfirmation(ctx, f); err != nil {
					t.Fatal(err)
				}
				pending, err := s.ClaimPlanConfirmation(ctx, true)
				if err != nil || pending == nil {
					t.Fatalf("claim: %+v %v", pending, err)
				}
				work = *pending
				lease, err = s.AcquireAccountRecovery(ctx, f.AccountID)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(lease.Release)
				attempt, err := s.BeginPlanConfirmation(ctx, lease, work)
				if err != nil {
					t.Fatal(err)
				}
				work.AttemptID = attempt.ID
			}
			official := tc.code == "account_deactivated"
			failure := Failure{Stage: tc.stage, Code: tc.code, HTTPStatus: 401}
			if official {
				failure.HTTPStatus = 403
			}
			if err := s.FinishPlanConfirmation(ctx, lease, work, nil, &failure, PlanRequiresAction, tc.code, nil); err != nil {
				t.Fatal(err)
			}
			lease.Release()
			var path string
			if err := s.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := Open(path, filepath.Join(filepath.Dir(path), "secret.key"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			item, err := s.GetPlanConfirmation(ctx, work.BatchID)
			if err != nil || len(item.Items) != 1 || item.Items[0].ReasonCode == nil {
				t.Fatalf("confirmation: %+v %v", item, err)
			}
			account, err := s.GetAccountByID(ctx, work.AccountID)
			if err != nil || account.IsTerminalUnavailable() != official || account.IsOfficialUnavailable() != official {
				t.Fatalf("account status=%s policy=%s err=%v", account.Status, account.Sub2Policy, err)
			}
			if official {
				if item.Items[0].State != PlanFailed || *item.Items[0].ReasonCode != "account_terminal" {
					t.Fatalf("official result: %+v", item.Items[0])
				}
				return
			}
			if item.Items[0].State != PlanRequiresAction || *item.Items[0].ReasonCode != tc.code || item.Items[0].NextRetryAt != nil {
				t.Fatalf("interaction result: %+v", item.Items[0])
			}
			var savedStage, savedCode, savedStatus string
			var retryable bool
			if err := s.db.QueryRow(`SELECT status,stage,error_code,retryable FROM login_attempts WHERE id=?`, work.AttemptID).Scan(&savedStatus, &savedStage, &savedCode, &retryable); err != nil || savedStatus != "failed" || savedStage != tc.stage || savedCode != tc.code || retryable {
				t.Fatalf("attempt status=%s stage=%s code=%s retryable=%t err=%v", savedStatus, savedStage, savedCode, retryable, err)
			}
			if _, err := s.GetCredentialsByID(ctx, work.AccountID); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.GetOAuthResultByID(ctx, work.AccountID); err != nil {
				t.Fatal(err)
			}
			if binding != nil {
				assertLifecycleBinding(t, s, binding.ID, "imported", binding.CredentialVersion)
			}
		})
	}
}
