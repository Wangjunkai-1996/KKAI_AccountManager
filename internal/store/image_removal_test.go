package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func imageRemovalFixture(t *testing.T) (*Store, context.Context, ImageTask, Failure) {
	t.Helper()
	s, ctx, _ := directImageStore(t)
	admitDirectImage(t, s, ctx, directImageRequest(1))
	task := directImageClaim(t, s, ctx, "login")
	if err := s.MarkImageLoginStarted(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginImageLoginBrowserAttempt(ctx, task); err != nil {
		t.Fatal(err)
	}
	return s, ctx, task, Failure{Code: "email_verification_required", Stage: "email", HTTPStatus: 403}
}

func TestImageRemovalAtomicAndReplay(t *testing.T) {
	s, ctx, task, failure := imageRemovalFixture(t)
	checkCounts := func(want int) {
		t.Helper()
		var failures, applications, commands, premature int
		err := s.db.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM account_lifecycle_events WHERE source='image_login_failure'),
 (SELECT count(*) FROM account_lifecycle_events WHERE source='image_pool_removal' AND status='pending'),
 (SELECT count(*) FROM image_tasks WHERE desired_state='removed' AND automatic=1 AND permanent=0),
 (SELECT count(*) FROM account_lifecycle_events WHERE status='removed' OR source='login_discarded')`).
			Scan(&failures, &applications, &commands, &premature)
		if err != nil || failures != want || applications != want || commands != want || premature != 0 {
			t.Fatalf("failures=%d applications=%d commands=%d premature=%d err=%v", failures, applications, commands, premature, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER reject_pool_link BEFORE UPDATE OF login_progress_json ON image_tasks
 WHEN json_extract(NEW.login_progress_json,'$.pool_removal.task_id') IS NOT NULL
 BEGIN SELECT RAISE(ABORT,'fixture link failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SettleImageLoginFailure(ctx, task, failure, ""); err == nil {
		t.Fatal("injected link error unexpectedly committed")
	}
	checkCounts(0)
	if err := s.CheckImageTask(ctx, task); err != nil {
		t.Fatalf("original claim lost on rollback %v", err)
	}
	if _, err := s.db.ExecContext(ctx, "DROP TRIGGER reject_pool_link"); err != nil {
		t.Fatal(err)
	}
	if settled, err := s.SettleImageLoginFailure(ctx, task, failure, ""); !settled || err != nil {
		t.Fatalf("confirmed email verification did not end login and request removal: %v, %v", settled, err)
	}
	if err := s.StopImageLoginFailure(ctx, task, failure, failure.Code); !errors.Is(err, ErrImageStale) {
		t.Fatalf("duplicate settlement %v", err)
	}
	got, replayed, err := s.SubmitImageLoginRequest(ctx, directImageRequest(1))
	if err != nil || !replayed || got.OperationID != task.OperationID || got.Relation != "superseded" || got.TaskState != "canceled" ||
		got.LoginProgress == nil || got.LoginProgress.Outcome != "failed" || got.LoginProgress.Retirement != nil ||
		got.LoginProgress.Removal == nil || got.LoginProgress.Removal.State != "pending" || got.LoginProgress.Removal.RemovedAt != nil {
		t.Fatalf("lost original failure %+v err=%v", got.LoginProgress, err)
	}
	checkCounts(1)
	control := directImageClaim(t, s, ctx, "control")
	if control.Permanent || !control.Automatic || control.DesiredState != "removed" || control.ManagedRevision != task.ManagedRevision+1 {
		t.Fatalf("unexpected pool removal %+v", control)
	}
	if err = s.MarkImageTaskSent(ctx, control); err != nil {
		t.Fatal(err)
	}
	if err = s.MarkImageTaskSent(ctx, control); !errors.Is(err, ErrImageReadOnly) {
		t.Fatalf("replayed dispatch %v", err)
	}
	checkCounts(1)
}

func TestImageRemovalEvidenceRequired(t *testing.T) {
	for _, scenario := range []string{"wrong_stage", "temporary", "retryable", "missing_start", "stale_claim", "new_success"} {
		t.Run(scenario, func(t *testing.T) {
			s, ctx, task, failure := imageRemovalFixture(t)
			var err error
			switch scenario {
			case "wrong_stage":
				failure.Stage = "mfa"
			case "temporary":
				failure.HTTPStatus = 429
			case "retryable":
				failure.Retryable = true
			case "missing_start":
				_, err = s.db.ExecContext(ctx, "UPDATE image_tasks SET login_progress_json=NULL WHERE id=?", task.ID)
			case "stale_claim":
				task.ClaimGeneration++
			case "new_success":
				_, err = s.db.ExecContext(ctx, `INSERT INTO login_attempts(account_id,status,started_at,finished_at) VALUES(?,'success',1,2)`, task.AccountID)
			}
			if err != nil {
				t.Fatal(err)
			}
			err = s.StopImageLoginFailure(ctx, task, failure, failure.Code)
			if scenario == "stale_claim" && !errors.Is(err, ErrImageStale) || scenario != "stale_claim" && err != nil {
				t.Fatalf("unexpected settlement %v", err)
			}
			var commands int
			if err = s.db.QueryRowContext(ctx, "SELECT count(*) FROM image_tasks WHERE desired_state='removed'").Scan(&commands); err != nil || commands != 0 {
				t.Fatalf("removals=%d err=%v", commands, err)
			}
		})
	}
}

func TestImageRemovalRecheckBeforeSend(t *testing.T) {
	for _, change := range []string{
		"UPDATE accounts SET login_credentials_revision=login_credentials_revision+1",
		"UPDATE image_bindings SET desired_state='paused',intent_reason='operator_pause'",
		"UPDATE image_tasks SET automatic=0 WHERE desired_state='removed'",
		"UPDATE image_tasks SET login_progress_json=NULL WHERE phase='login'",
	} {
		s, ctx, task, failure := imageRemovalFixture(t)
		if err := s.StopImageLoginFailure(ctx, task, failure, failure.Code); err != nil {
			t.Fatal(err)
		}
		control := directImageClaim(t, s, ctx, "control")
		if _, err := s.db.ExecContext(ctx, change); err != nil {
			t.Fatal(err)
		}
		if err := s.MarkImageTaskSent(ctx, control); !errors.Is(err, ErrImageReadOnly) && !errors.Is(err, ErrImageStale) {
			t.Fatalf("unexpected dispatch after %s err=%v", change, err)
		}
		var sent bool
		if err := s.db.QueryRowContext(ctx, "SELECT sent FROM image_tasks WHERE id=?", control.ID).Scan(&sent); err != nil || sent {
			t.Fatalf("sent=%v err=%v", sent, err)
		}
	}
}

func TestImageRemovalOperatorRetry(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	login := admitDirectImage(t, s, ctx, directImageRequest(1))
	request := ImageSupplyAction{Action: "remove", RequestKey: "remove-independent", AccountID: login.AccountID, ExpectedRevision: login.ControlRevision}
	first, _, err := s.ApplyImageSupplyAction(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	task := directImageClaim(t, s, ctx, "control")
	if err = s.SettleImageTask(ctx, task, "retry_wait", "target_unavailable", nil); err != nil {
		t.Fatal(err)
	}
	row := imageSupplyBindingRow(t, s, ctx, login.AccountID)
	if len(row.ImageActions) != 1 || row.ImageActions[0] != "retry" {
		t.Fatalf("missing operator retry %+v", row.ImageActions)
	}
	request.Action, request.RequestKey, request.ExpectedRevision = "retry", "retry-independent", row.ImageSupply.Revision
	retry, _, err := s.ApplyImageSupplyAction(ctx, request)
	if err != nil || retry.OperationID != first.OperationID {
		t.Fatalf("lost original operation %+v %v", retry, err)
	}
	again := directImageClaim(t, s, ctx, "control")
	if again.ID != task.ID || again.Automatic {
		t.Fatal("retried a different instruction")
	}
	if err = s.MarkImageTaskSent(ctx, again); err != nil {
		t.Fatal(err)
	}
	if err = s.SettleImageTask(ctx, again, "retry_wait", "target_unavailable", nil); err != nil {
		t.Fatal(err)
	}
	check := directImageClaim(t, s, ctx, "control")
	if err = s.MarkImageTaskSent(ctx, check); !errors.Is(err, ErrImageReadOnly) {
		t.Fatalf("uncertain write reissued %v", err)
	}
}

func TestImageRemovalLegacyQueueDoesNotBlockOperator(t *testing.T) {
	for _, mode := range []string{"automatic", "old_retry", "recreated"} {
		t.Run(mode, func(t *testing.T) {
			s, ctx, dir := directImageStore(t)
			remove := func(n int, email, key string) (ImageSupplyAction, ImageSupplyReceipt) {
				t.Helper()
				req := directImageRequest(n)
				req.Email = email
				r := admitDirectImage(t, s, ctx, req)
				action := ImageSupplyAction{RequestKey: key, Action: "remove", AccountID: r.AccountID, ExpectedRevision: r.ControlRevision}
				got, replayed, err := s.ApplyImageSupplyAction(ctx, action)
				if err != nil || replayed {
					t.Fatalf("remove replayed=%t err=%v", replayed, err)
				}
				return action, got
			}
			legacyReq, legacy := remove(1, "legacy@example.test", "old-removal")
			// Old binaries stored only the request hash, and retries could clear
			// the automatic flag. Neither fact proves an original instruction.
			if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET reason=NULL WHERE request_key=?`, legacyReq.RequestKey); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET automatic=?,state='retry_wait' WHERE operation_id=?`,
				mode == "automatic", legacy.OperationID); err != nil {
				t.Fatal(err)
			}
			if mode == "recreated" {
				tx, err := s.db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				b, err := imageBindingFor(ctx, tx, imageConfig{Source: "auth", Target: "image"}, legacyReq.AccountID)
				if err != nil {
					t.Fatal(err)
				}
				id, _, err := enqueueImageTaskTx(ctx, tx, b, imageIntent{Desired: "removed", Reason: "operator_remove"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = tx.ExecContext(ctx, `INSERT INTO image_tasks(binding_id,request_key,request_hash,effective_task_id,enrollment_source,state,created_at,updated_at,reason)
 VALUES(?,'recreated-request','old-hash',?,'direct_image','receipt',1,1,'retry')`, b.ID, id); err != nil {
					t.Fatal(err)
				}
				if err = tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE image_bindings SET state='retry_wait' WHERE auth_account_id=?`, legacyReq.AccountID); err != nil {
				t.Fatal(err)
			}
			got, replayed, err := s.ApplyImageSupplyAction(ctx, legacyReq)
			if err != nil || !replayed || got.OperationID != legacy.OperationID {
				t.Fatalf("legacy replay %+v err=%v", got, err)
			}
			retry := ImageSupplyAction{Action: "retry", RequestKey: "legacy-retry", AccountID: legacyReq.AccountID, ExpectedRevision: got.ImageSupply.Revision}
			if _, _, err := s.ApplyImageSupplyAction(ctx, retry); !errors.Is(err, ErrImageConflict) {
				t.Fatalf("ambiguous retry %v", err)
			}
			operatorReq, operator := remove(2, "operator@example.test", "explicit-removal")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			got, replayed, err = s.ApplyImageSupplyAction(ctx, operatorReq)
			if err != nil || !replayed || got.OperationID != operator.OperationID {
				t.Fatalf("operator replay %+v err=%v", got, err)
			}
			control := directImageClaim(t, s, ctx, "control")
			if control.OperationID != operator.OperationID || control.Automatic || control.Permanent {
				t.Fatalf("wrong control task %+v", control)
			}
			if err = s.MarkImageTaskSent(ctx, control); err != nil {
				t.Fatal(err)
			}
			var isolated bool
			if err = s.db.QueryRowContext(ctx, `SELECT t.state='review_required' AND t.sent=0 AND t.last_reason='source_changed'
 FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id AND b.managed_revision=t.managed_revision
 WHERE b.auth_account_id=? AND t.phase='apply'`, legacyReq.AccountID).Scan(&isolated); err != nil || !isolated {
				t.Fatalf("legacy isolated=%v err=%v", isolated, err)
			}
			if next, err := s.ClaimImageTask(ctx, "control"); err != nil || next != nil {
				t.Fatalf("ambiguous removal returned to queue %+v err=%v", next, err)
			}
		})
	}
}

func TestImageRemovalMailboxChallengeRetained(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := directImageRequest(1)
	req.EmailCodeURL = "https://api.icmail.pro/api/free/v4/getcode?id=fixture@example.test"
	admitDirectImage(t, s, ctx, req)
	task := directImageClaim(t, s, ctx, "login")
	if err := s.MarkImageLoginStarted(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginImageLoginBrowserAttempt(ctx, task); err != nil {
		t.Fatal(err)
	}
	failure := Failure{Code: "email_verification_required", Stage: "email", HTTPStatus: 403}
	if err := s.StopImageLoginFailure(ctx, task, failure, failure.Code); err != nil {
		t.Fatal(err)
	}
	var removed int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM image_tasks WHERE desired_state='removed'`).Scan(&removed); err != nil || removed != 0 {
		t.Fatalf("mailbox challenge unexpectedly removed the binding: %d %v", removed, err)
	}
	if got, err := s.GetCredentialsByID(ctx, task.AccountID); err != nil || got.EmailCodeURL != req.EmailCodeURL {
		t.Fatalf("mailbox credential not retained: %v", err)
	}
}
