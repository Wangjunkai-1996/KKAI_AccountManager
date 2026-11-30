package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func queuedInspectionConfirmation(t *testing.T) (*recoveryFixture, store.PlanConfirmationWork) {
	t.Helper()
	f := newMonitorFixture(t)
	seedPendingInspection(t, f)
	if err := f.store.SetInspectionScope(t.Context(), "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	if !f.service.processNextInspection() {
		t.Fatal("not queued")
	}
	w, err := f.store.ClaimPlanConfirmationWithInspectionGate(t.Context(), true, true)
	if err != nil || w == nil {
		t.Fatalf("claim: %+v %v", w, err)
	}
	return f, *w
}

func TestInspectionConfirmationExecutionGate(t *testing.T) {
	for _, mode := range []string{"observe", "unverified", "storage", "startup", "disabled", "begin_committed"} {
		for _, proxyFails := range []bool{false, true} {
			if proxyFails && mode == "begin_committed" {
				continue
			}
			t.Run(fmt.Sprintf("%s/proxy_failure=%v", mode, proxyFails), func(t *testing.T) {
				f, work := queuedInspectionConfirmation(t)
				s := newPlanConfirmationService(f.store, f.service)
				defer s.Stop()
				f.service.checkLoginProxy = func(context.Context, string) (login.ProxyCheckResult, error) {
					var err error
					switch mode {
					case "observe":
						err = f.store.SetInspectionScope(t.Context(), "fixture", store.InspectionScope{Mode: "observe"})
					case "unverified":
						_, err = f.db.Exec(`UPDATE sub2_inspection_findings SET state='unverified',reason='identity_conflict' WHERE current=1`)
					case "storage":
						f.service.setInspectionStorageHealthy(false)
					case "startup":
						f.service.inspectionStoreReady.Store(false)
					case "disabled":
						err = f.store.SetAutoRecoveryEnabled(t.Context(), false)
					}
					if err != nil {
						t.Fatal(err)
					}
					if proxyFails {
						return login.ProxyCheckResult{Mode: "direct"}, errors.New("fixture proxy unavailable")
					}
					return login.ProxyCheckResult{Reachable: true, Mode: "direct"}, nil
				}
				original := f.service.loginWithProxies
				if mode == "begin_committed" {
					f.service.loginWithProxies = func(ctx context.Context, email, password, totp, proxy, workspace string) (*login.LoginResult, error) {
						f.service.setInspectionStorageHealthy(false)
						return original(ctx, email, password, totp, proxy, workspace)
					}
				}
				s.execute(work)
				b, err := f.store.GetPlanConfirmation(t.Context(), work.BatchID)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "begin_committed" {
					if f.loginCalls != 1 || b.Items[0].State != store.PlanCompleted {
						t.Fatalf("lost started result: %+v calls=%d", b, f.loginCalls)
					}
					return
				}
				if f.loginCalls != 0 || b.Items[0].State != store.PlanRetryWait || b.Items[0].RetryCount != 0 || b.Items[0].AttemptID != 0 || s.paused.Load() {
					t.Fatalf("gate: %+v calls=%d paused=%v", b, f.loginCalls, s.paused.Load())
				}
				if err = f.store.SetInspectionScope(t.Context(), "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
					t.Fatal(err)
				}
				if err = f.store.SetAutoRecoveryEnabled(t.Context(), true); err != nil {
					t.Fatal(err)
				}
				if _, err = f.db.Exec(`UPDATE sub2_inspection_findings SET state='pending' WHERE current=1`); err != nil {
					t.Fatal(err)
				}
				f.service.setInspectionStorageHealthy(true)
				f.service.checkLoginProxy = func(context.Context, string) (login.ProxyCheckResult, error) {
					return login.ProxyCheckResult{Reachable: true, Mode: "direct"}, nil
				}
				next, err := f.store.ClaimPlanConfirmationWithInspectionGate(t.Context(), true, f.service.inspectionDispatchAllowed())
				if err != nil || next == nil || next.ID != work.ID {
					t.Fatalf("resume: %+v %v", next, err)
				}
				s.execute(*next)
				if f.loginCalls != 1 {
					t.Fatalf("login calls=%d", f.loginCalls)
				}
				if again, err := f.store.ClaimPlanConfirmation(t.Context(), true); err != nil || again != nil {
					t.Fatalf("duplicate: %+v %v", again, err)
				}
			})
		}
	}
}

