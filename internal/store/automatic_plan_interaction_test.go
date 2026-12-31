package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestAutomaticPlanRejectionRetiresAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		source, stage, code string
	}{
		{"inspection", "password", "password_rejected"},
		{"inspection", "email", "credentials_rejected"},
		{"image", "email", "email_verification_required"},
		{"inspection", "mfa", "totp_rejected"},
		{"image", "mfa", "totp_rejected"},
		{"inspection", "phone", "phone_verification_required"},
		{"inspection", "mfa", "verification_code_rejected"},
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
			repairable := (tc.stage == "mfa" && !official) || tc.code == "email_verification_required"
			if repairable {
				if err != nil || account.IsTerminalUnavailable() || (item.Items[0].State != PlanRequiresAction && !(tc.source == "image" && item.Items[0].State == PlanFailed)) || item.Items[0].NextRetryAt != nil {
					t.Fatalf("MFA must await updated credentials: account=%+v item=%+v err=%v", account.Status, item.Items[0], err)
				}
				if _, err := s.GetCredentialsByID(ctx, work.AccountID); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil || !account.IsTerminalUnavailable() || account.IsOfficialUnavailable() != official {
				t.Fatalf("account status=%s policy=%s err=%v", account.Status, account.Sub2Policy, err)
			}
			if item.Items[0].State != PlanFailed || *item.Items[0].ReasonCode != "account_terminal" || item.Items[0].NextRetryAt != nil {
				t.Fatalf("terminal result: %+v", item.Items[0])
			}
			var savedStage, savedCode, savedStatus string
			var retryable bool
			if err := s.db.QueryRow(`SELECT status,stage,error_code,retryable FROM login_attempts WHERE id=?`, work.AttemptID).Scan(&savedStatus, &savedStage, &savedCode, &retryable); err != nil || savedStatus != "failed" || savedStage != tc.stage || savedCode != tc.code || retryable {
				t.Fatalf("attempt status=%s stage=%s code=%s retryable=%t err=%v", savedStatus, savedStage, savedCode, retryable, err)
			}
			want := ErrAccountDiscarded
			if official {
				want = ErrAccountOfficialUnavailable
			}
			if _, err := s.GetCredentialsByID(ctx, work.AccountID); !errors.Is(err, want) {
				t.Fatalf("terminal credential access: %v", err)
			}
			if binding != nil {
				assertLifecycleBinding(t, s, binding.ID, "imported", binding.CredentialVersion)
			}
		})
	}
}

func TestAutomaticPlanLegacyTOTPRejectionRemainsRepairable(t *testing.T) {
	s, f := inspectionPlanFixture(t)
	ctx := context.Background()
	if _, err := s.CreateInspectionPlanConfirmation(ctx, f); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, true)
	if err != nil || work == nil {
		t.Fatalf("claim: %+v %v", work, err)
	}
	lease, err := s.AcquireAccountRecovery(ctx, f.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	attempt, err := s.BeginPlanConfirmation(ctx, lease, *work)
	if err != nil {
		t.Fatal(err)
	}
	finished := attempt.StartedAt.Unix()
	// An older release left this deterministic rejection awaiting an operator.
	if _, err = s.db.Exec(`UPDATE login_attempts SET status='failed',stage='mfa',error_code='totp_rejected',http_status=403,finished_at=? WHERE id=?`, finished, attempt.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE accounts SET status='failed',last_error_code='totp_rejected',updated_at=? WHERE id=?`, finished, f.AccountID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE plan_confirmation_items SET state='requires_action',reason_code='totp_rejected' WHERE id=?`, work.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = s.convergeDiscardedAttempts(ctx); err != nil {
			t.Fatal(err)
		}
	}
	a, err := s.GetAccountByID(ctx, f.AccountID)
	if err != nil || a.IsTerminalUnavailable() || a.IsOfficialUnavailable() {
		t.Fatalf("legacy failure retained: %s %v", a.Sub2Policy, err)
	}
	var events int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM account_lifecycle_events WHERE account_id=? AND source='login_discarded' AND code='totp_rejected'`, a.ID).Scan(&events); err != nil || events != 0 {
		t.Fatalf("non-idempotent evidence: %d %v", events, err)
	}
	// The independently managed binding remains for the inspection cleanup owner.
	assertLifecycleBinding(t, s, f.Binding.ID, "imported", f.Binding.CredentialVersion)
}
