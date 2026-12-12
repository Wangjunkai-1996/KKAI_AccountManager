package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestImageLoginRejectionRetiresCurrentAccount(t *testing.T) {
	for _, scenario := range []string{"automatic", "direct", "direct_bound", "double_challenge", "new_success", "changed_input", "replaced_binding", "rate_limit", "retryable", "wrong_stage"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			var s *Store
			var a Account
			var binding Sub2Import
			if scenario == "automatic" {
				s, ctx, a = imageSupplyConfigured(t, true)
			} else {
				s, _ = testStore(t)
				if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
					t.Fatal(err)
				}
				request := ImageLoginRequest{RequestKey: "image-login-745558f2-41b7-4fec-845e-87da4c46549a", Email: "direct-rejected@example.test", Password: "fixture-password"}
				if scenario == "direct_bound" || scenario == "double_challenge" || scenario == "replaced_binding" {
					account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: request.Email, Password: request.Password})
					if err != nil {
						t.Fatal(err)
					}
					err = s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "plus", ChatGPTAccountID: "workspace", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil)
					attempt.Release()
					if err != nil {
						t.Fatal(err)
					}
					binding = bindLifecycleAccount(t, s, account.Email)
				}
				receipt, _, err := s.SubmitImageLoginRequest(ctx, request)
				if err != nil {
					t.Fatal(err)
				}
				a, err = s.GetAccountByID(ctx, receipt.AccountID)
				if err != nil {
					t.Fatal(err)
				}
			}
			task, err := s.ClaimImageTask(ctx, "login")
			if err != nil || task == nil || task.AccountID != a.ID {
				t.Fatalf("claim: %+v %v", task, err)
			}
			if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
				t.Fatal(err)
			}
			failure := Failure{Code: "totp_rejected", Stage: "mfa", HTTPStatus: 403}
			switch scenario {
			case "double_challenge":
				failure = Failure{Code: "cloudflare_challenge", Stage: "challenge", HTTPStatus: 403, Retryable: true}
				if err = s.RecordImageLoginFailure(ctx, *task, failure); err != nil {
					t.Fatal(err)
				}
				if err = s.SettleImageTask(ctx, *task, "retry_wait", "challenge", nil); err != nil {
					t.Fatal(err)
				}
				retry := directImageClaim(t, s, ctx, "login")
				if retry.ID != task.ID || retry.Attempts != 1 {
					t.Fatalf("expected the same operation for its second attempt: %+v", retry)
				}
				task = &retry
				if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
					t.Fatal(err)
				}
			case "new_success":
				_, err = s.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at,finished_at) VALUES(?,'success',1,1)`, a.ID)
			case "changed_input":
				_, err = s.db.Exec(`UPDATE accounts SET login_credentials_revision=login_credentials_revision+1 WHERE id=?`, a.ID)
			case "replaced_binding":
				_, err = s.db.Exec(`UPDATE sub2_imports SET operation_id='replacement' WHERE id=?`, binding.ID)
			case "rate_limit":
				failure.HTTPStatus = 429
			case "retryable":
				failure.Retryable = true
			case "wrong_stage":
				failure.Stage = "proxy"
			}
			if err != nil {
				t.Fatal(err)
			}
			err = s.RecordImageLoginFailure(ctx, *task, failure)
			stale := scenario == "new_success" || scenario == "changed_input"
			if stale && !errors.Is(err, ErrImageStale) || !stale && err != nil {
				t.Fatalf("failure result: %v", err)
			}
			account, err := s.GetAccountByID(ctx, a.ID)
			retired := scenario == "automatic" || scenario == "direct" || scenario == "direct_bound" || scenario == "double_challenge" || scenario == "replaced_binding"
			if err != nil || account.IsTerminalUnavailable() != retired || account.IsOfficialUnavailable() {
				t.Fatalf("retirement: status=%s policy=%s %v", account.Status, account.Sub2Policy, err)
			}
			if binding.ID > 0 {
				latest, err := s.GetSub2ImportByID(ctx, binding.ID)
				if err != nil {
					t.Fatal(err)
				}
				allowed, err := s.HasDiscardedSub2CleanupEvidence(ctx, latest)
				if err != nil || allowed != (scenario == "direct_bound") {
					t.Fatalf("remote cleanup grant: %t %v", allowed, err)
				}
			}
			if retired {
				control, err := s.ClaimImageTask(ctx, "control")
				if err != nil || control == nil || control.AccountID != a.ID || control.DesiredState != "removed" || !control.Permanent {
					t.Fatalf("missing image removal: %+v %v", control, err)
				}
				if err := s.RecordImageLoginFailure(ctx, *task, failure); !errors.Is(err, ErrImageStale) {
					t.Fatalf("stale replay: %v", err)
				}
			}
		})
	}
}

func TestRetireImageLoginAccount(t *testing.T) {
	s, ctx, a := imageSupplyConfigured(t, true)
	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim: %v", err)
	}
	if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
		t.Fatal(err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, a.Email, "account_unavailable", 403); !errors.Is(err, ErrImageInvalid) {
		t.Fatalf("generic code: %v", err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, "other@example.test", "account_deactivated", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("wrong email: %v", err)
	}
	stale := *task
	stale.ClaimGeneration++
	if err = s.RetireImageLoginAccount(ctx, stale, a.Email, "account_deactivated", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("old claim: %v", err)
	}
	stale = *task
	stale.SourceVersion--
	if err = s.RetireImageLoginAccount(ctx, stale, a.Email, "account_deactivated", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("old version: %v", err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, a.Email, "deleted_or_deactivated", 403); err != nil {
		t.Fatal(err)
	}
	account, err := s.GetAccountByID(ctx, a.ID)
	if err != nil || !account.IsOfficialUnavailable() {
		t.Fatalf("expected retired: %v", err)
	}
	control, err := s.ClaimImageTask(ctx, "control")
	if err != nil || control == nil || control.AccountID != a.ID || control.DesiredState != "removed" || !control.Permanent {
		t.Fatalf("missing permanent removal: %+v, %v", control, err)
	}
	var count int
	if err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_lifecycle_events WHERE account_id=? AND code='deleted_or_deactivated'
 AND source='official' AND http_status=403 AND dedupe_key=?`, a.ID, "image-login-terminal:"+task.OperationID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("expected one audited event, count=%d, err=%v", count, err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, a.Email, "deleted_or_deactivated", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("replay: %v", err)
	}
}

