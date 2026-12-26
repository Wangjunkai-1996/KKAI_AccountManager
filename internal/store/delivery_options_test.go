package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDeliveryOptionsNameFieldsValidation(t *testing.T) {
	for _, tc := range []struct {
		name, input, want string
		invalid           bool
	}{
		{"legacy_default", "", "", false},
		{"blank", "  ", "", false},
		{"trim", "  测试池_A  ", "测试池_A", false},
		{"unicode_limit", strings.Repeat("池", 32), strings.Repeat("池", 32), false},
		{"too_long", strings.Repeat("池", 33), "", true},
		{"newline", "A\nB", "", true},
		{"control", "A\x00B", "", true},
		{"unicode_control", "A\u009fB", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := DefaultDeliveryOptions()
			options.Merchant = tc.input
			err := options.Validate()
			if (err != nil) != tc.invalid || err == nil && options.Merchant != tc.want {
				t.Fatalf("merchant=%q err=%v", options.Merchant, err)
			}
		})
	}
}

func TestDeliveryOptionsValidateForImportRequiresNameFields(t *testing.T) {
	base := DeliveryOptions{Priority: 1, Concurrency: 3, Merchant: "号商", Deadline: "2026-12-31"}
	if err := base.ValidateForImport(); err != nil {
		t.Fatal(err)
	}
	bound := base
	bound.BoundGroupID = 7
	if bound.Validate() != nil || bound.ValidateForImport() == nil {
		t.Fatal("original-account group intent must never authorize creation")
	}
	bound.BoundGroupID = -1
	if bound.Validate() == nil {
		t.Fatal("negative group accepted")
	}
	for _, tc := range []struct {
		name     string
		merchant string
		deadline string
	}{
		{"missing_merchant", "", base.Deadline},
		{"missing_deadline", base.Merchant, ""},
		{"blank_merchant", "  ", base.Deadline},
		{"blank_deadline", base.Merchant, "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := base
			options.Merchant, options.Deadline = tc.merchant, tc.deadline
			if err := options.ValidateForImport(); err == nil {
				t.Fatal("expected required field validation error")
			}
		})
	}
}

