package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

func TestImageLoginStopReplaysOriginal(t *testing.T) {
	for _, reason := range []string{"credentials_missing", "credentials_incomplete", "invalid_totp"} {
		t.Run(reason, func(t *testing.T) {
			s, ctx, dir := directImageStore(t)
			req := directImageRequest(1)
			first := admitDirectImage(t, s, ctx, req)
			task := directImageClaim(t, s, ctx, "login")
			if _, err := s.db.Exec(`INSERT INTO account_credential_repairs(account_id,continuation_target,image_task_id,state,updated_at)
 VALUES(?,'image',?,'image_queued',1)`, task.AccountID, task.ID); err != nil {
				t.Fatal(err)
			}
			if reason != "credentials_missing" {
				if err := s.MarkImageLoginStarted(ctx, task); err != nil {
					t.Fatal(err)
				}
				if err := s.BeginImageLoginBrowserAttempt(ctx, task); err != nil {
					t.Fatal(err)
				}
			}
			want := "unknown"
			if reason == "invalid_totp" {
				want = "failed"
				if err := s.StopImageLoginFailure(ctx, task, Failure{Code: reason, Stage: "mfa"}, reason); err != nil {
					t.Fatal(err)
				}
			} else if err := s.SettleImageTask(ctx, task, "review_required", reason, nil); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err = s.ReconcileImageCredentialRepairs(ctx); err != nil {
				t.Fatal(err)
			}
			repair, err := s.GetCredentialRepair(ctx, task.AccountID)
			if err != nil || repair.State != "canceled" || repair.ManualAction != "" || repair.NextRetryAt != nil {
				t.Fatalf("unexpected continuation %+v %v", repair, err)
			}
			got, replayed, err := s.SubmitImageLoginRequest(ctx, req)
			if err != nil || !replayed || !got.Stopped() || got.RetryAllowed || got.NextRetryAt != nil || got.RequiredAction != "none" ||
				got.LoginProgress == nil || got.LoginProgress.Outcome != want || got.OperationID != first.OperationID || slices.Contains(got.ImageActions, "retry") {
				t.Fatalf("unexpected replay %+v %v", got, err)
			}
			row := imageSupplyBindingRow(t, s, ctx, task.AccountID)
			if row.ImageSupply.CurrentTask == nil || !row.ImageSupply.CurrentTask.Stopped || row.ImageSupply.CurrentTask.RequiredAction != "none" || slices.Contains(row.ImageActions, "retry") {
				t.Fatalf("unexpected current task %+v", row.ImageSupply.CurrentTask)
			}
			retry := directImageRequest(2)
			retry.ExpectedOperationID, retry.ExpectedRevision = &got.OperationID, &got.ControlRevision
			if _, _, err = s.SubmitImageLoginRequest(ctx, retry); !errors.Is(err, ErrImageConflict) {
				t.Fatalf("batch retry after stop %v", err)
			}
			action := ImageSupplyAction{RequestKey: "stop-action", Action: "retry", AccountID: got.AccountID, ExpectedRevision: got.ControlRevision}
			if _, _, err = s.ApplyImageSupplyAction(ctx, action); !errors.Is(err, ErrImageConflict) {
				t.Fatalf("action retry after stop %v", err)
			}
			patch := CredentialPatch{Password: &req.Password, ContinuationTarget: "image", ExpectedImageOperationID: got.OperationID, ExpectedImageRevision: &got.ControlRevision}
			if _, err = s.PatchAccountCredentials(ctx, task.AccountID, patch, false); !errors.Is(err, ErrImageConflict) {
				t.Fatalf("repair after stop %v", err)
			}
			action.Action = "pause"
			if _, _, err = s.ApplyImageSupplyAction(ctx, action); err != nil {
				t.Fatal(err)
			}
			query, err := s.QueryImageLoginRequests(ctx, []string{req.RequestKey}, ImageLoginQueryOptions{TimelineRequestKey: req.RequestKey})
			if err != nil {
				t.Fatal(err)
			}
			old := query.Items[0].Receipt
			if old.Relation != "superseded" || !old.Stopped() || old.Timeline.Steps["login"].State != want ||
				old.Timeline.Steps["apply"].State != "skipped" || old.Timeline.Steps["verify"].State != "skipped" {
				t.Fatalf("lost prior result %+v", old)
			}
			history, err := s.GetImageOperationHistory(ctx, task.OperationID)
			if err != nil || history == nil || !history.Stopped || !history.Superseded {
				t.Fatalf("lost prior history %+v %v", history, err)
			}
		})
	}
}

func TestImageLoginStopWithBreaker(t *testing.T) {
	s, ctx, _ := imageSupplyConfigured(t, true)
	for _, email := range []string{"second@example.test", "third@example.test"} {
		imageSupplyOAuth(t, s, email, "free", "fixture-at", "fixture-rt")
	}
	for range 3 {
		task := directImageClaim(t, s, ctx, "login")
		if err := s.StopImageLoginFailure(ctx, task, Failure{Code: "invalid_client"}, "invalid_client"); err != nil {
			t.Fatal(err)
		}
		h, err := s.GetImageOperationHistory(ctx, task.OperationID)
		if err != nil || h == nil || !h.Stopped || h.TaskState != "review_required" {
			t.Fatalf("missing stop %+v %v", h, err)
		}
	}
	if cfg, err := s.ImageSupplySettings(ctx); err != nil || cfg.PausedReason != "invalid_client" {
		t.Fatalf("missing breaker %+v %v", cfg, err)
	}
}

