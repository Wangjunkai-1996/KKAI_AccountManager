package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func imageAccountReviewFixture(t *testing.T, legacy bool) (*Store, context.Context, Account, ImageTask) {
	t.Helper()
	s, ctx, account := imageSupplyConfigured(t, true)
	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim image: %v", err)
	}
	if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
		t.Fatal(err)
	}
	if legacy {
		if _, err = s.db.Exec(`UPDATE image_tasks SET state='review_required' WHERE id=?`, task.ID); err != nil {
			t.Fatal(err)
		}
		if _, err = s.db.Exec(`UPDATE image_bindings SET state='review_required',reason='account_unavailable' WHERE id=?`, task.BindingID); err != nil {
			t.Fatal(err)
		}
		var path string
		if err = s.db.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path); err != nil {
			t.Fatal(err)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = Open(path, filepath.Join(filepath.Dir(path), "secret.key"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
	} else {
		failure := Failure{Stage: "mfa", Code: "account_deactivated", HTTPStatus: 403}
		for range 2 {
			if err = s.RecordImageLoginFailure(ctx, *task, failure); err != nil {
				t.Fatal(err)
			}
		}
		if err = s.SettleImageTask(ctx, *task, "review_required", "account_unavailable", nil); err != nil {
			t.Fatal(err)
		}
		var count int
		if err = s.db.QueryRow(`SELECT COUNT(*) FROM account_lifecycle_events WHERE source='image_login_failure'
 AND account_id=? AND status='mfa' AND code='account_deactivated' AND http_status=403`, account.ID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("fixed failure evidence lost or duplicated: count=%d err=%v", count, err)
		}
	}
	for range 2 {
		now := time.Now().UTC()
		if err = s.SetImageSupplyStatus(ctx, "", &now); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM image_tasks WHERE phase='review'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected one automatic review: count=%d err=%v", count, err)
	}
	return s, ctx, account, *task
}

func beginImageAccountReview(t *testing.T, s *Store, ctx context.Context, account Account) (*AccountRecoveryLease, PlanConfirmationWork) {
	t.Helper()
	review, err := s.ClaimImageTask(ctx, "control")
	if err != nil || review == nil || review.Phase != "review" {
		t.Fatalf("missing image review: %+v %v", review, err)
	}
	if waiting, err := s.CreateImagePlanConfirmation(ctx, *review); err != nil || !waiting {
		t.Fatalf("plan handoff: waiting=%t err=%v", waiting, err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, false)
	if err != nil || work == nil || work.Trigger != "image" {
		t.Fatalf("image review used wrong scheduler: %+v %v", work, err)
	}
	lease, err := s.AcquireAccountRecovery(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lease.Release)
	attempt, err := s.BeginPlanConfirmation(ctx, lease, *work)
	if err != nil {
		t.Fatal(err)
	}
	work.AttemptID = attempt.ID
	return lease, *work
}

func TestImageAccountReviewResumesFreeOnce(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "new_failure", true: "existing_failure"}[legacy], func(t *testing.T) {
			s, ctx, account, original := imageAccountReviewFixture(t, legacy)
			lease, work := beginImageAccountReview(t, s, ctx, account)
			result := &Result{PlanType: "free", AccessToken: "new-personal-at", RefreshToken: "new-personal-rt"}
			if err := s.FinishPlanConfirmation(ctx, lease, work, result, nil, PlanCompleted, "", nil); err != nil {
				t.Fatal(err)
			}
			next, err := s.ClaimImageTask(ctx, "login")
			if err != nil || next == nil || next.BindingID != original.BindingID || next.Reason != "reauthorize" ||
				next.SourceVersion != work.AttemptID || next.ManagedRevision <= original.ManagedRevision {
				t.Fatalf("normal Free confirmation did not continue the same image binding: %+v %v", next, err)
			}
			if err = s.CheckImageTask(ctx, *next); err != nil {
				t.Fatalf("own OAuth version was mistaken for a competing change: %v", err)
			}
			if err = s.MarkImageLoginStarted(ctx, *next); err != nil {
				t.Fatal(err)
			}
			if err = s.SettleImageTask(ctx, *next, "review_required", "account_unavailable", nil); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				now := time.Now().UTC()
				if err = s.SetImageSupplyStatus(ctx, "", &now); err != nil {
					t.Fatal(err)
				}
			}
			var reviews, bindings int
			if err = s.db.QueryRow(`SELECT COUNT(*) FROM image_tasks WHERE phase='review'`).Scan(&reviews); err != nil || reviews != 1 {
				t.Fatalf("new AUTH version escaped the review budget: reviews=%d err=%v", reviews, err)
			}
			if err = s.db.QueryRow(`SELECT COUNT(*) FROM image_bindings`).Scan(&bindings); err != nil || bindings != 1 {
				t.Fatalf("duplicate image binding: %d %v", bindings, err)
			}
		})
	}
}