func TestInspectionDispositionLatestUnknown(t *testing.T) {
	f, work := queuedInspectionConfirmation(t)
	if _, err := f.db.Exec(`UPDATE sub2_inspection_findings SET state='unverified',reason='identity_conflict',task_reason='purpose_confirmation_pending' WHERE current=1`); err != nil {
		t.Fatal(err)
	}
	for _, unknown := range []bool{false, true} {
		if unknown {
			if _, err := f.db.Exec(`UPDATE sub2_inspection_findings SET operation_state='unknown' WHERE current=1`); err != nil {
				t.Fatal(err)
			}
		}
		response := inspectionAPIRequest(t, f.service, http.MethodGet, "inspection", "", 200)
		row := response["rows"].([]any)[0].(map[string]any)
		want := "unverified"
		if unknown {
			want = "write_unknown"
		}
		if row["state"] != want || row["confirmation_batch_id"] != work.BatchID || (!unknown && row["reason"] != "identity_conflict") {
			t.Fatalf("row=%+v", row)
		}
		counts := f.service.inspectionSummary().Counts
		if counts == nil || counts.Errors != 1 || counts.Unverified != 1 || counts.Classified != 0 || counts.Blocked != map[bool]int{false: 0, true: 1}[unknown] {
			t.Fatalf("counts=%+v", counts)
		}
	}
}

func TestInspectionConfirmationResumeAPI(t *testing.T) {
	f, work := queuedInspectionConfirmation(t)
	ctx := t.Context()
	if err := f.store.SettlePlanConfirmation(ctx, work, store.PlanCanceled, "stopped", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE sub2_inspection_findings SET task_state='requires_action',task_reason='stopped' WHERE current=1`); err != nil {
		t.Fatal(err)
	}
	s := newPlanConfirmationService(f.store, f.service)
	defer s.Stop()
	auth := testAdmin(t)
	ticket, err := auth.ticket("session", time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(confirmationPath+"/", s.handleAction)
	api := confirmationFixture{store: f.store, handler: auth.wrap(mux), auth: auth, session: &http.Cookie{Name: auth.cookieName, Value: ticket}}
	base := confirmationPath + "/" + work.BatchID
	got := api.call(t, "GET", base, "", 200)
	var response struct {
		Batch store.PlanConfirmationBatch `json:"batch"`
	}
	if err = json.Unmarshal(got.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	r := response.Batch.InspectionResume
	if r == nil || !r.Eligible || r.ItemID != work.ID {
		t.Fatalf("metadata=%s", got.Body.String())
	}
	body, _ := json.Marshal(map[string]any{"destination": r.Destination, "finding_id": r.FindingID, "generation": r.Generation, "item_id": r.ItemID, "source_version": r.SourceVersion, "expected_updated_at": r.ExpectedUpdatedAt})
	for _, bad := range []string{"{}", `{"destination":null}`, string(body) + " {}", string(body[:len(body)-1]) + `,"item_id":1}`, string(body[:len(body)-1]) + `,"eligible":true}`} {
		api.call(t, "POST", base+"/resume-inspection", bad, 400)
	}
	api.call(t, "GET", base+"/resume-inspection", "", 405)
	api.call(t, "POST", base+"/resume-inspection?force=1", string(body), 400)
	unauth := api
	unauth.session = &http.Cookie{Name: auth.cookieName, Value: "invalid"}
	unauth.call(t, "POST", base+"/resume-inspection", string(body), 401)
	foreign := httptest.NewRequest("POST", auth.config.Origin+base+"/resume-inspection", strings.NewReader(string(body)))
	foreign.Header.Set("Content-Type", "application/json")
	foreign.Header.Set("Origin", "https://foreign.example.test")
	foreign.AddCookie(api.session)
	denied := httptest.NewRecorder()
	api.handler.ServeHTTP(denied, foreign)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("foreign origin status=%d", denied.Code)
	}
	unchanged, err := f.store.GetPlanConfirmation(ctx, work.BatchID)
	if err != nil || unchanged.State != "completed" || unchanged.Items[0].State != store.PlanCanceled {
		t.Fatalf("invalid requests changed receipt: %+v %v", unchanged, err)
	}
	wrongDestination := strings.Replace(string(body), `"fixture"`, `"other"`, 1)
	api.call(t, "POST", base+"/resume-inspection", wrongDestination, 409)
	if _, err = f.db.Exec(`CREATE TRIGGER api_resume_fail BEFORE UPDATE OF task_state ON sub2_inspection_findings WHEN NEW.task_state='retry_wait' BEGIN SELECT RAISE(FAIL,'fixture rollback'); END`); err != nil {
		t.Fatal(err)
	}
	api.call(t, "POST", base+"/resume-inspection", string(body), 503)
	if _, err = f.db.Exec(`DROP TRIGGER api_resume_fail`); err != nil {
		t.Fatal(err)
	}
	unchanged, err = f.store.GetPlanConfirmation(ctx, work.BatchID)
	if err != nil || unchanged.State != "completed" || unchanged.Items[0].State != store.PlanCanceled {
		t.Fatalf("partial resume: %+v %v", unchanged, err)
	}
	if err = f.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "observe"}); err != nil {
		t.Fatal(err)
	}
	api.call(t, "POST", base+"/resume-inspection", string(body), 200)
	api.call(t, "POST", base+"/resume-inspection", string(body), 409)
	if f.loginCalls != 0 {
		t.Fatal("resume started OAuth")
	}
	api.call(t, "POST", base+"/stop", "{}", 200)
	api.call(t, "POST", base+"/resume-inspection", string(body), 409)
}

func TestInspectionConfirmationResumePageTimeout(t *testing.T) {
	for _, previous := range []int{1, 2} {
		t.Run(fmt.Sprint(previous), func(t *testing.T) {
			f, work := queuedInspectionConfirmation(t)
			ctx := t.Context()
			// A legacy retryable unexpected_auth_page can be recovered even
			// when the canceled item's old classification has been overwritten.
			for range previous {
				if _, err := f.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at,finished_at,stage,error_code,retryable,plan_confirmation_item_id)
 VALUES(?,'failed',1,2,'browser',?,1,?)`, f.account.ID, login.LoginErrorUnexpectedPage, work.ID); err != nil {
					t.Fatal(err)
				}
			}
			f.service.checkLoginProxy = func(context.Context, string) (login.ProxyCheckResult, error) {
				return login.ProxyCheckResult{Reachable: true, Mode: "direct"}, nil
			}
			f.service.loginWithProxies = func(context.Context, string, string, string, string, string) (*login.LoginResult, error) {
				return nil, errors.Join(context.DeadlineExceeded, login.ErrUnexpectedAuthPage, login.ErrAuthPageTimeout)
			}
			s := newPlanConfirmationService(f.store, f.service)
			defer s.Stop()
			s.execute(work)
			b, err := f.store.GetPlanConfirmation(ctx, work.BatchID)
			if err != nil || b.Items[0].State != store.PlanRetryWait || b.Items[0].ReasonCode == nil || *b.Items[0].ReasonCode != "auth_page_timeout" {
				t.Fatalf("execution lost timeout classification: %+v %v", b, err)
			}
			var historyCode string
			if err = f.db.QueryRow(`SELECT error_code FROM login_attempts WHERE id=?`, b.Items[0].AttemptID).Scan(&historyCode); err != nil || historyCode != "auth_page_timeout" {
				t.Fatalf("persisted timeout code=%q err=%v", historyCode, err)
			}
			if _, err = f.db.Exec(`UPDATE plan_confirmation_items SET next_retry_at=1 WHERE id=?`, work.ID); err != nil {
				t.Fatal(err)
			}
			claimed, err := f.store.ClaimPlanConfirmation(ctx, true)
			if err != nil || claimed == nil {
				t.Fatalf("claim: %+v %v", claimed, err)
			}
			if err = f.store.SettlePlanConfirmation(ctx, *claimed, store.PlanCanceled, "stopped", nil); err != nil {
				t.Fatal(err)
			}
			r, err := f.store.InspectionConfirmationResume(ctx, work.BatchID, "fixture", recoveryAuthPageTimeoutMaxFailures, inspectionResumeFailurePolicy)
			if err != nil || r == nil || r.Eligible != (previous == 1) || previous == 2 && r.BlockReason != "auth_page_timeout_exhausted" {
				t.Fatalf("resume eligibility: %+v %v", r, err)
			}
		})
	}
}