func TestImageDirectTargetTerminalChecksInstalledIdentityAndRevision(t *testing.T) {
	for _, check := range []struct {
		name   string
		modify func(*ImageRemoteAccount)
		retire bool
	}{
		{name: "matching", retire: true},
		{name: "different_workspace", modify: func(row *ImageRemoteAccount) { workspace := "other-workspace"; row.WorkspaceID = &workspace }},
		{name: "different_user", modify: func(row *ImageRemoteAccount) {
			user := "other-user"
			row.Observation.ObservedWebUserID = &user
		}},
		{name: "old_credential", modify: func(row *ImageRemoteAccount) { row.Observation.CredentialRevision-- }},
		{name: "old_management", modify: func(row *ImageRemoteAccount) { row.Observation.ManagedRevision-- }},
		{name: "non_personal_endpoint", modify: func(row *ImageRemoteAccount) {
			endpoint := "download"
			row.Observation.SourceEndpoint = &endpoint
		}},
		{name: "later_ordinary_success"},
	} {
		t.Run(check.name, func(t *testing.T) {
			s, _ := testStore(t)
			ctx := context.Background()
			if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
				t.Fatal(err)
			}
			request := ImageLoginRequest{RequestKey: "image-login-1792817a-4a36-4b70-bc6c-125dd39075f3", Email: "terminal-receipt@example.test", Password: "test-password"}
			receipt, _, err := s.SubmitImageLoginRequest(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			task, err := s.ClaimImageTask(ctx, "login")
			if err != nil || task == nil || task.SourceVersion != 0 {
				t.Fatalf("direct login: %+v %v", task, err)
			}
			if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
				t.Fatal(err)
			}
			if err = s.SaveImageLoginResult(ctx, *task, ImageCredentials{AccessToken: "test-at", RefreshToken: "test-rt", ExpectedEmail: request.Email}); err != nil {
				t.Fatal(err)
			}
			control, err := s.ClaimImageTask(ctx, "control")
			if err != nil || control == nil {
				t.Fatalf("control: %+v %v", control, err)
			}
			if err := s.MarkImageTaskSent(ctx, *control); err != nil {
				t.Fatal(err)
			}
			user, workspace, plan, checked, quota := "web-user", "personal-workspace", "free", time.Now().UTC(), 1
			row := ImageRemoteAccount{AccountID: receipt.AccountID, SourceInstance: "auth", OperationID: control.OperationID, DesiredState: "active", State: "ready", AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision, CredentialRevision: 2, WebUserID: &user, WorkspaceID: &workspace, PlanType: &plan, QuotaRemaining: &quota, CheckedAt: &checked}
			if err = s.ReconcileImageAccount(ctx, "image", row); err != nil {
				t.Fatal(err)
			}
			if check.name == "later_ordinary_success" {
				imageSupplyOAuth(t, s, request.Email, "team", "ordinary-at", "ordinary-rt")
			}
			endpoint := "web_me"
			row.Observation = &ImageObservation{ID: "terminal-observation", Kind: "official_terminal", Code: "account_deactivated", SourceEndpoint: &endpoint, ObservedWebUserID: &user, ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision, CheckedAt: checked}
			row.State, row.TerminalBlocked, row.QuotaRemaining = "removed", true, nil
			if check.modify != nil {
				check.modify(&row)
			}
			// A second poll must not turn its previously rejected evidence
			// into proof that the identity was successfully installed.
			for range 2 {
				if err = s.ReconcileImageAccount(ctx, "image", row); err != nil {
					t.Fatal(err)
				}
			}
			account, err := s.GetAccountByID(ctx, receipt.AccountID)
			if err != nil || account.IsOfficialUnavailable() != check.retire {
				t.Fatalf("wrong terminal outcome: status=%q err=%v", account.Status, err)
			}
			var barrier bool
			if err := s.db.QueryRowContext(ctx, `SELECT terminal_blocked FROM image_bindings WHERE auth_account_id=?`, receipt.AccountID).Scan(&barrier); err != nil || !barrier {
				t.Fatalf("target terminal barrier was lost: %v", err)
			}
			if !check.retire {
				if credentials, err := s.GetCredentialsByID(ctx, receipt.AccountID); err != nil || credentials.Password == "" {
					t.Fatalf("unconfirmed target proof cleared local login material: %v", err)
				}
			}
		})
	}
}

