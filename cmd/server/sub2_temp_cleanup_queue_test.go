package main

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func newTempCleanupFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	f := newMonitorFixture(t)
	f.service.autoRecovery.Store(true)
	f.schedule, f.detailStatus, f.detailError = true, "active", ""
	f.tempUntil, f.tempReason = time.Now().Add(10*time.Minute).UTC().Format(time.RFC3339), "fixture cooldown"
	return f
}

func TestSub2TempUnschedulableMonitorWithoutRecoveryHistory(t *testing.T) {
	f := newTempCleanupFixture(t)
	f.service.scanSub2Accounts()
	if f.testCalls != 0 || len(f.service.tempCleanup.pending) != 1 {
		t.Fatalf("scan ran probe or missed candidate: probes=%d queue=%d", f.testCalls, len(f.service.tempCleanup.pending))
	}
	next := 4
	if !f.service.processNextWork(&next) || next != 0 || f.testCalls != 1 || f.clearCalls != 1 || f.tempUntil != nil {
		t.Fatalf("cleanup did not use scheduler: next=%d probes=%d clears=%d", next, f.testCalls, f.clearCalls)
	}
	f.service.scanSub2Accounts()
	if f.service.processNextTempCleanup() || f.loginCalls != 0 || f.applyCalls != 0 {
		t.Fatal("healthy account was requeued or credentials were rewritten")
	}
	var tasks int
	if err := f.db.QueryRow(`SELECT count(*) FROM account_recovery_tasks`).Scan(&tasks); err != nil || tasks != 0 {
		t.Fatalf("cleanup fabricated recovery history: tasks=%d err=%v", tasks, err)
	}
}

