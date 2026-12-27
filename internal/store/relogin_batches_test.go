package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestReloginBatchDurabilityControlsAndDedupe(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	input := ReloginBatch{RequestKey: "batch-one", RouteID: 198, GroupID: 7, Items: []ReloginBatchItem{{AccountID: 1, State: "queued"}, {AccountID: 2, State: "queued"}, {AccountID: 3, State: "blocked"}}}
	b, err := s.CreateReloginBatch(ctx, input, []byte("one"))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.CreateReloginBatch(ctx, input, []byte("one"))
	if err != nil || replay.ID != b.ID {
		t.Fatal("idempotency", err)
	}
	if _, _, err = s.FindReloginBatch(ctx, input.RequestKey, []byte("different")); !errors.Is(err, ErrBatchConflict) {
		t.Fatal("changed request accepted")
	}
	input.RequestKey = "second"
	waiting, err := s.CreateReloginBatch(ctx, input, []byte("two"))
	if err != nil || waiting.Counts["waiting"] != 2 {
		t.Fatal("overlapping accounts not held", err, waiting.Counts)
	}
	i, ok, err := s.NextReloginBatchItem(ctx)
	if err != nil || !ok || i.State != "queued" {
		t.Fatal(i, err)
	}
	i.State = "running"
	i.AttemptID = 42
	i.Event("login", "started")
	if err = s.SaveReloginBatchItem(ctx, i); err != nil {
		t.Fatal(err)
	}
	if err = s.ControlReloginBatch(ctx, b.ID, "pause", ""); err != nil {
		t.Fatal(err)
	}
	if err = s.SettleReloginBatches(ctx); err != nil {
		t.Fatal(err)
	}
	b, _ = s.GetReloginBatch(ctx, b.ID)
	if b.State != "pausing" {
		t.Fatal(b.State)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	restored, ok, err := s.NextReloginBatchItem(ctx)
	if err != nil || !ok || restored.State != "running" || restored.AttemptID != 42 {
		t.Fatal("restart lost checkpoint", restored, err)
	}
	restored.State = "success"
	if err = s.SaveReloginBatchItem(ctx, restored); err != nil {
		t.Fatal(err)
	}
	if err = s.SettleReloginBatches(ctx); err != nil {
		t.Fatal(err)
	}
	b, _ = s.GetReloginBatch(ctx, b.ID)
	if b.State != "paused" || b.Counts["queued"] != 1 {
		t.Fatal(b)
	}
	if _, ok, err = s.NextReloginBatchItem(ctx); err != nil || ok {
		t.Fatal("paused dispatched")
	}
	if err = s.ControlReloginBatch(ctx, b.ID, "resume", ""); err != nil {
		t.Fatal(err)
	}
	if err = s.ControlReloginBatch(ctx, b.ID, "cancel", ""); err != nil {
		t.Fatal(err)
	}
	if err = s.SettleReloginBatches(ctx); err != nil {
		t.Fatal(err)
	}
	b, _ = s.GetReloginBatch(ctx, b.ID)
	if b.State != "canceled" || b.Counts["canceled"] != 1 || b.Counts["success"] != 1 || b.Counts["blocked"] != 1 {
		t.Fatal(b)
	}
	if err = s.ControlReloginBatch(ctx, b.ID, "resume", ""); !errors.Is(err, ErrBatchConflict) {
		t.Fatal("canceled resumed")
	}
}

func TestReloginBatchReviewDoesNotReplayLogin(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	b, err := s.CreateReloginBatch(ctx, ReloginBatch{RequestKey: "review", Items: []ReloginBatchItem{{AccountID: 10, State: "queued"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	i := b.Items[0]
	i.State = "review"
	i.DeliveryID = 99
	if err = s.SaveReloginBatchItem(ctx, i); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.NextReloginBatchItem(ctx); err != nil || ok {
		t.Fatal("review dispatched")
	}
	if err = s.ReconcileReloginBatch(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	i, ok, err := s.NextReloginReview(ctx)
	if err != nil || !ok || i.State != "review" || i.DeliveryID != 99 {
		t.Fatal(i, err)
	}
}
