package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Exercise the offline Python entry point against Go's real schema and
// encryption, including the startup lifecycle and cleanup migrations.
func TestWorkspaceMigrationRestartAndReceipt(t *testing.T) {
	s, dir := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const email = "migration-fixture@example.test"
	account, paid, err := s.BeginAttempt(ctx, Credentials{Email: email, Password: "local-fixture-password", TOTPSecret: "local-fixture-totp"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.FinishAttempt(ctx, paid.ID, true, &Result{AccessToken: "test-access", RefreshToken: "test-refresh", PlanType: "team", ChatGPTAccountID: "fixture-workspace"}, nil); err != nil {
		t.Fatal(err)
	}
	paid.Release()
	original := bindLifecycleAccount(t, s, email)
	binding, err := s.GetSub2ImportByID(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	runSQL := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	runSQL(`INSERT INTO login_attempts(account_id,status,stage,error_code,http_status,started_at,finished_at)
                VALUES(?,'failed','callback','payment_required',402,?,?)`, account.ID, now, now)
	runSQL(`INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at)
                SELECT account_id,?,'official','deactivated',error_code,'login_attempt:'||id,finished_at
                FROM login_attempts WHERE account_id=? AND status='failed'`, email, account.ID)
	runSQL(`INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at)
                VALUES(?,?,'cleanup_authorization','deactivated','payment_required',?,?)`, account.ID, email,
		fmt.Sprintf("sub2-official:%d:%d:%d:%s", binding.ID, binding.Sub2AccountID, binding.CredentialVersion, binding.OperationID), now)
	runSQL(`UPDATE accounts SET status='deactivated',sub2_policy='official_unavailable' WHERE id=?`, account.ID)
	runSQL(`UPDATE sub2_imports SET state='cleanup_pending' WHERE id=?`, binding.ID)
	runSQL(`INSERT INTO account_recovery_tasks(account_id,source_credential_attempt_id,sub2_account_id,destination_key,state,created_at,updated_at)
                VALUES(?,?,?,'test','queued',?,?)`, account.ID, paid.ID, binding.Sub2AccountID, now*1000, now*1000)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "accounts.db")
	keyPath := filepath.Join(dir, "secret.key")
	preview := filepath.Join(dir, "preview.json")
	backup := filepath.Join(dir, "backup.db")
	receipt := filepath.Join(dir, "receipt.json")
	script := filepath.Join("..", "..", "scripts", "auth-reclassify-workspace-events.py")
	runCLI := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "python3", append([]string{"-B", script, "--db", dbPath}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("migration failed: %v\n%s", err, out)
		}
	}
	runCLI("--preview", preview)
	apply := []string{"--apply", preview, "--backup", backup, "--receipt", receipt}
	runCLI(apply...)
	firstReceipt, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Counts struct {
			Correct  int
			Isolated int `json:"isolate_bindings"`
		}
	}
	if err := json.Unmarshal(firstReceipt, &report); err != nil || report.Counts.Correct != 1 || report.Counts.Isolated != 1 {
		t.Fatalf("unexpected correction counts %+v err=%v", report.Counts, err)
	}
	for i := 0; i < 2; i++ {
		db, err := Open(dbPath, keyPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		a, err := db.GetAccountByID(ctx, account.ID)
		if err != nil || a.Status != "failed" || a.Sub2Policy != Sub2PolicyUnknown {
			t.Fatalf("restart %d account state=%s/%s err=%v", i+1, a.Status, a.Sub2Policy, err)
		}
		got, err := db.GetCredentialsByID(ctx, account.ID)
		if err != nil || got.Password != "local-fixture-password" || got.TOTPSecret != "local-fixture-totp" {
			t.Fatalf("restart %d lost saved login data; err=%v", i+1, err)
		}
		_, oauth, err := db.GetOAuthResultByID(ctx, account.ID)
		if err != nil || oauth.AccessToken != "test-access" || oauth.RefreshToken != "test-refresh" {
			t.Fatalf("restart %d lost saved OAuth data; err=%v", i+1, err)
		}
		assertLifecycleBinding(t, db, binding.ID, Sub2CleanupQuarantined, binding.CredentialVersion)
		var state string
		var events, corrections, episodes, receipts int
		err = db.db.QueryRowContext(ctx, `SELECT (SELECT state FROM account_recovery_tasks WHERE account_id=?),
			(SELECT count(*) FROM account_lifecycle_events WHERE account_id=?),
			(SELECT count(*) FROM account_lifecycle_events WHERE source='workspace_correction'),
			(SELECT count(*) FROM account_lifecycle_events WHERE source='workspace_issue'),
			(SELECT count(*) FROM workspace_reclassification_runs)`, account.ID, account.ID).Scan(&state, &events, &corrections, &episodes, &receipts)
		if err != nil || state != RecoveryCanceled || events != 5 || corrections != 2 || episodes != 1 || receipts != 1 {
			t.Fatalf("restart %d state=%s events=%d corrections=%d episodes=%d receipts=%d err=%v", i+1, state, events, corrections, episodes, receipts, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := os.Remove(receipt); err != nil {
				t.Fatal(err)
			}
			runCLI(apply...)
			replayed, err := os.ReadFile(receipt)
			if err != nil || !bytes.Equal(firstReceipt, replayed) {
				t.Fatalf("receipt replay mismatch; err=%v", err)
			}
		}
	}
}
