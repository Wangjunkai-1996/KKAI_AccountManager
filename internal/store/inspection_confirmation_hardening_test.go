package store

import (
	"errors"
	"testing"
	"time"
)

func inspectionConfirmationWork(t *testing.T) (*Store, InspectionFinding, PlanConfirmationWork) {
	t.Helper()
	s, f := inspectionPlanFixture(t)
	if _, err := s.CreateInspectionPlanConfirmation(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	w, err := s.ClaimPlanConfirmationWithInspectionGate(t.Context(), true, true)
	if err != nil || w == nil {
		t.Fatalf("claim: %+v %v", w, err)
	}
	return s, f, *w
}

func TestInspectionPlanConfirmationLatestEvidence(t *testing.T) {
	for _, mode := range []string{"observe", "unverified", "disabled", "write_unknown", "identity"} {
		t.Run(mode, func(t *testing.T) {
			s, f, w := inspectionConfirmationWork(t)
			ctx := t.Context()
			var err error
			switch mode {
			case "observe":
				err = s.SetInspectionScope(ctx, f.Destination, InspectionScope{Mode: "observe"})
			case "disabled":
				err = s.SetAutoRecoveryEnabled(ctx, false)
			case "unverified":
				_, err = s.db.Exec(`UPDATE sub2_inspection_findings SET state='unverified',reason='identity_conflict' WHERE id=?`, f.ID)
			case "write_unknown":
				_, err = s.db.Exec(`UPDATE sub2_inspection_findings SET operation_state='unknown' WHERE id=?`, f.ID)
			case "identity":
				_, err = s.db.Exec(`UPDATE sub2_imports SET operation_id='changed' WHERE id=?`, f.Binding.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			lease, err := s.AcquireAccountRecovery(ctx, f.AccountID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()
			_, err = s.BeginPlanConfirmation(ctx, lease, w)
			want := ErrInspectionConfirmationDeferred
			if mode == "identity" {
				want = ErrAccountRecoveryVersionChanged
			}
			if !errors.Is(err, want) {
				t.Fatalf("begin: %v want %v", err, want)
			}
			var attempts int
			if err = s.db.QueryRow(`SELECT COUNT(*) FROM login_attempts WHERE plan_confirmation_item_id=?`, w.ID).Scan(&attempts); err != nil || attempts != 0 {
				t.Fatalf("attempts=%d err=%v", attempts, err)
			}
			if mode == "identity" {
				return
			}
			now := time.Now().Add(-time.Second)
			if err = s.SettlePlanConfirmation(ctx, w, PlanRetryWait, "inspection_confirmation_deferred", &now); err != nil {
				t.Fatal(err)
			}
			if next, err := s.ClaimPlanConfirmation(ctx, true); err != nil || next != nil {
				t.Fatalf("paused claim: %+v %v", next, err)
			}
			if err = s.SetInspectionScope(ctx, f.Destination, InspectionScope{Mode: "auto"}); err != nil {
				t.Fatal(err)
			}
			if err = s.SetAutoRecoveryEnabled(ctx, true); err != nil {
				t.Fatal(err)
			}
			if _, err = s.db.Exec(`UPDATE sub2_inspection_findings SET state='pending',operation_state='' WHERE id=?`, f.ID); err != nil {
				t.Fatal(err)
			}
			if next, err := s.ClaimPlanConfirmationWithInspectionGate(ctx, true, false); err != nil || next != nil {
				t.Fatalf("unhealthy claim: %+v %v", next, err)
			}
			next, err := s.ClaimPlanConfirmationWithInspectionGate(ctx, true, true)
			if err != nil || next == nil || next.ID != w.ID || next.BatchID != w.BatchID || next.RetryCount != 0 {
				t.Fatalf("resumed: %+v %v", next, err)
			}
			if _, err = s.BeginPlanConfirmation(ctx, lease, *next); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInspectionPlanConfirmationRestartBudget(t *testing.T) {
	for _, mode := range []string{"none", "failed", "interrupted"} {
		t.Run(mode, func(t *testing.T) {
			s, f, w := inspectionConfirmationWork(t)
			ctx := t.Context()
			want := 0
			if mode != "none" {
				lease, err := s.AcquireAccountRecovery(ctx, f.AccountID)
				if err != nil {
					t.Fatal(err)
				}
				a, err := s.BeginPlanConfirmation(ctx, lease, w)
				if err != nil {
					t.Fatal(err)
				}
				w.AttemptID = a.ID
				if mode == "failed" {
					next := time.Now().Add(-time.Second)
					err = s.FinishPlanConfirmation(ctx, lease, w, nil, &Failure{Code: "rate_limited", Retryable: true}, PlanRetryWait, "rate_limited", &next)
				} else {
					err = s.RecoverInterrupted(ctx)
					if err == nil {
						err = s.RecoverPlanConfirmations(ctx)
					}
				}
				lease.Release()
				if err != nil {
					t.Fatal(err)
				}
				want = 1
			}
			for n := 0; n < 3; n++ {
				if mode != "none" || n > 0 {
					if _, err := s.db.Exec(`UPDATE plan_confirmation_items SET next_retry_at=1 WHERE id=?`, w.ID); err != nil {
						t.Fatal(err)
					}
					next, err := s.ClaimPlanConfirmation(ctx, true)
					if err != nil || next == nil {
						t.Fatalf("reclaim: %+v %v", next, err)
					}
				}
				if err := s.RecoverPlanConfirmations(ctx); err != nil {
					t.Fatal(err)
				}
				b, err := s.GetPlanConfirmation(ctx, w.BatchID)
				if err != nil || b.Items[0].RetryCount != want || b.Items[0].State != PlanRetryWait {
					t.Fatalf("budget: %+v %v", b, err)
				}
			}
		})
	}
}

func canceledInspection(t *testing.T) (*Store, InspectionFinding, PlanConfirmationWork, InspectionConfirmationResume) {
	t.Helper()
	s, f, w := inspectionConfirmationWork(t)
	if err := s.SettlePlanConfirmation(t.Context(), w, PlanCanceled, "stopped", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sub2_inspection_findings SET task_state='requires_action',task_reason='stopped' WHERE id=?`, f.ID); err != nil {
		t.Fatal(err)
	}
	r, err := s.InspectionConfirmationResume(t.Context(), w.BatchID, f.Destination, 3, inspectionTestFailurePolicy)
	if err != nil || r == nil || !r.Eligible {
		t.Fatalf("resume info: %+v %v", r, err)
	}
	return s, f, w, *r
}

func TestInspectionPlanConfirmationResume(t *testing.T) {
	for _, mode := range []string{"resume", "stop_first", "stop_after", "rollback", "stale", "identity", "unknown", "owner", "interaction"} {
		t.Run(mode, func(t *testing.T) {
			s, f, w, r := canceledInspection(t)
			ctx := t.Context()
			var err error
			switch mode {
			case "stop_first":
				_, err = s.StopPlanConfirmation(ctx, w.BatchID)
			case "rollback":
				_, err = s.db.Exec(`CREATE TRIGGER resume_fail BEFORE UPDATE OF task_state ON sub2_inspection_findings WHEN NEW.task_state='retry_wait' BEGIN SELECT RAISE(FAIL,'test resume rollback'); END`)
			case "stale":
				r.ExpectedUpdatedAt--
			case "identity":
				_, err = s.db.Exec(`UPDATE sub2_imports SET operation_id='replacement' WHERE id=?`, f.Binding.ID)
			case "unknown":
				_, err = s.db.Exec(`UPDATE sub2_inspection_findings SET operation_state='unknown' WHERE id=?`, f.ID)
			case "owner":
				_, _, err = s.CreatePlanConfirmation(ctx, "other-owner", []int64{f.AccountID})
			case "interaction":
				_, err = s.db.Exec(`UPDATE sub2_inspection_findings SET task_reason='mfa_rejected' WHERE id=?`, f.ID)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = s.SetInspectionScope(ctx, f.Destination, InspectionScope{Mode: "observe"}); err != nil {
				t.Fatal(err)
			}
			b, err := s.ResumeInspectionConfirmation(ctx, w.BatchID, f.Destination, r, 3, inspectionTestFailurePolicy)
			if mode != "resume" && mode != "stop_after" {
				if err == nil {
					t.Fatalf("unsafe resume: %+v", b)
				}
				b, err = s.GetPlanConfirmation(ctx, w.BatchID)
				if err != nil || b.Items[0].State != PlanCanceled || b.Items[0].RetryCount != 0 {
					t.Fatalf("changed rejected item: %+v %v", b, err)
				}
				return
			}
			if err != nil || b.ID != w.BatchID || b.State != "active" || b.Items[0].ID != w.ID || b.Items[0].RetryCount != 0 {
				t.Fatalf("resume: %+v %v", b, err)
			}
			findings, err := s.ListInspectionFindings(ctx, f.Destination)
			if err != nil || findings[0].ID != f.ID || findings[0].Generation != f.Generation || findings[0].TaskState != "retry_wait" {
				t.Fatalf("finding: %+v %v", findings, err)
			}
			if _, err = s.ResumeInspectionConfirmation(ctx, w.BatchID, f.Destination, r, 3, inspectionTestFailurePolicy); err == nil {
				t.Fatal("duplicate resumed")
			}
			if mode == "stop_after" {
				b, err = s.StopPlanConfirmation(ctx, w.BatchID)
				if err != nil || b.State != "stopped" || b.Items[0].State != PlanCanceled {
					t.Fatalf("stop: %+v %v", b, err)
				}
			}
			if next, err := s.ClaimPlanConfirmation(ctx, true); err != nil || next != nil {
				t.Fatalf("observe claim: %+v %v", next, err)
			}
		})
	}
}

func TestInspectionPlanConfirmationResumeAttemptBudget(t *testing.T) {
	for _, tc := range []struct {
		name, status, code           string
		retryable, attempts, retries int
		want                         bool
	}{
		{"retryable", "failed", "rate_limited", 1, 1, 1, true},
		{"last_timeout_allowed", "failed", "auth_page_timeout", 1, 2, 2, true},
		{"count_exhausted", "failed", "auth_page_timeout", 1, 1, 3, false},
		{"history_exhausted", "failed", "auth_page_timeout", 1, 3, 0, false},
		{"nonretryable", "failed", "mfa_rejected", 0, 1, 0, false},
		{"workspace_interaction", "failed", "deactivated_workspace", 1, 1, 0, false},
		{"running", "running", "", 1, 1, 0, false},
		{"success", "success", "", 1, 1, 0, false},
		{"interrupted", "interrupted", "", 1, 1, 0, false},
		{"unknown", "failed", "rate_limited", 1, 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, w, _ := canceledInspection(t)
			var attempt int64
			for range tc.attempts {
				res, err := s.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at,finished_at,error_code,retryable,plan_confirmation_item_id) VALUES(?,?,1,2,?,?,?)`, f.AccountID, tc.status, tc.code, tc.retryable, w.ID)
				if err != nil {
					t.Fatal(err)
				}
				attempt, err = res.LastInsertId()
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.db.Exec(`UPDATE plan_confirmation_items SET attempt_id=?,retry_count=? WHERE id=?`, attempt, tc.retries, w.ID); err != nil {
				t.Fatal(err)
			}
			if tc.name == "unknown" {
				if _, err := s.db.Exec(`UPDATE login_attempts SET plan_confirmation_item_id=NULL WHERE id=?`, attempt); err != nil {
					t.Fatal(err)
				}
			}
			r, err := s.InspectionConfirmationResume(t.Context(), w.BatchID, f.Destination, 3, inspectionTestFailurePolicy)
			if err != nil || r == nil || r.Eligible != tc.want {
				t.Fatalf("eligibility=%+v err=%v", r, err)
			}
			_, err = s.ResumeInspectionConfirmation(t.Context(), w.BatchID, f.Destination, *r, 3, inspectionTestFailurePolicy)
			if (err == nil) != tc.want {
				t.Fatalf("resume error=%v want eligible=%v", err, tc.want)
			}
			b, err := s.GetPlanConfirmation(t.Context(), w.BatchID)
			if err != nil || b.Items[0].RetryCount != tc.retries || b.Items[0].AttemptID != attempt {
				t.Fatalf("history changed: %+v %v", b, err)
			}
		})
	}
}

func TestInspectionPlanConfirmationCreationAndOtherOwnerGate(t *testing.T) {
	s, f := inspectionPlanFixture(t)
	if _, err := s.db.Exec(`UPDATE sub2_inspection_findings SET state='unverified' WHERE id=?`, f.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInspectionPlanConfirmation(t.Context(), f); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("unknown creation: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE sub2_inspection_findings SET state='pending' WHERE id=?`, f.ID); err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateInspectionPlanConfirmation(t.Context(), f)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE plan_confirmation_batches SET request_key='manual-owner' WHERE id=?`, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateInspectionPlanConfirmation(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	if err = s.SetInspectionScope(t.Context(), f.Destination, InspectionScope{Mode: "observe"}); err != nil {
		t.Fatal(err)
	}
	w, err := s.ClaimPlanConfirmationWithInspectionGate(t.Context(), true, false)
	if err != nil || w == nil || w.ID != b.Items[0].ID || w.Trigger != "manual" {
		t.Fatalf("other owner blocked: %+v %v", w, err)
	}
}

func inspectionTestFailurePolicy(f Failure) (string, bool) {
	return f.Code, !f.Retryable
}

func TestInspectionPlanConfirmationResumeConcurrentStop(t *testing.T) {
	s, f, w, expected := canceledInspection(t)
	start := make(chan struct{})
	resumed, stopped := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		_, err := s.ResumeInspectionConfirmation(t.Context(), w.BatchID, f.Destination, expected, 3, inspectionTestFailurePolicy)
		resumed <- err
	}()
	go func() {
		<-start
		_, err := s.StopPlanConfirmation(t.Context(), w.BatchID)
		stopped <- err
	}()
	close(start)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if err := <-resumed; err != nil {
		var conflict *InspectionResumeConflict
		if !errors.As(err, &conflict) {
			t.Fatal(err)
		}
	}
	b, err := s.GetPlanConfirmation(t.Context(), w.BatchID)
	if err != nil || b.State != "stopped" || b.Items[0].State != PlanCanceled {
		t.Fatalf("stop lost to resume: %+v %v", b, err)
	}
}