func TestSub2TempUnschedulableMonitorGuards(t *testing.T) {
	for _, change := range []string{"manual_pause", "disabled", "no_temp", "expired_temp", "invalid_temp", "binding", "linked_marker", "unacknowledged", "workspace", "credential", "free", "discarded", "off_on", "busy"} {
		t.Run(change, func(t *testing.T) {
			f := newTempCleanupFixture(t)
			f.service.scanSub2Accounts()
			switch change {
			case "manual_pause":
				f.schedule = false
			case "disabled":
				f.detailStatus = "disabled"
			case "no_temp":
				f.tempUntil = nil
			case "expired_temp":
				f.tempUntil = time.Now().Add(-time.Minute).Format(time.RFC3339)
			case "invalid_temp":
				f.tempUntil = "invalid"
			case "binding":
				if _, err := f.db.Exec(`UPDATE sub2_imports SET operation_id='replaced'`); err != nil {
					t.Fatal(err)
				}
			case "linked_marker":
				if _, err := f.db.Exec(`UPDATE sub2_imports SET linked_remote_operation='replacement'`); err != nil {
					t.Fatal(err)
				}
			case "unacknowledged":
				if _, err := f.db.Exec(`UPDATE sub2_imports SET create_acknowledged=0`); err != nil {
					t.Fatal(err)
				}
			case "workspace":
				f.detailWorkspace = "another-workspace"
			case "credential":
				if err := f.store.UpdateOAuthResultByID(context.Background(), f.account.ID, store.Result{AccessToken: "newer", RefreshToken: "newer", ChatGPTAccountID: "workspace", PlanType: "plus"}); err != nil {
					t.Fatal(err)
				}
			case "free":
				if _, err := f.db.Exec(`UPDATE accounts SET sub2_policy='free_local'`); err != nil {
					t.Fatal(err)
				}
			case "discarded":
				if _, err := f.db.Exec(`UPDATE accounts SET sub2_policy='discarded',status='discarded'`); err != nil {
					t.Fatal(err)
				}
			case "off_on":
				for _, enabled := range []bool{false, true} {
					if err := f.service.saveRecoverySetting(context.Background(), enabled); err != nil {
						t.Fatal(err)
					}
				}
			case "busy":
				lease, err := f.store.AcquireAccountRecovery(context.Background(), f.account.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
			}
			if !f.service.processNextTempCleanup() || f.testCalls != 0 || f.clearCalls != 0 || f.loginCalls != 0 {
				t.Fatalf("guard failed: probes=%d clears=%d logins=%d", f.testCalls, f.clearCalls, f.loginCalls)
			}
		})
	}
}

func TestSub2TempUnschedulableMonitorProbeChanges(t *testing.T) {
	for _, failed := range []bool{false, true} {
		for _, change := range []string{"none", "pause", "binding", "credential", "scope", "off_on", "new_cooldown", "model_mapping"} {
			name := change
			if failed {
				name += "_401"
			}
			t.Run(name, func(t *testing.T) {
				f := newTempCleanupFixture(t)
				if failed {
					f.probeBody = "data: {\"type\":\"error\",\"status\":401,\"code\":\"token_revoked\"}\n\n"
				}
				f.service.scanSub2Accounts()
				transport := f.service.sub2.client.Transport
				f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
					resp, err := transport.RoundTrip(r)
					if r.URL.Path == "/admin/accounts/901/probe" {
						f.mu.Lock()
						if failed {
							f.detailStatus, f.detailError = "error", "401"
						}
						switch change {
						case "pause":
							f.schedule = false
						case "new_cooldown":
							f.tempUntil = time.Now().Add(time.Hour).Format(time.RFC3339)
						case "model_mapping":
							f.modelMapping = map[string]any{store.AccountCheckModel: "another-model"}
						}
						f.mu.Unlock()
						switch change {
						case "binding":
							if _, err := f.db.Exec(`UPDATE sub2_imports SET operation_id='replaced'`); err != nil {
								t.Error(err)
							}
						case "credential":
							// Model a different process committing a newer version; the
							// normal local login API correctly refuses this held lease.
							if _, err := f.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at) VALUES(?,'success',1)`, f.account.ID); err != nil {
								t.Error(err)
							}
						case "scope":
							if err := f.store.SetInspectionScope(context.Background(), "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
								t.Error(err)
							}
						case "off_on":
							for _, enabled := range []bool{false, true} {
								if err := f.service.saveRecoverySetting(context.Background(), enabled); err != nil {
									t.Error(err)
								}
							}
						}
					}
					return resp, err
				})
				f.service.processNextTempCleanup()
				var checks int
				if err := f.db.QueryRow(`SELECT count(*) FROM account_checks`).Scan(&checks); err != nil {
					t.Fatal(err)
				}
				wantChecks, wantClears := 0, 0
				if failed && (change == "none" || change == "new_cooldown") {
					wantChecks = 1
				}
				if !failed && change == "none" {
					wantClears = 1
				}
				if checks != wantChecks || f.clearCalls != wantClears || f.loginCalls != 0 || f.applyCalls != 0 {
					t.Fatalf("stale result authorized work: checks=%d/%d clear=%d/%d login=%d apply=%d", checks, wantChecks, f.clearCalls, wantClears, f.loginCalls, f.applyCalls)
				}
			})
		}
	}
}

func TestSub2TempUnschedulableRetryAfterAcrossScans(t *testing.T) {
	f := newTempCleanupFixture(t)
	f.probeStatus = http.StatusTooManyRequests
	transport := f.service.sub2.client.Transport
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r)
		if err == nil && r.URL.Path == "/admin/accounts/901/probe" {
			resp.Header.Set("Retry-After", "7200")
		}
		return resp, err
	})
	f.service.scanSub2Accounts()
	start := time.Now()
	f.service.processNextTempCleanup()
	q := &f.service.tempCleanup
	key := tempCleanupKey{"fixture", f.account.ID}
	retry := q.retry[key]
	if retry.failures != 1 || retry.nextEligibleAt.Before(start.Add(2*time.Hour)) || len(q.active) != 0 {
		t.Fatalf("retry was not retained: %+v", retry)
	}
	for i := 0; i < 3; i++ {
		f.service.scanSub2Accounts()
	}
	if len(q.pending) != 0 || f.testCalls != 1 || q.retry[key].nextEligibleAt != retry.nextEligibleAt {
		t.Fatal("scan bypassed Retry-After")
	}
	// Advancing the deadline must retain the prior failure count.
	retry.nextEligibleAt = time.Now().Add(-time.Second)
	q.retry[key] = retry
	f.service.scanSub2Accounts()
	f.service.processNextTempCleanup()
	if q.retry[key].failures != 2 {
		t.Fatal("deadline expiry reset failure count")
	}
	// An incomplete remote scan cannot forget a live local binding's deadline.
	f.service.pruneTempCleanupRetries(map[int64]store.Account{f.account.ID: f.account}, map[int64]store.Sub2Import{f.account.ID: retry.candidate.binding})
	if q.retry[key].failures != 2 {
		t.Fatal("live binding lost retry state")
	}
}

func TestSub2TempUnschedulableQueueFairnessAndDedup(t *testing.T) {
	f := newTempCleanupFixture(t)
	status := sub2AccountStatus{Imported: true, Exists: true, Status: "active", Schedulable: &f.schedule, TempUnschedulableUntil: f.tempUntil}
	statuses := make(map[int64]sub2AccountStatus)
	for id := int64(1); id <= 150; id++ {
		c := tempCleanupCandidate{binding: store.Sub2Import{ID: id, AccountID: id, DestinationKey: "fixture", OperationID: "op", State: "imported"}, version: 1}
		copy := status
		copy.tempCandidate = &c
		statuses[id] = copy
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); f.service.enqueueTempCleanups(statuses, 0, 1) }()
	}
	wg.Wait()
	q := &f.service.tempCleanup
	if len(q.pending) != 100 || len(q.active) != 100 {
		t.Fatal("capacity/dedup failed")
	}
	// First hundred failures wait outside FIFO, leaving room for the tail.
	q.mu.Lock()
	for _, c := range q.pending {
		r := q.retry[c.key()]
		r.nextEligibleAt = time.Now().Add(time.Hour)
		q.retry[c.key()] = r
		delete(q.active, c.key())
	}
	q.pending = nil
	q.mu.Unlock()
	queued, _ := f.service.enqueueTempCleanups(statuses, 0, 2)
	if queued != 50 || q.pending[0].binding.AccountID != 101 {
		t.Fatalf("tail starved: accepted=%d", queued)
	}
}

func TestSub2TempUnschedulableStopCancelsProbe(t *testing.T) {
	f := newTempCleanupFixture(t)
	f.service.scanSub2Accounts()
	started := make(chan struct{})
	transport := f.service.sub2.client.Transport
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/admin/accounts/901/probe" {
			return transport.RoundTrip(r)
		}
		close(started)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	done := make(chan struct{})
	go func() { f.service.processNextTempCleanup(); close(done) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not start")
	}
	f.service.Stop()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("probe ignored cancellation")
	}
	if f.clearCalls != 0 || len(f.service.tempCleanup.active) != 0 {
		t.Fatal("canceled work wrote or retained lease")
	}
}

func TestSub2TempUnschedulableCheckQueueFailure(t *testing.T) {
	for _, storageFailure := range []bool{false, true} {
		name := "checker_unconfigured"
		if storageFailure {
			name = "storage_write_failure"
		}
		t.Run(name, func(t *testing.T) {
			f := newTempCleanupFixture(t)
			f.probeBody = "data: {\"type\":\"error\",\"status\":401,\"code\":\"token_revoked\"}\n\n"
			f.service.scanSub2Accounts()
			if storageFailure {
				if _, err := f.db.Exec(`CREATE TRIGGER temp_check_write_fail BEFORE INSERT ON account_check_batches BEGIN SELECT RAISE(ABORT,'fixture write failed'); END`); err != nil {
					t.Fatal(err)
				}
			} else {
				f.service.checker = nil
			}
			f.service.processNextTempCleanup()
			var checks int
			if err := f.db.QueryRow(`SELECT count(*) FROM account_checks`).Scan(&checks); err != nil {
				t.Fatal(err)
			}
			if f.service.paused.Load() != storageFailure || checks != 0 || f.clearCalls != 0 {
				t.Fatalf("wrong failure boundary: paused=%v checks=%d clears=%d", f.service.paused.Load(), checks, f.clearCalls)
			}
		})
	}
}

func TestSub2TempUnschedulableMonitorAndRecheckShareLease(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	f.tempUntil, f.tempReason = time.Now().Add(time.Hour).Format(time.RFC3339), "fixture cooldown"
	forceDueRecheck(t, f)
	f.service.scanSub2Accounts()
	started, release := make(chan struct{}), make(chan struct{})
	transport := f.service.sub2.client.Transport
	var once sync.Once
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/admin/accounts/901/probe" {
			once.Do(func() { close(started); <-release })
		}
		return transport.RoundTrip(r)
	})
	done := make(chan struct{})
	go func() { f.service.processNextTempCleanup(); close(done) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("probe did not start")
	}
	// The second entry must defer on the same lease; scanning cannot add a
	// second in-flight candidate while the first probe is still running.
	f.service.processNextRecheck()
	f.service.scanSub2Accounts()
	q := &f.service.tempCleanup
	q.mu.Lock()
	queued, active := len(q.pending), len(q.active)
	q.mu.Unlock()
	close(release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cleanup did not finish")
	}
	if queued != 0 || active != 1 || f.clearCalls != 1 {
		t.Fatalf("duplicate work: queue=%d active=%d clear=%d", queued, active, f.clearCalls)
	}
	forceDueRecheck(t, f)
	f.service.processNextRecheck()
	if f.clearCalls != 1 || f.loginCalls != 1 || f.applyCalls != 1 || currentRecheck(t, f).Round != 2 {
		t.Fatal("follow-up repeated mutation or failed to resume")
	}
}

func TestSub2TempUnschedulableRestartRediscovers(t *testing.T) {
	f := newTempCleanupFixture(t)
	f.service.scanSub2Accounts()
	f.service.Stop()
	restarted := newSub2RecoveryService(f.store, nil, f.service.sub2)
	t.Cleanup(restarted.Stop)
	restarted.autoRecovery.Store(true)
	if len(restarted.tempCleanup.pending) != 0 {
		t.Fatal("restart retained stale queue")
	}
	restarted.scanSub2Accounts()
	if !restarted.processNextTempCleanup() || f.testCalls != 1 || f.clearCalls != 1 || f.loginCalls != 0 || f.applyCalls != 0 {
		t.Fatal("restart did not rediscover and revalidate")
	}
}
