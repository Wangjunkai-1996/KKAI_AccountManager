package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestCredentialRepairPersistsEditsAndContinuationAtomically(t *testing.T) {
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key")
	s, err := Open(dbPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const originalMailbox = "https://api.icmail.pro/api/free/v4/getcode?id=original@example.test"
	account, err := s.UpsertCredentials(ctx, Credentials{Email: "edit@example.test", Password: "old-password", TOTPSecret: "OLDCODE", Proxy: "http://old-proxy.test:80", EmailCodeURL: originalMailbox})
	if err != nil {
		t.Fatal(err)
	}
	password, empty := "  new-password  ", ""
	mailbox := "https://api.icmail.pro/api/free/v4/getcode?id=replacement@example.test"
	if _, err := s.db.Exec(`CREATE TRIGGER reject_repair BEFORE INSERT ON account_credential_repairs BEGIN SELECT RAISE(ABORT,'repair failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PatchAccountCredentials(ctx, account.ID, CredentialPatch{Password: &password, EmailCodeURL: &mailbox}, true); err == nil {
		t.Fatal("missing repair was silently dropped")
	}
	credentials, _ := s.GetCredentialsByID(ctx, account.ID)
	if credentials.Password != "old-password" || credentials.EmailCodeURL != originalMailbox {
		t.Fatal("credential changed without durable intent")
	}
	if _, err := s.db.Exec(`DROP TRIGGER reject_repair`); err != nil {
		t.Fatal(err)
	}
	repair, err := s.PatchAccountCredentials(ctx, account.ID, CredentialPatch{Password: &password, TOTPSecret: &empty, EmailCodeURL: &mailbox}, true)
	if err != nil || repair.State != "queued" {
		t.Fatalf("save: %+v, %v", repair, err)
	}
	credentials, _ = s.GetCredentialsByID(ctx, account.ID)
	if credentials.Password != password || credentials.TOTPSecret != "" || credentials.Proxy != "http://old-proxy.test:80" || credentials.EmailCodeURL != mailbox {
		t.Fatal("patch changed an omitted field, trimmed password, or failed explicit clear")
	}
	claimed, err := s.ClaimCredentialRepair(ctx, time.Now())
	if err != nil || claimed == nil {
		t.Fatalf("claim: %+v, %v", claimed, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dbPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	restored, err := s.ClaimCredentialRepair(ctx, time.Now())
	if err != nil || restored == nil || restored.Revision != repair.Revision {
		t.Fatalf("repair lost after restart: %+v, %v", restored, err)
	}
	lease, err := s.AcquireAccountRecovery(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.PatchAccountCredentials(ctx, account.ID, CredentialPatch{Proxy: &empty}, true); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("edited credentials during worker lease: %v", err)
	}
	lease.Release()
	savedOnly, err := s.PatchAccountCredentials(ctx, account.ID, CredentialPatch{Proxy: &empty}, false)
	if err != nil || savedOnly.State != "canceled" || savedOnly.Revision != restored.Revision+1 {
		t.Fatalf("save only: %+v, %v", savedOnly, err)
	}
	if err := s.FinishCredentialRepair(ctx, *restored, "requires_action", "stale failure", nil); err != nil {
		t.Fatal(err)
	}
	current, _ := s.GetCredentialRepair(ctx, account.ID)
	if current.State != "canceled" || current.LastError != "" {
		t.Fatal("old worker overwrote latest edit")
	}
	credentials, err = s.GetCredentialsByID(ctx, account.ID)
	if err != nil || credentials.EmailCodeURL != mailbox {
		t.Fatal("omitted mailbox was lost after restart and patch")
	}
	if _, err := s.PatchAccountCredentials(ctx, account.ID, CredentialPatch{EmailCodeURL: &empty}, false); err != nil {
		t.Fatal(err)
	}
	credentials, err = s.GetCredentialsByID(ctx, account.ID)
	if err != nil || credentials.EmailCodeURL != "" || credentials.Password != password {
		t.Fatal("explicit mailbox clear changed other credentials")
	}
}

func TestCredentialRepairRecoveryHandoffIsAtomicAndNotReplayed(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	id := checkTestAccount(t, s, "repair-handoff")
	task, _, err := s.CreateOrGetAccountRecoveryTask(ctx, id, 0, 901, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordAccountRecoveryFailure(ctx, task.ID, RecoveryFailure{State: RecoveryFailed, Stage: RecoveryLoggingIn, Code: "invalid_password", RetryAction: "manual", ManualAction: "需要更新密码"}); err != nil {
		t.Fatal(err)
	}
	password := "corrected-password"
	if _, err := s.PatchAccountCredentials(ctx, id, CredentialPatch{Password: &password}, true); err != nil {
		t.Fatal(err)
	}
	repair, err := s.ClaimCredentialRepair(ctx, time.Now())
	if err != nil || repair == nil {
		t.Fatalf("claim: %+v %v", repair, err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_repair_completion BEFORE UPDATE OF state ON account_credential_repairs WHEN NEW.state='recovery_queued' BEGIN SELECT RAISE(ABORT,'completion failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryAccountRecoveryForCredentialRepair(ctx, *repair, task.ID); err == nil {
		t.Fatal("handoff ignored repair completion failure")
	}
	failed, _ := s.GetAccountRecoveryTaskByID(ctx, task.ID)
	if failed.State != RecoveryFailed || failed.RetryAction != "manual" {
		t.Fatalf("recovery requeued without consuming repair: %+v", failed)
	}
	if _, err := s.db.Exec(`DROP TRIGGER fail_repair_completion`); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryAccountRecoveryForCredentialRepair(ctx, *repair, task.ID); err != nil {
		t.Fatal(err)
	}
	consumed, _ := s.GetCredentialRepair(ctx, id)
	queued, _ := s.GetAccountRecoveryTaskByID(ctx, task.ID)
	if consumed.State != "recovery_queued" || consumed.RecoveryTaskID != task.ID || queued.State != RecoveryQueued {
		t.Fatalf("incomplete atomic handoff: repair=%+v task=%+v", consumed, queued)
	}
	if allowed, err := s.CredentialRepairAuthorizesRecovery(ctx, id, task.ID); err != nil || !allowed {
		t.Fatalf("bound handoff not authorized: %v", err)
	}
	var otherTaskID int64
	if err := s.db.QueryRow(`INSERT INTO account_recovery_tasks(account_id,source_credential_attempt_id,sub2_account_id,original_schedulable,state,retry_action,created_at,updated_at) SELECT account_id,source_credential_attempt_id,sub2_account_id,original_schedulable,'failed','relogin',created_at,updated_at FROM account_recovery_tasks WHERE id=? RETURNING id`, task.ID).Scan(&otherTaskID); err != nil {
		t.Fatal(err)
	}
	if allowed, err := s.CredentialRepairAuthorizesRecovery(ctx, id, otherTaskID); err != nil || allowed {
		t.Fatalf("handoff authorized another real task with the same account and source version: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if allowed, err := s.CredentialRepairAuthorizesRecovery(ctx, id, task.ID); err != nil || !allowed {
		t.Fatalf("restart lost unconsumed handoff: %v", err)
	}
	credentials, err := s.GetCredentialsByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	_, attempt, err := s.BeginAttempt(ctx, credentials)
	if err != nil {
		t.Fatal(err)
	}
	if allowed, err := s.CredentialRepairAuthorizesRecovery(ctx, id, task.ID); err != nil || allowed {
		t.Fatalf("new login did not atomically consume handoff: %v", err)
	}
	if err := s.FinishAttempt(ctx, attempt.ID, false, nil, &Failure{Code: "rate_limited", Stage: "password", HTTPStatus: 429, Retryable: true}); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	// The requeued recovery failed again before the repair worker's next scan.
	// Its new failure policy must survive both restart and stale handoff calls.
	deadline := time.Now().Add(time.Hour).Truncate(time.Millisecond)
	if _, err := s.RecordAccountRecoveryFailure(ctx, task.ID, RecoveryFailure{State: RecoveryFailed, Stage: RecoveryLoggingIn, Code: "rate_limited", RetryAction: "relogin", NextRetryAt: &deadline}); err != nil {
		t.Fatal(err)
	}
	if claimed, err := s.ClaimCredentialRepair(ctx, time.Now()); err != nil || claimed != nil {
		t.Fatalf("completed edit replayed after restart: %+v %v", claimed, err)
	}
	if err := s.RetryAccountRecoveryForCredentialRepair(ctx, *repair, task.ID); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("consumed revision replay allowed: %v", err)
	}
	failed, _ = s.GetAccountRecoveryTaskByID(ctx, task.ID)
	if failed.State != RecoveryFailed || failed.NextRetryAt == nil || !failed.NextRetryAt.Equal(deadline) {
		t.Fatalf("repair replay bypassed recovery backoff: %+v", failed)
	}
}

func TestCredentialRepairAddsRecoveryTaskBindingToExistingDatabase(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	id := checkTestAccount(t, s, "legacy-repair")
	password := "new-password"
	if _, err := s.PatchAccountCredentials(ctx, id, CredentialPatch{Password: &password}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`ALTER TABLE account_credential_repairs DROP COLUMN recovery_task_id`); err != nil {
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
	repair, err := s.GetCredentialRepair(ctx, id)
	if err != nil || repair.State != "queued" || repair.RecoveryTaskID != 0 {
		t.Fatalf("legacy repair lost in additive migration: %+v %v", repair, err)
	}
}

func TestCredentialRepairHandoffSettlesOnTerminalRecoveryFailure(t *testing.T) {
	for _, state := range []string{"manual", "canceled"} {
		t.Run(state, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			id := checkTestAccount(t, s, "terminal-repair")
			task, _, err := s.CreateOrGetAccountRecoveryTask(ctx, id, 0, 901, true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.RecordAccountRecoveryFailure(ctx, task.ID, RecoveryFailure{State: RecoveryFailed, Stage: RecoveryLoggingIn, Code: "password_rejected", RetryAction: "manual"}); err != nil {
				t.Fatal(err)
			}
			password := "new-password"
			if _, err := s.PatchAccountCredentials(ctx, id, CredentialPatch{Password: &password}, true); err != nil {
				t.Fatal(err)
			}
			repair, err := s.ClaimCredentialRepair(ctx, time.Now())
			if err != nil || repair == nil {
				t.Fatalf("claim: %v", err)
			}
			if err := s.RetryAccountRecoveryForCredentialRepair(ctx, *repair, task.ID); err != nil {
				t.Fatal(err)
			}
			want := "requires_action"
			if state == "canceled" {
				want = "canceled"
				_, err = s.UpdateAccountRecoveryTask(ctx, task.ID, RecoveryCanceled, "人工暂停")
			} else {
				_, err = s.RecordAccountRecoveryFailure(ctx, task.ID, RecoveryFailure{State: RecoveryFailed, Stage: RecoveryValidating, Code: "identity_changed", RetryAction: "manual", Message: "身份已变化", ManualAction: "身份已变化"})
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := s.GetCredentialRepair(ctx, id)
			if err != nil || got.State != want {
				t.Fatalf("terminal task left repair waiting: %+v %v", got, err)
			}
			if allowed, err := s.CredentialRepairAuthorizesRecovery(ctx, id, task.ID); err != nil || allowed {
				t.Fatal("terminal handoff still authorized")
			}
		})
	}
}

func TestImageDirectCredentialRepairTargetsAndLateReceipt(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	request := ImageLoginRequest{RequestKey: "image-login-abe91701-eb72-4fe6-a8d5-bd8361e4dc76", Email: "repair@example.test", Password: "first-password"}
	receipt, _, err := s.SubmitImageLoginRequest(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	mailbox := "https://api.icmail.pro/api/free/v4/getcode?id=fixture@example.test"
	patch := CredentialPatch{EmailCodeURL: &mailbox, ContinuationTarget: "image", ExpectedImageOperationID: receipt.OperationID, ExpectedImageRevision: &receipt.ControlRevision}
	repair, err := s.PatchAccountCredentials(ctx, receipt.AccountID, patch, false)
	if err != nil || repair.State != "image_queued" || repair.ImageTaskID == 0 || repair.ContinuationTarget != "image" {
		t.Fatalf("repair did not enqueue image task: %+v %v", repair, err)
	}
	if _, err = s.PatchAccountCredentials(ctx, receipt.AccountID, patch, false); !errors.Is(err, ErrImageStale) {
		t.Fatalf("stale repair accepted: %v", err)
	}
	if claimed, err := s.ClaimCredentialRepair(ctx, time.Now()); err != nil || claimed != nil {
		t.Fatalf("Sub2 worker claimed image repair: %+v %v", claimed, err)
	}
	login, err := s.ClaimImageTask(ctx, "login")
	if err != nil || login == nil || login.ID != repair.ImageTaskID || login.SourceVersion != 0 || login.InputCredentialRevision != 2 {
		t.Fatalf("wrong image task: %+v %v", login, err)
	}
	if credentials, err := s.GetCredentialsByID(ctx, receipt.AccountID); err != nil || credentials.EmailCodeURL != mailbox || credentials.Password != request.Password {
		t.Fatal("mailbox-only image repair lost the saved credentials")
	}
	if err = s.MarkImageLoginStarted(ctx, *login); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveImageLoginResult(ctx, *login, ImageCredentials{AccessToken: "image-at", RefreshToken: "image-rt", ExpectedEmail: request.Email}); err != nil {
		t.Fatal(err)
	}
	control, err := s.ClaimImageTask(ctx, "control")
	if err != nil || control == nil {
		t.Fatalf("control: %+v %v", control, err)
	}
	if err = s.MarkImageTaskSent(ctx, *control); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.ReconcileImageCredentialRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if waiting, err := s.GetCredentialRepair(ctx, receipt.AccountID); err != nil || waiting.State != "image_waiting_receipt" || waiting.ImageTaskID != login.ID {
		t.Fatalf("restart lost pending repair: %+v %v", waiting, err)
	}
	previous := imageSupplyBindingRow(t, s, ctx, receipt.AccountID).ImageSupply.Revision
	newPassword := "second-corrected-password"
	patch.EmailCodeURL = nil
	patch.Password, patch.ExpectedImageOperationID, patch.ExpectedImageRevision = &newPassword, login.OperationID, &previous
	repair, err = s.PatchAccountCredentials(ctx, receipt.AccountID, patch, false)
	if err != nil || repair.ImageTaskID == login.ID {
		t.Fatalf("new revision did not get a new operation: %+v %v", repair, err)
	}
	user, workspace, plan, quota, checked := "test-web-user", "test-personal-space", "free", 0, time.Now().UTC()
	target := ImageRemoteAccount{SourceInstance: "auth", AccountID: receipt.AccountID, OperationID: control.OperationID, DesiredState: "active", State: "quota_wait", AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision, CredentialRevision: 1, WebUserID: &user, WorkspaceID: &workspace, PlanType: &plan, QuotaRemaining: &quota, CheckedAt: &checked}
	if err = s.ReconcileImageAccount(ctx, "image", target); err != nil {
		t.Fatal(err)
	}
	if err = s.ReconcileImageCredentialRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if latest, _ := s.GetCredentialRepair(ctx, receipt.AccountID); latest.State != "image_queued" || latest.Revision != repair.Revision || latest.ImageTaskID != repair.ImageTaskID {
		t.Fatalf("late acceptance completed a different repair: %+v", latest)
	}
	latest, err := s.ClaimImageTask(ctx, "login")
	if err != nil || latest == nil || latest.ID != repair.ImageTaskID {
		t.Fatalf("replacement login: %+v %v", latest, err)
	}
	if err = s.MarkImageLoginStarted(ctx, *latest); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveImageLoginResult(ctx, *latest, ImageCredentials{AccessToken: "new-image-at", RefreshToken: "new-image-rt", ExpectedEmail: request.Email}); err != nil {
		t.Fatal(err)
	}
	control, err = s.ClaimImageTask(ctx, "control")
	if err != nil || control == nil || control.ID != repair.ImageTaskID {
		t.Fatalf("replacement control: %+v %v", control, err)
	}
	if err = s.MarkImageTaskSent(ctx, *control); err != nil {
		t.Fatal(err)
	}
	target.OperationID, target.AcceptedRevision, target.ActiveRevision, target.CredentialRevision = control.OperationID, control.ManagedRevision, control.ManagedRevision, 2
	if err = s.ReconcileImageAccount(ctx, "image", target); err != nil {
		t.Fatal(err)
	}
	if err = s.ReconcileImageCredentialRepairs(ctx); err != nil {
		t.Fatal(err)
	}
	if completed, err := s.GetCredentialRepair(ctx, receipt.AccountID); err != nil || completed.State != "completed" || completed.ImageTaskID != repair.ImageTaskID {
		t.Fatalf("exact image receipt did not complete repair: %+v %v", completed, err)
	}
	imageSupplyOAuth(t, s, request.Email, "team", "auth-at", "auth-rt")
	if saved, err := s.PatchAccountCredentials(ctx, receipt.AccountID, CredentialPatch{Password: &newPassword, ContinuationTarget: "sub2"}, true); err != nil || saved.State != "queued" || saved.ImageTaskID != 0 {
		t.Fatalf("explicit Sub2 on a dual-purpose account: %+v %v", saved, err)
	}
	if sub2, err := s.ClaimCredentialRepair(ctx, time.Now()); err != nil || sub2 == nil || sub2.ContinuationTarget != "sub2" {
		t.Fatalf("Sub2 did not claim its own edit: %+v %v", sub2, err)
	}
	if next, err := s.ClaimImageTask(ctx, "login"); err != nil || next != nil {
		t.Fatalf("Sub2 edit created image login: %+v %v", next, err)
	}
}
