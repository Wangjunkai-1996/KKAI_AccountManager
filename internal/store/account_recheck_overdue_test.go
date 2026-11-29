package store

import (
	"context"
	"testing"
	"time"
)

func TestRecheckOverdueSeconds(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	now := time.Unix(2_000, 0)
	assertWait := func(destination string, want int64) {
		t.Helper()
		got, err := s.RecheckOverdueSeconds(ctx, now, destination)
		if err != nil || got != want {
			t.Fatalf("%s: delay=%d want=%d err=%v", destination, got, want, err)
		}
	}
	add := func(account int64, destination string, due time.Time) {
		t.Helper()
		task, err := s.db.Exec(`INSERT INTO account_recovery_tasks(account_id,sub2_account_id,destination_key,state,created_at,updated_at)
			VALUES(?,?,?,'completed',1,1)`, account, account+100, destination)
		if err != nil {
			t.Fatal(err)
		}
		id, err := task.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`INSERT INTO account_recovery_rechecks(task_id,state,next_check_at,completed_at,updated_at)
			VALUES(?,'pending',?,1,1)`, id, due.UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}

	assertWait("alpha", 0)
	first := checkTestAccount(t, s, "oldest-recheck")
	add(first, "alpha", now.Add(time.Minute))
	add(first, "beta", now.Add(-2*time.Minute))
	assertWait("alpha", 0)
	assertWait("beta", 120)

	add(first, "alpha", now.Add(-8*time.Second-500*time.Millisecond))
	second := checkTestAccount(t, s, "second-recheck")
	add(second, "alpha", now.Add(-4*time.Second))
	assertWait("alpha", 8)
	add(first, "alpha", now.Add(time.Hour))
	assertWait("alpha", 4)
	assertWait("beta", 120)

	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.RecheckOverdueSeconds(stopped, now, "alpha"); err == nil {
		t.Fatal("canceled query reported a queue measurement")
	}
}
