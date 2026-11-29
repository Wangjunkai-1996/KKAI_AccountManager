package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestWorkspaceRecoveryAuthorizationAndRepeat(t *testing.T) {
	for _, stage := range []string{RecoveryCredentialsApplied, RecoveryLoggingIn} {
		t.Run(stage, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			const email = "recovery-grant@example.test"
			account, first, err := s.BeginAttempt(ctx, Credentials{Email: email, Password: "example"})
			if err != nil {
				t.Fatal(err)
			}
			paid := Result{AccessToken: "test-at", RefreshToken: "test-rt", ChatGPTAccountID: "test-workspace", PlanType: "team"}
			if err := s.FinishAttempt(ctx, first.ID, true, &paid, nil); err != nil {
				t.Fatal(err)
			}
			first.Release()
			made := bindLifecycleAccount(t, s, email)
			binding, err := s.GetSub2ImportByID(ctx, made.ID)
			if err != nil {
				t.Fatal(err)
			}
			resultVersion := first.ID
			if stage == RecoveryLoggingIn {
				resultVersion = 0
			}
			row, err := s.db.Exec(`INSERT INTO account_recovery_tasks(account_id,source_credential_attempt_id,result_credential_attempt_id,sub2_account_id,
				original_schedulable,destination_key,state,created_at,updated_at) VALUES(?,?,?,?,1,?,?,1,1)`, account.ID, first.ID, resultVersion, binding.Sub2AccountID, binding.DestinationKey, stage)
			if err != nil {
				t.Fatal(err)
			}
			taskID, err := row.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			task, err := s.GetAccountRecoveryTaskByID(ctx, taskID)
			if err != nil {
				t.Fatal(err)
			}
			key := fmt.Sprintf("workspace:sub2:%d:%d:writeback:0", task.ID, first.ID)
			if stage == RecoveryLoggingIn {
				failed, err := s.StartAttempt(ctx, email)
				if err != nil {
					t.Fatal(err)
				}
				if err := s.FinishAttempt(ctx, failed.ID, false, nil, &Failure{Code: "payment_required", Stage: "callback"}); err != nil {
					t.Fatal(err)
				}
				failed.Release()
				key = fmt.Sprintf("workspace:login:%d", failed.ID)
			} else if err := s.RecordWorkspaceProbe(ctx, task, binding, "payment_required", key); err != nil {
				t.Fatal(err)
			}
			proof := WorkspaceRecoveryCheckpoint{TaskID: task.ID, RemoteUpdatedAt: "2026-01-01T08:00:00Z"}
			held, err := s.HoldWorkspaceRecovery(ctx, account.ID, first.ID, binding, key, proof)
			if err != nil || !held {
				t.Fatalf("hold=%v err=%v", held, err)
			}
			if _, err := s.ResumeAccountRecoveryTask(ctx, task.ID); !errors.Is(err, ErrAccountRecoveryNotResumable) {
				t.Fatalf("resumed before confirmation: %v", err)
			}
			if err := s.EnqueueWorkspaceConfirmations(ctx); err != nil {
				t.Fatal(err)
			}
			work, err := s.ClaimPlanConfirmation(ctx, true)
			if err != nil || work == nil {
				t.Fatalf("claim=%+v err=%v", work, err)
			}
			lease, err := s.AcquireAccountRecovery(ctx, account.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()
			confirmed, err := s.BeginPlanConfirmation(ctx, lease, *work)
			if err != nil {
				t.Fatal(err)
			}
			work.AttemptID = confirmed.ID
			if err := s.SetAutoRecoveryEnabled(ctx, false); err != nil {
				t.Fatal(err)
			}
			if err := s.FinishPlanConfirmation(ctx, lease, *work, &paid, nil, "", "", nil); err != nil {
				t.Fatal(err)
			}
			task, err = s.GetAccountRecoveryTaskByID(ctx, task.ID)
			if err != nil || task.State != RecoveryUnknown || task.ResultCredentialAttemptID != resultVersion {
				t.Fatalf("switch off task=%+v err=%v", task, err)
			}
			if err := s.SetAutoRecoveryEnabled(ctx, true); err != nil {
				t.Fatal(err)
			}
			if err := s.ResumePendingWorkspaceRecoveries(ctx); err != nil {
				t.Fatal(err)
			}
			task, err = s.ClaimAccountRecoveryTask(ctx, task.ID)
			if err != nil || task.ResultCredentialAttemptID != confirmed.ID || task.RetryAction != "resume" {
				t.Fatalf("paid task=%+v err=%v", task, err)
			}
			special, old, stamp, err := s.WorkspaceRecoveryFence(ctx, task, binding)
			if err != nil || !special || old != resultVersion || stamp != proof.RemoteUpdatedAt {
				t.Fatalf("fence=%v/%d/%s %v", special, old, stamp, err)
			}
			bad := binding
			bad.OperationID = "replacement"
			if _, _, _, err := s.WorkspaceRecoveryFence(ctx, task, bad); err == nil {
				t.Fatal("accepted replacement binding")
			}
			if err := s.SetAutoRecoveryEnabled(ctx, false); err != nil {
				t.Fatal(err)
			}
			if held, err = s.PauseWorkspaceRecoveryIfDisabled(ctx, task.ID); err != nil || !held {
				t.Fatalf("immediate pause=%v err=%v", held, err)
			}
			repeat := fmt.Sprintf("workspace:sub2:%d:%d:recheck:1", task.ID, confirmed.ID)
			if err := s.RecordWorkspaceProbe(ctx, task, binding, "subscription_expired", repeat); err != nil {
				t.Fatal(err)
			}
			if err := s.EnqueueWorkspaceConfirmations(ctx); err != nil {
				t.Fatal(err)
			}
			var batches, children int
			err = s.db.QueryRow(`SELECT (SELECT count(*) FROM plan_confirmation_batches),(SELECT count(*) FROM account_lifecycle_events WHERE source='workspace_issue' AND parent_event_id=(SELECT workspace_event_id FROM account_recovery_tasks WHERE id=?))`, task.ID).Scan(&batches, &children)
			if err != nil || batches != 1 || children != 1 {
				t.Fatalf("repeat batches=%d children=%d err=%v", batches, children, err)
			}
		})
	}
}

func TestWorkspaceLegacyCleanupAuthorization(t *testing.T) {
	for _, code := range []string{"unknown", "payment_required", "account_deleted"} {
		t.Run(code, func(t *testing.T) {
			ctx := context.Background()
			s, _ := testStore(t)
			const email = "unknown-grant@example.test"
			newLifecycleAccount(t, s, email)
			finishLifecycleLogin(t, s, email, "plus")
			made := bindLifecycleAccount(t, s, email)
			b, err := s.GetSub2ImportByID(ctx, made.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.db.Exec("UPDATE sub2_imports SET state='cleanup_pending' WHERE id=?", b.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.db.Exec(`INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at)
                         SELECT ?,?,'cleanup_authorization','deactivated',?,?,finished_at FROM login_attempts WHERE id=?`, b.AccountID, email, code, fmt.Sprintf("sub2-official:%d:%d:%d:%s", b.ID, b.Sub2AccountID, b.CredentialVersion, b.OperationID), b.CredentialVersion)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.migrateWorkspaceEvidence(ctx); err != nil {
				t.Fatal(err)
			}
			want := Sub2CleanupQuarantined
			if code == "account_deleted" {
				want = "cleanup_pending"
			}
			assertLifecycleBinding(t, s, b.ID, want, b.CredentialVersion)
		})
	}
}
