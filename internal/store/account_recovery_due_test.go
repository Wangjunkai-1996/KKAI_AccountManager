package store

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestRecoveryDueSelectionFiltersBeforeLimit(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	now := time.Unix(10_000, 0).UTC()
	add := func(account int64, destination, purpose, state, code string, age time.Duration) int64 {
		t.Helper()
		action := "resume"
		var due any = now.Add(-age).UnixMilli()
		if state == RecoveryCompleted {
			action, due = "", nil
		}
		result, err := s.db.ExecContext(ctx, `INSERT INTO account_recovery_tasks
			(account_id,sub2_account_id,destination_key,purpose,state,error_code,retry_action,next_retry_at,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?)`,
			account, 100+account, destination, purpose, state, code, action, due, now.UnixMilli(), now.UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	pending := checkTestAccount(t, s, "due-workspace")
	add(pending, "alpha", "recovery", RecoveryUnknown, "workspace_review_pending", 9*time.Minute)

	completed := checkTestAccount(t, s, "due-completed")
	add(completed, "alpha", "delivery", RecoveryFailed, "", 8*time.Minute)
	add(completed, "alpha", "recovery", RecoveryCompleted, "", 7*time.Minute)

	replaced := checkTestAccount(t, s, "due-replaced")
	add(replaced, "alpha", "delivery", RecoveryFailed, "", 6*time.Minute)
	recovery := add(replaced, "alpha", "recovery", RecoveryFailed, "", 5*time.Minute)

	independent := checkTestAccount(t, s, "due-independent")
	delivery := add(independent, "alpha", "delivery", RecoveryFailed, "", 4*time.Minute)
	add(independent, "beta", "recovery", RecoveryCompleted, "", 3*time.Minute)

	for _, tc := range []struct {
		name        string
		destination string
		enabled     []bool
		limit       int
		want        []int64
	}{
		{"off skips older ineligible rows before limit", "alpha", []bool{false}, 1, []int64{delivery}},
		{"off excludes superseded delivery", "alpha", []bool{false}, 10, []int64{delivery}},
		{"on returns latest eligible intents in due order", "alpha", []bool{true}, 10, []int64{recovery, delivery}},
		{"existing caller includes both intents", "alpha", nil, 10, []int64{recovery, delivery}},
		{"unrelated destination has no due intent", "beta", []bool{false}, 10, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tasks, err := s.ListDueAccountRecoveryTasksForDestination(ctx, now, tc.limit, tc.destination, tc.enabled...)
			if err != nil {
				t.Fatal(err)
			}
			var ids []int64
			for _, task := range tasks {
				ids = append(ids, task.ID)
			}
			if !slices.Equal(ids, tc.want) {
				t.Fatalf("selected task IDs %v, want %v", ids, tc.want)
			}
		})
	}
}
