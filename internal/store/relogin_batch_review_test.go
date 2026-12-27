package store

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

func TestReloginBatchMixedWaitingAndAutomaticContinuation(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	old, err := s.CreateReloginBatch(ctx, ReloginBatch{RequestKey: "old", Items: []ReloginBatchItem{{AccountID: 1, State: "review"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	input := ReloginBatch{RequestKey: "new", Items: []ReloginBatchItem{{AccountID: 1, State: "queued"}, {AccountID: 2, State: "queued"}}}
	b, err := s.CreateReloginBatch(ctx, input, []byte("new"))
	if err != nil || b.Counts["waiting"] != 1 || b.Counts["queued"] != 1 {
		t.Fatal(b.Counts, err)
	}
	replay, err := s.CreateReloginBatch(ctx, input, []byte("new"))
	if err != nil || replay.ID != b.ID {
		t.Fatal("request was duplicated", err)
	}
	duplicate, err := s.CreateReloginBatch(ctx, ReloginBatch{RequestKey: "duplicate", Items: []ReloginBatchItem{{AccountID: 1, State: "queued"}}}, nil)
	if err != nil || duplicate.Items[0].Code != "already_waiting" || duplicate.Items[0].RelatedBatchID != b.ID {
		t.Fatal(duplicate, err)
	}
	if err = s.SettleReloginBatches(ctx); err != nil {
		t.Fatal(err)
	}
	b, _ = s.GetReloginBatch(ctx, b.ID)
	if b.State != "running" {
		t.Fatal("waiting batch incorrectly settled")
	}
	next, ok, err := s.NextReloginBatchItem(ctx)
	if err != nil || !ok || next.AccountID != 2 {
		t.Fatal("waiting blocked unrelated account", err)
	}
	next.State = "failed"
	if err = s.SaveReloginBatchItem(ctx, next); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	item := old.Items[0]
	item.State = "failed"
	if err = s.SaveReloginBatchItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err = s.AdvanceWaitingReloginItems(ctx); err != nil {
		t.Fatal(err)
	}
	next, ok, err = s.NextReloginBatchItem(ctx)
	if err != nil || !ok || next.AccountID != 1 || next.State != "queued" {
		t.Fatal("waiting did not resume after restart", err, next)
	}
}

func TestReloginBatchWaitingControlsAndSuccess(t *testing.T) {
	for _, action := range []string{"pause", "cancel", "success"} {
		t.Run(action, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			old, err := s.CreateReloginBatch(ctx, ReloginBatch{RequestKey: "old", Items: []ReloginBatchItem{{AccountID: 1, State: "review"}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			b, err := s.CreateReloginBatch(ctx, ReloginBatch{RequestKey: "new", Items: []ReloginBatchItem{{AccountID: 1, State: "queued"}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if action != "success" {
				if err = s.ControlReloginBatch(ctx, b.ID, action, ""); err != nil {
					t.Fatal(err)
				}
			}
			i := old.Items[0]
			i.State = "failed"
			if action == "success" {
				i.State = "success"
			}
			if err = s.SaveReloginBatchItem(ctx, i); err != nil {
				t.Fatal(err)
			}
			if err = s.AdvanceWaitingReloginItems(ctx); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := s.NextReloginBatchItem(ctx); err != nil || ok {
				t.Fatal("unexpected repeat login", err)
			}
			b, err = s.GetReloginBatch(ctx, b.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"pause": "waiting", "cancel": "canceled", "success": "blocked"}[action]
			if b.Items[0].State != want {
				t.Fatal(b.Items[0].State, want)
			}
			if action == "pause" {
				if err = s.SettleReloginBatches(ctx); err != nil {
					t.Fatal(err)
				}
				if err = s.ControlReloginBatch(ctx, b.ID, "resume", ""); err != nil {
					t.Fatal(err)
				}
				if err = s.AdvanceWaitingReloginItems(ctx); err != nil {
					t.Fatal(err)
				}
				b, _ = s.GetReloginBatch(ctx, b.ID)
				if b.Counts["queued"] != 1 {
					t.Fatal("resume lost waiting item")
				}
			}
		})
	}
}

func TestReloginBatchConcurrentAdmissionKeepsSingleWaiter(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	_, err := s.CreateReloginBatch(ctx, ReloginBatch{RequestKey: "old", Items: []ReloginBatchItem{{AccountID: 1, State: "review"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		b   ReloginBatch
		err error
	}
	results := make(chan result, 8)
	for n := 0; n < 8; n++ {
		go func(n int) {
			b, err := s.CreateReloginBatch(ctx, ReloginBatch{RequestKey: fmt.Sprintf("batch-%d", n), Items: []ReloginBatchItem{{AccountID: 1, State: "queued"}, {AccountID: int64(n + 2), State: "queued"}}}, nil)
			results <- result{b, err}
		}(n)
	}
	waiting, blocked, queued := 0, 0, 0
	for n := 0; n < 8; n++ {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		waiting += r.b.Counts["waiting"]
		blocked += r.b.Counts["blocked"]
		queued += r.b.Counts["queued"]
	}
	if waiting != 1 || blocked != 7 || queued != 8 {
		t.Fatal(waiting, blocked, queued)
	}
}

func TestReloginBatch111AccountsWithFourOldReviews(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	oldInput := ReloginBatch{RequestKey: "old-four"}
	for n := int64(1); n <= 4; n++ {
		oldInput.Items = append(oldInput.Items, ReloginBatchItem{AccountID: n, State: "review"})
	}
	old, err := s.CreateReloginBatch(ctx, oldInput, nil)
	if err != nil {
		t.Fatal(err)
	}
	input := ReloginBatch{RequestKey: "all-111"}
	for n := int64(1); n <= 111; n++ {
		input.Items = append(input.Items, ReloginBatchItem{AccountID: n, State: "queued"})
	}
	b, err := s.CreateReloginBatch(ctx, input, nil)
	if err != nil || len(b.Items) != 111 || b.Counts["queued"] != 107 || b.Counts["waiting"] != 4 {
		t.Fatal("mixed batch rejected", b.Counts, err)
	}
	for _, item := range old.Items {
		item.State = "failed"
		if err = s.SaveReloginBatchItem(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.AdvanceWaitingReloginItems(ctx); err != nil {
		t.Fatal(err)
	}
	b, err = s.GetReloginBatch(ctx, b.ID)
	if err != nil || b.Counts["queued"] != 111 || b.Counts["waiting"] != 0 {
		t.Fatal("batch failed to continue", b.Counts, err)
	}
}