func TestImageLoginStopRequiresTwoDistinctChallenges(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := directImageRequest(1)
	admitDirectImage(t, s, ctx, req)
	timeout := Failure{Code: "network_error", Stage: "browser", Retryable: true}
	challenge := Failure{Code: "cloudflare_challenge", Stage: "challenge", Retryable: true}
	for i, failure := range []Failure{timeout, challenge, challenge} {
		task := directImageClaim(t, s, ctx, "login")
		if err := s.MarkImageLoginStarted(ctx, task); err != nil {
			t.Fatal(err)
		}
		if err := s.BeginImageLoginBrowserAttempt(ctx, task); err != nil {
			t.Fatal(err)
		}
		settled, err := s.SettleImageLoginFailure(ctx, task, failure, "")
		if err != nil || settled != (i == 2) {
			t.Fatalf("attempt %d settled=%t err=%v", i+1, settled, err)
		}
		if !settled {
			if duplicate, err := s.SettleImageLoginFailure(ctx, task, failure, ""); err != nil || duplicate {
				t.Fatalf("duplicate counted again: %t %v", duplicate, err)
			}
			if err := s.SettleImageTask(ctx, task, "retry_wait", failure.Code, nil); err != nil {
				t.Fatal(err)
			}
		}
		got, _, err := s.SubmitImageLoginRequest(ctx, req)
		if err != nil || got.LoginProgress == nil || got.Stopped() != settled || i > 0 && (got.LoginProgress.ChallengeFailures == nil || *got.LoginProgress.ChallengeFailures != i) {
			t.Fatalf("attempt %d progress %+v %v", i+1, got.LoginProgress, err)
		}
	}
	if task, err := s.ClaimImageTask(ctx, "control"); err != nil || task != nil {
		t.Fatalf("unexpected control task %+v %v", task, err)
	}
}

func TestImageLoginStopChecksInput(t *testing.T) {
	for _, changed := range []bool{false, true} {
		s, ctx, _ := directImageStore(t)
		admitDirectImage(t, s, ctx, directImageRequest(1))
		task := directImageClaim(t, s, ctx, "login")
		// A legacy empty field and a competing edit differ by the revision.
		if _, err := s.db.Exec(`UPDATE accounts SET password_cipher=X'',login_credentials_revision=login_credentials_revision+1 WHERE id=?`, task.AccountID); err != nil {
			t.Fatal(err)
		}
		if !changed {
			if _, err := s.db.Exec(`UPDATE accounts SET login_credentials_revision=? WHERE id=?`, task.InputCredentialRevision, task.AccountID); err != nil {
				t.Fatal(err)
			}
		}
		err := s.SettleImageTask(ctx, task, "review_required", "credentials_missing", nil)
		if changed && !errors.Is(err, ErrImageStale) || !changed && err != nil {
			t.Fatalf("changed=%t err=%v", changed, err)
		}
		h, err := s.GetImageOperationHistory(ctx, task.OperationID)
		if err != nil || h == nil || h.Stopped == changed {
			t.Fatalf("changed=%t history=%+v err=%v", changed, h, err)
		}
	}
}

func TestImageAccountReviewStopsWithoutChangingOriginalOutcome(t *testing.T) {
	s, ctx, account, original := imageAccountReviewFixture(t, false)
	req := directImageRequest(1)
	req.Email = account.Email
	tracked, _, err := s.SubmitImageLoginRequest(ctx, req)
	if err != nil || tracked.Disposition != "already_running" || tracked.OperationID == original.OperationID {
		t.Fatalf("wrong operation %+v %v", tracked, err)
	}
	review := directImageClaim(t, s, ctx, "control")
	if waiting, err := s.CreateImagePlanConfirmation(ctx, review); err != nil || !waiting {
		t.Fatalf("missing confirmation: %v %v", waiting, err)
	}
	work, err := s.ClaimPlanConfirmation(ctx, false)
	if err != nil || work == nil || work.Trigger != "image" {
		t.Fatalf("missing owner %+v %v", work, err)
	}
	if err = s.SettlePlanConfirmation(ctx, *work, PlanRequiresAction, "mfa_rejected", nil); err != nil {
		t.Fatal(err)
	}
	owner, err := s.GetPlanConfirmation(ctx, work.BatchID)
	if err != nil || owner.Items[0].State != PlanFailed {
		t.Fatalf("unexpected owner %+v %v", owner, err)
	}
	if waiting, err := s.CreateImagePlanConfirmation(ctx, review); err != nil || waiting {
		t.Fatalf("failed confirmation still pending: %v %v", waiting, err)
	}
	query, err := s.QueryImageLoginRequests(ctx, []string{req.RequestKey}, ImageLoginQueryOptions{TimelineRequestKey: req.RequestKey})
	if err != nil {
		t.Fatal(err)
	}
	got := query.Items[0].Receipt
	if !got.TaskStopped || got.LoginProgress != nil || got.RetryAllowed || got.RequiredAction != "none" || got.NextRetryAt != nil ||
		got.Timeline.Steps["login"].State != "skipped" || got.Timeline.Steps["apply"].State != "skipped" || got.Timeline.Steps["verify"].State != "skipped" {
		t.Fatalf("review misreported as a login %+v", got)
	}
	row := imageSupplyBindingRow(t, s, ctx, account.ID)
	if row.ImageSupply.CurrentTask == nil || !row.ImageSupply.CurrentTask.Stopped || slices.Contains(row.ImageActions, "retry") {
		t.Fatalf("review left actions %+v", row)
	}
	h, err := s.GetImageOperationHistory(ctx, original.OperationID)
	if err != nil || h == nil || !h.Stopped || h.TaskReason == nil || *h.TaskReason != "account_unavailable" {
		t.Fatalf("wrong original diagnosis %+v %v", h, err)
	}
}
