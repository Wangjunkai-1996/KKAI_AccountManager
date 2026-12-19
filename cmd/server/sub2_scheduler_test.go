package main

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestSub2SchedulerRotatesAndStopsOnStorageFailure(t *testing.T) {
	f := newMonitorFixture(t)
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected HTTP request for a terminal fixture account")
		return nil, errors.New("HTTP disabled")
	})
	execID := func(query string, args ...any) int64 {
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
	account := func(name string) int64 {
		t.Helper()
		return execID(`INSERT INTO accounts(email,password_cipher,status,sub2_policy,created_at,updated_at)
			VALUES(?,X'','deactivated','official_unavailable',1,1)`, name+"@example.test")
	}
	recoveryTask := func(accountID int64, state string) int64 {
		t.Helper()
		return execID(`INSERT INTO account_recovery_tasks(account_id,sub2_account_id,destination_key,state,created_at,updated_at)
			VALUES(?,?,'fixture',?,1,1)`, accountID, accountID, state)
	}
	// The maintenance worker should keep rotating without consuming the
	// recovery backlog owned by the other workers.
	for i := 0; i < 3; i++ {
		recoveryTask(account(fmt.Sprintf("scheduler-recovery-%d", i)), "queued")
	}
	for i := 0; i < 2; i++ {
		id := account(fmt.Sprintf("scheduler-review-%d", i))
		execID(`INSERT INTO account_credential_repairs(account_id,state,next_retry_at,updated_at) VALUES(?,'queued',1,1)`, id)
		parent := recoveryTask(id, "completed")
		execID(`INSERT INTO account_recovery_rechecks(task_id,state,next_check_at,completed_at,updated_at) VALUES(?,'pending',1,1,1)`, parent)
	}
	remaining := func() [3]int {
		t.Helper()
		var n [3]int
		if err := f.db.QueryRow(`SELECT
			(SELECT count(*) FROM account_recovery_tasks WHERE state='queued'),
			(SELECT count(*) FROM account_credential_repairs WHERE state='queued'),
			(SELECT count(*) FROM account_recovery_rechecks WHERE state='pending')`).Scan(&n[0], &n[1], &n[2]); err != nil {
			t.Fatal(err)
		}
		return n
	}
	next := 0
	for turn, want := range [][3]int{{3, 1, 2}, {3, 1, 1}, {3, 0, 1}, {3, 0, 0}} {
		if !f.service.processNextWork(&next) || remaining() != want {
			t.Fatalf("turn %d: remaining %v, want %v", turn+1, remaining(), want)
		}
	}
	// A failed repair claim also fences the dedicated recovery workers.
	id := account("scheduler-failed-claim")
	execID(`INSERT INTO account_credential_repairs(account_id,state,next_retry_at,updated_at) VALUES(?,'queued',1,1)`, id)
	execID(`CREATE TRIGGER scheduler_claim_failure BEFORE UPDATE ON account_credential_repairs
		WHEN NEW.state='checking' BEGIN SELECT RAISE(ABORT,'fixture claim failed'); END`)
	next = 0
	if f.service.processNextWork(&next) || !f.service.paused.Load() || f.service.processNextRecovery() || remaining() != [3]int{3, 1, 0} {
		t.Fatalf("hard error lost its pause: paused=%v remaining=%v", f.service.paused.Load(), remaining())
	}
	if f.loginCalls != 0 || f.testCalls != 0 {
		t.Fatalf("unexpected calls: login=%d probe=%d", f.loginCalls, f.testCalls)
	}
}
