package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAccountDeliveryReceiptRetryFencesFailureAndBinding(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	d := deliveryTestLogin(t, s, "receipt-retry@example.test")
	b, err := s.LinkSub2Account(ctx, d.DestinationKey, d.AccountID, 42, "linked-receipt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE account_deliveries SET import_operation_id=? WHERE id=?", b.OperationID, d.ID); err != nil {
		t.Fatal(err)
	}
	task, _, err := s.CreateAccountDeliveryRecoveryTask(ctx, d.ID, d.AccountID, b.Sub2AccountID, d.CredentialVersion, true, b)
	if err != nil {
		t.Fatal(err)
	}
	d, err = s.UpdateAccountDelivery(ctx, d.ID, "verifying", "", "", nil, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := s.UpdateAccountRecoveryTask(ctx, task.ID, RecoveryUnknown, "interrupted")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"new revision", "new operation", "old failure", "different account", "different remote"} {
		t.Run(name, func(t *testing.T) {
			delivery, recovery := d, failed
			switch name {
			case "new revision":
				delivery.IntentRevision++
			case "new operation":
				delivery.ImportOperationID += "-other"
			case "old failure":
				recovery.UpdatedAt = recovery.UpdatedAt.Add(-time.Millisecond)
			case "different account":
				recovery.AccountID++
			case "different remote":
				recovery.Sub2AccountID++
			}
			if _, err := s.RetryAccountRecoveryTaskForReceipt(ctx, recovery, delivery, false); !errors.Is(err, ErrAccountRecoveryStale) {
				t.Fatalf("stale receipt: %v", err)
			}
		})
	}
	queued, err := s.RetryAccountRecoveryTaskForReceipt(ctx, failed, d, false)
	if err != nil || queued.ID != task.ID || queued.State != RecoveryQueued || queued.ManualAttempt() {
		t.Fatalf("exact retry: %+v %v", queued, err)
	}
}

func TestAccountDeliveryCompletedReverseHandoff(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	old := deliveryTestLogin(t, s, "reverse-completion@example.test")
	task, _, err := s.CreateAccountDeliveryRecoveryTask(ctx, old.ID, old.AccountID, 42, old.CredentialVersion, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAccountRecoveryTask(ctx, task.ID, RecoveryCompleted, ""); err != nil {
		t.Fatal(err)
	}
	latest := deliveryTestLogin(t, s, "reverse-completion@example.test")
	if complete, err := s.HasEarlierCompletedDelivery(ctx, old.AccountID, latest.ID); err != nil || !complete {
		t.Fatalf("missed completed reverse handoff: %v %v", complete, err)
	}
	if _, err := s.db.Exec("UPDATE account_recovery_tasks SET destination_key='other' WHERE id=?", task.ID); err != nil {
		t.Fatal(err)
	}
	if complete, err := s.HasEarlierCompletedDelivery(ctx, old.AccountID, latest.ID); err != nil || complete {
		t.Fatalf("credited completion in another destination: %v %v", complete, err)
	}
}

func TestAccountDeliveryWorkspaceHoldSurvivesReloginAndOptionChange(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"repeated login", "changed options"} {
		t.Run(name, func(t *testing.T) {
			s, _ := testStore(t)
			options := DefaultDeliveryOptions()
			options.Merchant, options.Deadline = "fixture", "2026-12-31"
			login := func(workspace string) AccountDelivery {
				t.Helper()
				_, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "workspace@example.test", Password: "fixture"})
				if err != nil {
					t.Fatal(err)
				}
				defer attempt.Release()
				d, err := s.FinishAttemptAndQueueDelivery(ctx, attempt.ID, &Result{PlanType: "plus", ChatGPTAccountID: workspace, AccessToken: "fixture", RefreshToken: "fixture"}, "test", options)
				if err != nil {
					t.Fatal(err)
				}
				return d
			}
			login("workspace-a")
			if name == "changed options" {
				options.Concurrency++
			}
			blocked := login("workspace-b")
			if name == "repeated login" {
				blocked = login("workspace-b")
			}
			ticket := DeliveryExpectation{ID: blocked.ID, IntentRevision: blocked.IntentRevision, CredentialVersion: blocked.CredentialVersion}
			_, err := s.QueueAccountDelivery(ctx, blocked.AccountID, blocked.DestinationKey, options, ticket)
			got, readErr := s.GetAccountDelivery(ctx, blocked.ID)
			if err == nil || readErr != nil || got.AllowCreate || got.State != "requires_action" || got.ErrorCode != "identity_changed" {
				t.Fatalf("changed workspace did not retain its review: state=%s code=%s allow=%v err=%v readErr=%v", got.State, got.ErrorCode, got.AllowCreate, err, readErr)
			}
		})
	}
}

