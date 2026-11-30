package store

import (
	"context"
	"errors"
	"testing"
)

func TestAccountDeliveryIntentReceiptAndObservation(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	task := deliveryTestLogin(t, s, "intent-receipt@example.test")
	if task.FirstClaimedAt != nil || task.CheckingStartedAt != nil {
		t.Fatalf("unqueued observation: %+v", task)
	}
	if err := s.ClaimAccountDelivery(ctx, task); err != nil {
		t.Fatal(err)
	}
	task.ErrorCode = "account_busy"
	deferment, err := s.UpdateAccountDeliveryForOperation(ctx, task, "queued", "", "", nil, 0)
	if err != nil || deferment.AccountBusyCount != 1 || deferment.ErrorCode != "account_busy" || deferment.CheckingStartedAt != nil {
		t.Fatalf("busy lease: %+v %v", deferment, err)
	}
	checking, err := s.UpdateAccountDeliveryForOperation(ctx, task, "checking", "", "", nil, 0)
	if err != nil || checking.FirstClaimedAt == nil || checking.CheckingStartedAt == nil {
		t.Fatalf("dispatch checkpoints: %+v %v", checking, err)
	}
	checking.ErrorCode = "group_unavailable"
	blocked, err := s.UpdateAccountDeliveryForOperation(ctx, checking, "requires_action", "分组不可用", "核对分组", nil, 0)
	if err != nil || blocked.ErrorCode != checking.ErrorCode {
		t.Fatalf("persisted failure: %+v %v", blocked, err)
	}
	ticket := DeliveryExpectation{ID: task.ID, CredentialVersion: task.CredentialVersion, IntentRevision: task.IntentRevision}
	options := task.Options
	options.GroupIDs = []int64{7}
	renewed, err := s.QueueAccountDelivery(ctx, task.AccountID, task.DestinationKey, options, ticket)
	if err != nil || renewed.ID != task.ID || renewed.IntentRevision != task.IntentRevision+1 ||
		renewed.ErrorCode != "" || renewed.FirstClaimedAt != nil || renewed.CheckingStartedAt != nil || renewed.State != "queued" {
		t.Fatalf("revised delivery: %+v %v", renewed, err)
	}
	duplicate, err := s.QueueAccountDelivery(ctx, task.AccountID, task.DestinationKey, options, ticket)
	if err != nil || duplicate.IntentRevision != renewed.IntentRevision || duplicate.ID != renewed.ID {
		t.Fatalf("duplicate did not return its committed receipt: %+v %v", duplicate, err)
	}
	if _, err := s.QueueAccountDelivery(ctx, task.AccountID, task.DestinationKey, task.Options, ticket); !errors.Is(err, ErrAccountDeliverySettled) {
		t.Fatalf("stale page changed delivery parameters: %v", err)
	}
	if err := s.ClaimAccountDelivery(ctx, task); !errors.Is(err, ErrAccountDeliverySettled) {
		t.Fatalf("stale worker claimed new revision: %v", err)
	}
	if _, err := s.UpdateAccountDeliveryForOperation(ctx, checking, "requires_action", "stale", "stale", nil, 0); !errors.Is(err, ErrAccountDeliverySettled) {
		t.Fatalf("stale worker overwrote new revision: %v", err)
	}
	if _, err := s.UpdateAccountDeliveryForOperation(ctx, renewed, "requires_action", "check", "check", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.WakeAccountDeliveryForIntent(ctx, task); !errors.Is(err, ErrAccountDeliverySettled) {
		t.Fatalf("stale retry accepted: %v", err)
	}
	if err := s.WakeAccountDeliveryForIntent(ctx, renewed); err != nil {
		t.Fatal(err)
	}
	later := deliveryTestLogin(t, s, "intent-receipt@example.test")
	prior, err := s.GetAccountDelivery(ctx, task.ID)
	if err != nil || prior.SupersededBy != later.ID || prior.State != "canceled" || prior.ErrorCode != "superseded" || later.AllowCreate || later.ErrorCode != "delivery_options_changed" {
		t.Fatalf("changed parameters were silently inherited: prior=%+v later=%+v err=%v", prior, later, err)
	}
	// The explicit first-import action resolves changed unsent parameters.
	manual, err := s.QueueAccountDelivery(ctx, later.AccountID, later.DestinationKey, later.Options)
	if err != nil || !manual.AllowCreate || manual.ImportOperationID != "" || manual.IntentRevision != later.IntentRevision+1 {
		t.Fatalf("manual correction: %+v %v", manual, err)
	}
	repeated := deliveryTestLogin(t, s, "intent-receipt@example.test")
	if !repeated.AllowCreate || repeated.State != "queued" {
		t.Fatalf("authorization was lost: %+v", repeated)
	}
	due, err := s.ListDueAccountDeliveries(ctx, repeated.UpdatedAt, 10, repeated.DestinationKey)
	if err != nil || len(due) != 1 || due[0].ID != repeated.ID {
		t.Fatalf("latest intent unreachable: %+v %v", due, err)
	}
}