func TestInspectionConfirmationProxyDeadlineDefers(t *testing.T) {
	f, work := queuedInspectionConfirmation(t)
	s := newPlanConfirmationService(f.store, f.service)
	defer s.Stop()
	previous := *loginTimeout
	*loginTimeout = 20 * time.Millisecond
	t.Cleanup(func() { *loginTimeout = previous })
	f.service.checkLoginProxy = func(ctx context.Context, _ string) (login.ProxyCheckResult, error) {
		if err := f.store.SetInspectionScope(t.Context(), "fixture", store.InspectionScope{Mode: "observe"}); err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
		return login.ProxyCheckResult{Mode: "direct"}, ctx.Err()
	}
	s.execute(work)
	b, err := f.store.GetPlanConfirmation(t.Context(), work.BatchID)
	if err != nil || b.Items[0].State != store.PlanRetryWait || b.Items[0].RetryCount != 0 || s.paused.Load() || f.loginCalls != 0 {
		t.Fatalf("network deadline treated as storage failure: %+v %v paused=%v", b, err, s.paused.Load())
	}
}

func TestInspectionConfirmationStartupHandoff(t *testing.T) {
	f, _ := preparedPaidInspection(t, true)
	f.service.inspectionStoreReady.Store(false)
	if f.service.processNextInspection() {
		t.Fatal("unconfirmed instance handed off old paid result")
	}
	if task, found, err := f.store.GetActiveAccountRecoveryTaskForDestination(t.Context(), f.account.ID, "fixture"); err != nil || found {
		t.Fatalf("unexpected handoff: %+v %v", task, err)
	}
	f.service.setInspectionStorageHealthy(true)
	if !f.service.processNextInspection() || f.loginCalls != 1 {
		t.Fatalf("healthy handoff missing or repeated login: %d", f.loginCalls)
	}
}