func TestDeliveryOptionsPreservesEgressOrder(t *testing.T) {
	options := DefaultDeliveryOptions()
	options.EgressRouteIDs = []int64{9, 3, 9, 5}
	if err := options.Validate(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(options.EgressRouteIDs, []int64{9, 3, 5}) {
		t.Fatalf("egress order changed: %v", options.EgressRouteIDs)
	}
	options.EgressRouteIDs = []int64{0}
	if err := options.Validate(); err == nil {
		t.Fatal("invalid route ID accepted")
	}
}

func TestInitialGroupsPendingUsesOriginalOperation(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	first := deliveryTestLogin(t, s, "pending-groups@example.test")
	next := first
	next.ID++
	next.ImportOperationID = "original"
	check := func(d AccountDelivery, want bool) {
		t.Helper()
		if pending, err := s.InitialGroupsPending(ctx, d); err != nil || pending != want {
			t.Fatalf("pending=%v want=%v err=%v", pending, want, err)
		}
	}
	if _, err := s.db.Exec("UPDATE account_deliveries SET import_operation_id=? WHERE id=?", next.ImportOperationID, first.ID); err != nil {
		t.Fatal(err)
	}
	check(next, false) // The initial request selected no groups.
	if _, err := s.db.Exec(`UPDATE account_deliveries SET options_json=json_set(options_json,'$.group_ids',json('[7]')) WHERE id=?`, first.ID); err != nil {
		t.Fatal(err)
	}
	check(next, true)
	other := next
	other.ImportOperationID = "unrelated"
	check(other, false)
	other = next
	other.DestinationKey = "elsewhere"
	check(other, false)
	// Completed recovery is authoritative even before the delivery backlink.
	task, _, err := s.CreateAccountDeliveryRecoveryTask(ctx, first.ID, first.AccountID, 42, first.CredentialVersion, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAccountRecoveryTask(ctx, task.ID, RecoveryCompleted, ""); err != nil {
		t.Fatal(err)
	}
	check(next, false)
}

func TestQueueAccountDeliveryCorrectsUnsentRequiresAction(t *testing.T) {
	s, _ := testStore(t)
	if err := s.migrateAccountDeliveries(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "delivery-options@example.test", Password: "fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{AccessToken: "fixture-at", RefreshToken: "fixture-rt", PlanType: "plus"}, nil); err != nil {
		t.Fatal(err)
	}
	old, err := s.QueueAccountDelivery(ctx, account.ID, "fixture", DeliveryOptions{GroupIDs: []int64{7}, Priority: 1, Concurrency: 3})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAccountDelivery(ctx, old.ID, "requires_action", "分组已删除", "重新选择分组", nil, 0); err != nil {
		t.Fatal(err)
	}
	updated, err := s.QueueAccountDelivery(ctx, account.ID, "fixture", DeliveryOptions{GroupIDs: []int64{8}, Priority: 2, Concurrency: 4})
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != old.ID || updated.State != "queued" || len(updated.Options.GroupIDs) != 1 || updated.Options.GroupIDs[0] != 8 || updated.Options.Priority != 2 || updated.Options.Concurrency != 4 {
		t.Fatalf("unsent manual delivery was not corrected: old=%+v updated=%+v", old, updated)
	}
	due, err := s.ListDueAccountDeliveries(ctx, time.Now(), 10)
	if err != nil || len(due) != 1 || due[0].ID != old.ID {
		t.Fatalf("corrected delivery was not woken: due=%+v err=%v", due, err)
	}
}

func TestQueueAccountDeliveryRejectsBlockedExistingIntent(t *testing.T) {
	for _, scenario := range []string{"canceled", "handoff_requires_action", "handoff_manual", "handoff_canceled", "unknown_import"} {
		t.Run(scenario, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			delivery := deliveryTestLogin(t, s, "blocked-delivery@example.test")
			want := ErrAccountDeliveryRequiresAction
			switch scenario {
			case "canceled":
				want = ErrAccountDeliverySettled
				if _, err := s.UpdateAccountDelivery(ctx, delivery.ID, "canceled", "人工取消", "", nil, 0); err != nil {
					t.Fatal(err)
				}
			case "unknown_import":
				binding, _, err := s.CreateOrGetSub2Import(ctx, delivery.DestinationKey, delivery.AccountID, "existing-op", "existing-key", []byte(`{}`))
				if err != nil {
					t.Fatal(err)
				}
				if err := s.UpdateSub2Import(ctx, binding.ID, "unknown", false, 0, "结果未知"); err != nil {
					t.Fatal(err)
				}
				if _, err := s.UpdateAccountDelivery(ctx, delivery.ID, "requires_action", "需核对远端结果", "核对导入", nil, 0); err != nil {
					t.Fatal(err)
				}
			default:
				task, _, err := s.CreateAccountDeliveryRecoveryTask(ctx, delivery.ID, delivery.AccountID, 42, delivery.CredentialVersion, true)
				if err != nil {
					t.Fatal(err)
				}
				state := "verifying"
				if scenario == "handoff_requires_action" {
					state = "requires_action"
				}
				if _, err := s.UpdateAccountDelivery(ctx, delivery.ID, state, "", "", nil, task.ID); err != nil {
					t.Fatal(err)
				}
				if scenario == "handoff_canceled" {
					want = ErrAccountDeliverySettled
					if _, err := s.UpdateAccountRecoveryTask(ctx, task.ID, RecoveryCanceled, "人工暂停"); err != nil {
						t.Fatal(err)
					}
				} else if scenario == "handoff_manual" {
					if _, err := s.RecordAccountRecoveryFailure(ctx, task.ID, RecoveryFailure{State: RecoveryUnknown, RetryAction: "manual", ManualAction: "核对分组"}); err != nil {
						t.Fatal(err)
					}
				}
			}
			before, err := s.GetAccountDelivery(ctx, delivery.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.QueueAccountDelivery(ctx, delivery.AccountID, delivery.DestinationKey, DeliveryOptions{GroupIDs: []int64{8}, Priority: 2, Concurrency: 4})
			if !errors.Is(err, want) {
				t.Fatalf("blocked delivery falsely accepted: err=%v want=%v", err, want)
			}
			after, err := s.GetAccountDelivery(ctx, delivery.ID)
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("blocked intent mutated: before=%+v after=%+v err=%v", before, after, err)
			}
		})
	}
}

func TestFingerprintDefaultsAndLegacySnapshot(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	for _, mode := range []string{"", "off", "device", "session", "full", "invalid"} {
		opt := DefaultDeliveryOptions()
		opt.FingerprintMode = mode
		err := opt.Validate()
		if (err != nil) != (mode == "invalid") {
			t.Fatalf("mode=%s err=%v", mode, err)
		}
		if mode == "" && opt.FingerprintMode != "device" {
			t.Fatal("missing mode not default device")
		}
	}
	if _, err := s.db.Exec(`INSERT INTO sub2_delivery_defaults(destination_key,options_json) VALUES('legacy','{"group_ids":[],"priority":1,"concurrency":3}')`); err != nil {
		t.Fatal(err)
	}
	defaults, err := s.GetDeliveryDefaults(ctx, "legacy")
	if err != nil || defaults.FingerprintMode != "device" {
		t.Fatalf("legacy defaults: %+v %v", defaults, err)
	}
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "fingerprint@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	delivery, err := s.FinishAttemptAndQueueDelivery(ctx, attempt.ID, &Result{AccessToken: "at", RefreshToken: "rt", PlanType: "team"}, "legacy", defaults)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE account_deliveries SET options_json='{"group_ids":[],"priority":1,"concurrency":3}' WHERE id=?`, delivery.ID); err != nil {
		t.Fatal(err)
	}
	frozen, err := s.GetAccountDelivery(ctx, delivery.ID)
	if err != nil || frozen.AccountID != account.ID || frozen.Options.FingerprintMode != "full" {
		t.Fatalf("legacy task: %+v %v", frozen, err)
	}
	defaults.FingerprintMode = "session"
	if err := s.SaveDeliveryDefaults(ctx, "legacy", defaults); err != nil {
		t.Fatal(err)
	}
	frozen, err = s.GetAccountDelivery(ctx, delivery.ID)
	if err != nil || frozen.Options.FingerprintMode != "full" {
		t.Fatal("defaults rewrote snapshot")
	}
}
