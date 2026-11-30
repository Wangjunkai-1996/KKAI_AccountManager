package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestInspectionMonitorPersistsChecksBeforeDirectAndDoesNotStarveBusy(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{false: "checks_before_direct", true: "busy_checks_allow_direct"}[busy], func(t *testing.T) {
			ctx := context.Background()
			f := newMonitorFixture(t)
			f.service.autoRecovery.Store(true)
			if _, err := f.service.queueRecoveryChecks(ctx, []int64{f.account.ID}, false); err != nil {
				t.Fatal(err)
			}
			work, err := f.store.ClaimAccountCheck(ctx)
			if err != nil || work == nil {
				t.Fatal(err)
			}
			status := 401
			if _, err = f.store.FinishAccountCheck(ctx, work.Check.ID, store.AccountCheckResult{Outcome: "unauthorized", HTTPStatus: &status}); err != nil {
				t.Fatal(err)
			}
			a, err := f.store.UpsertCredentials(ctx, store.Credentials{Email: "needs-check@example.test", Password: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			at, err := f.store.StartAttempt(ctx, a.Email)
			if err != nil {
				t.Fatal(err)
			}
			err = f.store.FinishAttempt(ctx, at.ID, true, &store.Result{PlanType: "plus", ChatGPTAccountID: "workspace2", AccessToken: "fixture", RefreshToken: "fixture"}, nil)
			at.Release()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.store.LinkSub2Account(ctx, "fixture", a.ID, 902, "linked-check"); err != nil {
				t.Fatal(err)
			}
			if busy {
				b, err := f.service.queueRecoveryChecks(ctx, []int64{f.account.ID}, true)
				if err != nil {
					t.Fatal(err)
				}
				// A different batch owns the global slot, not either candidate.
				if _, err = f.db.Exec("UPDATE account_checks SET account_id=NULL WHERE batch_id=?", b.ID); err != nil {
					t.Fatal(err)
				}
			}
			checkedBeforeDirect := false
			firstCalls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Errorf("unexpected mutation %s", r.Method)
					w.WriteHeader(405)
					return
				}
				if r.URL.Path == "/admin/accounts/901" {
					firstCalls++
					if firstCalls > 1 && !busy {
						var n int
						if err := f.db.QueryRow("SELECT COUNT(*) FROM account_checks WHERE account_id=? AND state='queued'", a.ID).Scan(&n); err != nil {
							t.Error(err)
						}
						checkedBeforeDirect = n == 1
					}
					f.handle(w, r)
					return
				}
				if r.URL.Path == "/admin/accounts/902" {
					writeRecoveryEnvelope(w, map[string]any{"id": 902, "platform": "openai", "type": "oauth", "status": "error", "schedulable": false,
						"credentials": map[string]any{"email": a.Email, "chatgpt_account_id": "workspace2", "plan_type": "plus"}})
					return
				}
				http.NotFound(w, r)
			}))
			defer server.Close()
			f.service.sub2.baseURL = server.URL
			f.service.scanSub2Accounts()
			if _, found, err := f.store.GetActiveAccountRecoveryTaskForDestination(ctx, f.account.ID, "fixture"); err != nil || !found {
				t.Fatalf("direct recovery starved: found=%v err=%v state=%+v", found, err, f.service.monitorState)
			}
			if !busy && !checkedBeforeDirect {
				t.Fatal("slow direct work preceded persistence of selected checks")
			}
			if busy && f.service.monitorState.LastScan.ChecksDeferredBusy != 1 {
				t.Fatal("missing busy defer count")
			}
		})
	}
}
