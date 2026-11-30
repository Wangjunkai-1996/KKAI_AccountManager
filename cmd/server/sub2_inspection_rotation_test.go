package main

import (
	"fmt"
	"testing"
)

// A due inspection must get the fourth turn even while ordinary recovery has
// a backlog. The other three fixtures settle locally using terminal accounts.
func TestInspectionRotationWithRecoveryBacklog(t *testing.T) {
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	pilotInspection(t, f)
	insert := func(query string, args ...any) int64 {
		t.Helper()
		res, err := f.db.Exec(query, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for i := 0; i < 3; i++ {
		id := insert(`INSERT INTO accounts(email,password_cipher,status,sub2_policy,created_at,updated_at)
		  VALUES(?,X'','discarded','discarded',1,1)`, fmt.Sprintf("inspection-rotation-%d@example.test", i))
		insert(`INSERT INTO account_recovery_tasks(account_id,sub2_account_id,destination_key,state,created_at,updated_at)
		  VALUES(?,?,'fixture','queued',1,1)`, id, id)
		if i == 0 {
			insert(`INSERT INTO account_credential_repairs(account_id,state,next_retry_at,updated_at) VALUES(?,'queued',1,1)`, id)
			parent := insert(`INSERT INTO account_recovery_tasks(account_id,sub2_account_id,destination_key,state,created_at,updated_at)
			  VALUES(?,?,'fixture','completed',1,1)`, id, id)
			insert(`INSERT INTO account_recovery_rechecks(task_id,state,next_check_at,completed_at,updated_at) VALUES(?,'pending',1,1,1)`, parent)
		}
	}
	next := 0
	for turn, want := range []int{1, 2, 3, 0} {
		if !f.service.processNextWork(&next) || next != want {
			t.Fatalf("turn %d next=%d want=%d", turn+1, next, want)
		}
	}
	var queued int
	if err := f.db.QueryRow("SELECT count(*) FROM account_recovery_tasks WHERE state='queued'").Scan(&queued); err != nil || queued != 2 {
		t.Fatalf("ordinary backlog=%d err=%v", queued, err)
	}
	var review string
	if err := f.db.QueryRow("SELECT task_state FROM sub2_inspection_findings WHERE current=1").Scan(&review); err != nil || review != "retry_wait" {
		t.Fatalf("inspection after fourth turn=%q err=%v", review, err)
	}
}