func TestImageDirectTerminalRequiresCurrentInputWithoutOrdinaryHistory(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	req := ImageLoginRequest{RequestKey: "image-login-745558f2-41b7-4fec-845e-87da4c46549a", Email: "terminal@example.test", Password: "first-password"}
	receipt, _, err := s.SubmitImageLoginRequest(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil || task.SourceVersion != 0 || task.InputCredentialRevision != 1 {
		t.Fatalf("zero ordinary history should still allow a browser task: %+v %v", task, err)
	}
	if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
		t.Fatal(err)
	}
	stale := *task
	stale.InputCredentialRevision--
	if err = s.RetireImageLoginAccount(ctx, stale, req.Email, "account_deleted", 403); !errors.Is(err, ErrImageStale) {
		t.Fatalf("stale input retired account: %v", err)
	}
	if err = s.RetireImageLoginAccount(ctx, *task, req.Email, "account_deleted", 403); err != nil {
		t.Fatal(err)
	}
	history, err := s.GetImageOperationHistory(ctx, receipt.OperationID)
	if err != nil || history == nil || history.TaskReason == nil || *history.TaskReason != "account_deleted" || !history.Superseded {
		t.Fatalf("terminal reason was lost when removal superseded login: %+v %v", history, err)
	}
	var revision, passwordLength, ordinaryHistory int64
	if err = s.db.QueryRowContext(ctx, `SELECT login_credentials_revision,length(password_cipher),(SELECT COUNT(*) FROM login_attempts WHERE account_id=?) FROM accounts WHERE id=?`, receipt.AccountID, receipt.AccountID).Scan(&revision, &passwordLength, &ordinaryHistory); err != nil || revision != 2 || passwordLength != 0 || ordinaryHistory != 0 {
		t.Fatalf("unexpected terminal account revision=%d password length=%d ordinary history=%d err=%v", revision, passwordLength, ordinaryHistory, err)
	}
	if err = s.convergeTerminalCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRowContext(ctx, `SELECT login_credentials_revision FROM accounts WHERE id=?`, receipt.AccountID).Scan(&revision); err != nil || revision != 2 {
		t.Fatalf("repeated terminal cleanup advanced revision: %d %v", revision, err)
	}
}