func TestAccountDeliveryManualLegacyNonceHonorsCompletedHistory(t *testing.T) {
	for _, hasHistory := range []bool{false, true} {
		s, _ := testStore(t)
		ctx := context.Background()
		first := deliveryTestLogin(t, s, "historical-nonce@example.test")
		if hasHistory {
			if _, err := s.UpdateAccountDelivery(ctx, first.ID, "completed", "", "", nil, 0); err != nil {
				t.Fatal(err)
			}
		}
		d := deliveryTestLogin(t, s, "historical-nonce@example.test")
		const oldNonce = "delivery-0123456789abcdef0123456789abcdef"
		if _, err := s.db.Exec("UPDATE account_deliveries SET state='requires_action',allow_create=1,import_operation_id=?,error_code='',manual_action='核对旧任务' WHERE id=?", oldNonce, d.ID); err != nil {
			t.Fatal(err)
		}
		options := DefaultDeliveryOptions()
		options.Merchant, options.Deadline = "fixture", "2026-12-31"
		ticket := DeliveryExpectation{ID: d.ID, CredentialVersion: d.CredentialVersion, IntentRevision: d.IntentRevision}
		got, err := s.QueueAccountDelivery(ctx, d.AccountID, d.DestinationKey, options, ticket)
		if hasHistory {
			if !errors.Is(err, ErrFirstImportAuthorizationRequired) || got.ImportOperationID != oldNonce || got.IntentRevision != d.IntentRevision {
				t.Fatalf("completed history reopened: %+v %v", got, err)
			}
		} else if err != nil || got.ImportOperationID != "" || got.IntentRevision != d.IntentRevision+1 || !got.AllowCreate || got.State != "queued" {
			t.Fatalf("unsent legacy receipt was not repaired: %+v %v", got, err)
		}
	}
}

func TestAccountDeliveryWakeOnlyReconciledOperation(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	d := deliveryTestLogin(t, s, "wake-receipt@example.test")
	b, err := s.LinkSub2Account(ctx, d.DestinationKey, d.AccountID, 41, "linked-reconciled")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE account_deliveries SET import_operation_id=?,state='requires_action',error_code='identity_changed' WHERE id=?", b.OperationID, d.ID); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"identity_changed", "import_unconfirmed"} {
		if _, err := s.db.Exec("UPDATE account_deliveries SET error_code=? WHERE id=?", code, d.ID); err != nil {
			t.Fatal(err)
		}
		receipt, err := s.GetAccountDelivery(ctx, d.ID)
		if err != nil {
			t.Fatal(err)
		}
		wrong := receipt
		wrong.IntentRevision++
		for _, seen := range []AccountDelivery{wrong, receipt} {
			if err := s.WakeReconciledDelivery(ctx, seen, b); err != nil {
				t.Fatal(err)
			}
			got, err := s.GetAccountDelivery(ctx, d.ID)
			shouldWake := seen.IntentRevision == receipt.IntentRevision && code == "import_unconfirmed"
			if err != nil || (got.State == "queued") != shouldWake {
				t.Fatalf("wake(%s, revision %d): %+v, %v", code, seen.IntentRevision, got, err)
			}
		}
	}
}

func TestAccountDeliveryLateImportResultCannotReplaceNewVersion(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	d := deliveryTestLogin(t, s, "late-result@example.test")
	old, _, err := s.CreateOrGetSub2Import(ctx, d.DestinationKey, d.AccountID, "real-op", "real-key", []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	fresh := deliveryTestLogin(t, s, "late-result@example.test")
	if _, err := s.db.Exec("UPDATE sub2_imports SET credential_version=? WHERE id=?", fresh.CredentialVersion, old.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSub2ImportForOperation(ctx, old, "failed", false, 0, "old result"); !errors.Is(err, ErrAccountRecoveryStale) {
		t.Fatalf("old version overwrote same operation: %v", err)
	}
	current, err := s.GetSub2ImportByID(ctx, old.ID)
	if err != nil || current.State != "queued" || current.OperationID != old.OperationID || current.CredentialVersion != fresh.CredentialVersion {
		t.Fatalf("new version changed: %+v, %v", current, err)
	}
	if err := s.UpdateSub2ImportForOperation(ctx, current, "imported", true, 53, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSub2ImportForOperation(ctx, current, "unknown", false, 0, "late response"); !errors.Is(err, ErrAccountRecoveryStale) {
		t.Fatalf("confirmed operation downgraded: %v", err)
	}
}

func TestAccountDeliveryManualAfterLocalLoginFreezesCurrentBinding(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	first := deliveryTestLogin(t, s, "manual-bound@example.test")
	b, err := s.LinkSub2Account(ctx, first.DestinationKey, first.AccountID, 75, "linked-manual")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateOAuthResultByID(ctx, first.AccountID, Result{PlanType: "plus", AccessToken: "new", RefreshToken: "fixture"}); err != nil {
		t.Fatal(err)
	}
	version, err := s.GetAccountCredentialVersion(ctx, first.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	ticket := DeliveryExpectation{ID: first.ID, CredentialVersion: version, IntentRevision: first.IntentRevision}
	for i := 0; i < 2; i++ {
		got, err := s.QueueAccountDeliveryFromReceipt(ctx, first.AccountID, first.DestinationKey, first.Options, ticket)
		if err != nil || got.CredentialVersion != version || got.State != "queued" || got.AllowCreate || got.ReconcileOnly ||
			got.OriginalBindingID != b.ID || got.OriginalBindingVersion != b.CredentialVersion || got.OriginalRemoteID != b.Sub2AccountID || got.ImportOperationID != b.OperationID {
			t.Fatalf("manual request did not freeze the confirmed binding: %+v %v", got, err)
		}
	}
}