func TestImageAccountReviewHonorsFinalState(t *testing.T) {
	for _, outcome := range []string{"paid", "terminal", "pause", "remove", "disabled", "source_changed"} {
		t.Run(outcome, func(t *testing.T) {
			s, ctx, account, _ := imageAccountReviewFixture(t, false)
			lease, work := beginImageAccountReview(t, s, ctx, account)
			result := &Result{PlanType: "free", AccessToken: "confirmed-at", RefreshToken: "confirmed-rt"}
			var failure *Failure
			switch outcome {
			case "paid":
				result.PlanType = "plus"
			case "terminal":
				result = nil
				failure = &Failure{Stage: "mfa", Code: "account_deactivated", AccountStatus: "deactivated", HTTPStatus: 403}
			case "pause", "remove":
				row := imageSupplyBindingRow(t, s, ctx, account.ID)
				if _, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "during-review-" + outcome,
					AccountID: account.ID, Action: outcome, ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: row.SourceVersion}); err != nil {
					t.Fatal(err)
				}
			case "disabled":
				if _, err := s.SetImageSupplyEnabled(ctx, false, 1); err != nil {
					t.Fatal(err)
				}
			case "source_changed":
				if _, err := s.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at,finished_at,plan_type,observation_source)
 VALUES(?,'success',1,2,'free','oauth_login')`, account.ID); err != nil {
					t.Fatal(err)
				}
			}
			err := s.FinishPlanConfirmation(ctx, lease, work, result, failure, PlanRequiresAction, "account_unavailable", nil)
			if outcome == "source_changed" {
				if !errors.Is(err, ErrAccountRecoveryVersionChanged) {
					t.Fatalf("stale source accepted: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if next, err := s.ClaimImageTask(ctx, "login"); err != nil || next != nil {
				t.Fatalf("ineligible review restarted login: %+v %v", next, err)
			}
			if outcome == "disabled" {
				if _, err := s.SetImageSupplyEnabled(ctx, true, 2); err != nil {
					t.Fatal(err)
				}
				if next, err := s.ClaimImageTask(ctx, "login"); err != nil || next == nil || next.SourceVersion != work.AttemptID {
					t.Fatalf("disabled review lost its committed successor: %+v %v", next, err)
				}
			}
			if outcome == "terminal" || outcome == "paid" {
				next, err := s.ClaimImageTask(ctx, "control")
				if err != nil || next == nil || next.DesiredState != "removed" || next.Permanent != (outcome == "terminal") {
					t.Fatalf("missing correct removal intent: %+v %v", next, err)
				}
			}
		})
	}
}

func TestImageAccountReviewJoinsExistingConfirmation(t *testing.T) {
	for _, outcome := range []string{"free", "mfa_rejected"} {
		t.Run(outcome, func(t *testing.T) {
			s, ctx, account, original := imageAccountReviewFixture(t, false)
			if _, _, err := s.CreatePlanConfirmation(ctx, "existing-personal-review", []int64{account.ID}); err != nil {
				t.Fatal(err)
			}
			review, err := s.ClaimImageTask(ctx, "control")
			if err != nil || review == nil {
				t.Fatalf("claim review: %+v %v", review, err)
			}
			if waiting, err := s.CreateImagePlanConfirmation(ctx, *review); err != nil || !waiting {
				t.Fatalf("must wait for the existing owner: waiting=%t err=%v", waiting, err)
			}
			work, err := s.ClaimPlanConfirmation(ctx, false)
			if err != nil || work == nil || work.Trigger != "manual" {
				t.Fatalf("existing confirmation not retained: %+v %v", work, err)
			}
			if duplicate, err := s.ClaimPlanConfirmation(ctx, false); err != nil || duplicate != nil {
				t.Fatalf("duplicate confirmation: %+v %v", duplicate, err)
			}
			lease, err := s.AcquireAccountRecovery(ctx, account.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()
			attempt, err := s.BeginPlanConfirmation(ctx, lease, *work)
			if err != nil {
				t.Fatal(err)
			}
			work.AttemptID = attempt.ID
			var result *Result
			var failure *Failure
			if outcome == "free" {
				result = &Result{PlanType: "free", AccessToken: "owner-at", RefreshToken: "owner-rt"}
			} else {
				failure = &Failure{Stage: "mfa", Code: outcome}
			}
			if err = s.FinishPlanConfirmation(ctx, lease, *work, result, failure, PlanRequiresAction, outcome, nil); err != nil {
				t.Fatal(err)
			}
			if outcome == "free" {
				next, err := s.ClaimImageTask(ctx, "login")
				if err != nil || next == nil || next.BindingID != original.BindingID || next.SourceVersion != attempt.ID {
					t.Fatalf("shared owner did not resume image: %+v %v", next, err)
				}
			} else {
				if waiting, err := s.CreateImagePlanConfirmation(ctx, *review); err != nil || waiting {
					t.Fatalf("finished owner remains waiting: %t %v", waiting, err)
				}
				row := imageSupplyBindingRow(t, s, ctx, account.ID)
				if row.ImageSupply.Reason != outcome {
					t.Fatalf("actual interaction reason lost: %+v", row.ImageSupply)
				}
			}
		})
	}
}

func TestImageAccountReviewBackfillRespectsControls(t *testing.T) {
	for _, state := range []string{"ready", "quota_wait", "operator_pause", "operator_remove", "terminal", "disabled"} {
		t.Run(state, func(t *testing.T) {
			s, ctx, _ := imageSupplyConfigured(t, true)
			if _, err := s.db.Exec(`UPDATE image_tasks SET state='review_required',attempts=1`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE image_bindings SET state='review_required',reason='account_unavailable'`); err != nil {
				t.Fatal(err)
			}
			switch state {
			case "ready", "quota_wait":
				_, err := s.db.Exec(`UPDATE image_bindings SET state=?`, state)
				if err != nil {
					t.Fatal(err)
				}
			case "operator_pause", "operator_remove":
				_, err := s.db.Exec(`UPDATE image_bindings SET intent_reason=?`, state)
				if err != nil {
					t.Fatal(err)
				}
			case "terminal":
				if _, err := s.db.Exec(`UPDATE image_bindings SET permanent=1,terminal_blocked=1`); err != nil {
					t.Fatal(err)
				}
			case "disabled":
				if _, err := s.SetImageSupplyEnabled(ctx, false, 1); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				now := time.Now().UTC()
				if err := s.SetImageSupplyStatus(ctx, "", &now); err != nil {
					t.Fatal(err)
				}
			}
			var reviews int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM image_tasks WHERE phase='review'`).Scan(&reviews); err != nil || reviews != 0 {
				t.Fatalf("state %s unexpectedly received work: count=%d err=%v", state, reviews, err)
			}
		})
	}
}
