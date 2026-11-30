package store

import (
	"context"
	"testing"
	"time"
)

func TestInspectionTerminalOutcomeRetainsFrozenBinding(t *testing.T) {
	for _, path := range []string{"login", "check"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			s, _ := testStore(t)
			id := checkTestAccount(t, s, "retained")
			b, err := s.GetSub2Import(ctx, "test", id)
			if err != nil {
				t.Fatal(err)
			}
			other, _, err := s.CreateOrGetSub2Import(ctx, "other", id, "other-op", "other-key", []byte("{}"))
			if err != nil {
				t.Fatal(err)
			}
			if err = s.UpdateSub2Import(ctx, other.ID, "imported", true, b.Sub2AccountID, ""); err != nil {
				t.Fatal(err)
			}
			if err = s.RecordInspectionInventory(ctx, InspectionInventory{
				Destination: "test", Instance: "test", ObservedAt: time.Now(), Complete: true,
				RemoteIDs: []int64{b.Sub2AccountID}, ErrorIDs: []int64{b.Sub2AccountID},
				Findings: []InspectionFinding{{RemoteID: b.Sub2AccountID, AccountID: id, Binding: &b,
					SourceVersion: b.CredentialVersion, TargetWorkspace: "workspace", Category: "plus", State: "pending", Reason: "current_paid_workspace"}},
			}); err != nil {
				t.Fatal(err)
			}
			if path == "login" {
				attempt, err := s.StartAttempt(ctx, "retained@example.test")
				if err != nil {
					t.Fatal(err)
				}
				defer attempt.Release()
				err = s.FinishAttempt(ctx, attempt.ID, false, nil, &Failure{Stage: "mfa", Code: "account_deactivated", AccountStatus: "deactivated", HTTPStatus: 403, Message: "official rejection"})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				checkTestBatch(t, s, "terminal-check", 1, id)
				work := checkTestClaim(t, s)
				status, attempted := 403, true
				_, err = s.FinishAccountCheck(ctx, work.Check.ID, AccountCheckResult{Outcome: "account_disabled",
					ErrorCode: "account_deactivated", HTTPStatus: &status, RequestAttempted: &attempted, Message: "official rejection"})
				if err != nil {
					t.Fatal(err)
				}
			}
			account, err := s.GetAccountByID(ctx, id)
			if err != nil || !account.IsOfficialUnavailable() {
				t.Fatalf("official retirement missing: %v", err)
			}
			assertLifecycleBinding(t, s, b.ID, "imported", b.CredentialVersion)
			assertLifecycleBinding(t, s, other.ID, "cleanup_pending", b.CredentialVersion)
			var grants int
			var key string
			err = s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(dedupe_key),'') FROM account_lifecycle_events
				WHERE account_id=? AND source='cleanup_authorization'`, id).Scan(&grants, &key)
			other.Sub2AccountID = b.Sub2AccountID
			if err != nil || grants != 1 || key != other.OfficialCleanupEvidenceKey(b.CredentialVersion) {
				t.Fatalf("expected only the other binding's cleanup grant: count=%d key=%q err=%v", grants, key, err)
			}
		})
	}
}
