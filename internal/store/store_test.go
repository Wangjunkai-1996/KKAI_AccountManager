package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dir
}

func TestMigrateDoesNotBackfillUnknownPaidPolicy(t *testing.T) {
	s, dir := testStore(t)
	if _, err := s.db.Exec(`INSERT INTO accounts(email,password_cipher,status,plan_type,sub2_policy,created_at,updated_at)
		VALUES('legacy-paid@example.test',X'01','active','plus','unknown',1,1),
		('legacy-free@example.test',X'01','active','free','unknown',1,1)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	var paid, free string
	if err := reopened.db.QueryRow(`SELECT sub2_policy FROM accounts WHERE email='legacy-paid@example.test'`).Scan(&paid); err != nil {
		t.Fatal(err)
	}
	if err := reopened.db.QueryRow(`SELECT sub2_policy FROM accounts WHERE email='legacy-free@example.test'`).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if paid != Sub2PolicyUnknown || free != Sub2PolicyUnknown {
		t.Fatalf("migration policies paid=%q free=%q", paid, free)
	}
}

func TestDeleteAccountByIDRejectsBusy(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	a, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "busy@example.test", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteAccountByID(ctx, a.ID); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("delete active login = %v", err)
	}
	if err = s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "plus", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil); err != nil {
		t.Fatal(err)
	}
	// The attempt still owns its lock until Release, even after persistence.
	if err = s.DeleteAccountByID(ctx, a.ID); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("delete unreleased login = %v", err)
	}
	attempt.Release()
	task, _, err := s.CreateOrGetSub2Import(ctx, "test", a.ID, "busy-op", "busy-key", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"queued", "sending", "confirming", "unknown"} {
		if err = s.UpdateSub2Import(ctx, task.ID, state, false, 0, ""); err != nil {
			t.Fatal(err)
		}
		if err = s.DeleteAccountByID(ctx, a.ID); !errors.Is(err, ErrAccountBusy) {
			t.Fatalf("delete %s import = %v", state, err)
		}
	}
	if err = s.UpdateSub2Import(ctx, task.ID, "failed", false, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteAccountByID(ctx, a.ID); err != nil {
		t.Fatalf("delete finished work = %v", err)
	}
}

func TestDeleteAccountByIDRemovesOnlySelectedIdentity(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	id := checkTestAccount(t, s, "delete")
	batch := checkTestBatch(t, s, "delete-history", 1, id)
	work := checkTestClaim(t, s)
	if err := s.DeleteAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	imports, err := s.ListSub2ImportStatuses(ctx)
	if err != nil || len(imports) != 0 {
		t.Fatalf("retained local import snapshots: %+v, %v", imports, err)
	}
	attempts, err := s.ListAttempts(ctx, "delete@example.test", 100)
	if err != nil || len(attempts) != 0 {
		t.Fatalf("retained attempts: %+v, %v", attempts, err)
	}
	replacement, err := s.UpsertCredentials(ctx, Credentials{Email: "delete@example.test", Password: "replacement"})
	if err != nil || replacement.ID == id {
		t.Fatalf("replacement = %+v, %v", replacement, err)
	}
	if err = s.DeleteAccountByID(ctx, id); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("stale delete = %v", err)
	}
	if _, _, err = s.BeginAttempt(ctx, Credentials{Email: replacement.Email, Password: "stale", ExistingAccountID: id}); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("stale login = %v", err)
	}
	if _, _, err = s.CreateOrGetSub2Import(ctx, "test", id, "stale-op", "stale-key", []byte(`{}`)); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("stale import = %v", err)
	}
	credentials, err := s.GetCredentialsByID(ctx, replacement.ID)
	if err != nil || credentials.Password != "replacement" {
		t.Fatalf("replacement credentials changed: %+v, %v", credentials, err)
	}
	if _, err = s.FinishAccountCheck(ctx, work.Check.ID, AccountCheckResult{Outcome: "ok"}); err != nil {
		t.Fatal(err)
	}
	_, checks, err := s.GetAccountCheckBatch(ctx, batch.ID)
	if err != nil || len(checks) != 1 || checks[0].AccountID != nil || checks[0].Freshness != "account_removed" {
		t.Fatalf("deleted account check evidence = %+v, %v", checks, err)
	}
}

func TestDeleteAccountByIDConcurrentWork(t *testing.T) {
	for _, operation := range []string{"login", "import"} {
		t.Run(operation, func(t *testing.T) {
			s, _ := testStore(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for i := 0; i < 20; i++ {
				a, err := s.UpsertCredentials(ctx, Credentials{Email: "concurrent@example.test", Password: "pw"})
				if err != nil {
					t.Fatal(err)
				}
				if operation == "import" {
					seed, seedErr := s.StartAttempt(ctx, a.Email)
					if seedErr != nil {
						t.Fatal(seedErr)
					}
					if seedErr = s.FinishAttempt(ctx, seed.ID, true, &Result{PlanType: "plus", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil); seedErr != nil {
						t.Fatal(seedErr)
					}
					seed.Release()
				}
				var deleted, started error
				var attempt Attempt
				var task Sub2Import
				var wg sync.WaitGroup
				gate := make(chan struct{})
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-gate
					deleted = s.DeleteAccountByID(ctx, a.ID)
				}()
				go func() {
					defer wg.Done()
					<-gate
					if operation == "login" {
						_, attempt, started = s.BeginAttempt(ctx, Credentials{Email: a.Email, Password: "pw", ExistingAccountID: a.ID})
					} else {
						task, _, started = s.CreateOrGetSub2Import(ctx, "test", a.ID, "concurrent-op", "concurrent-key", []byte(`{}`))
					}
				}()
				close(gate)
				wg.Wait()
				if started == nil {
					if !errors.Is(deleted, ErrAccountBusy) {
						t.Fatalf("started work but delete = %v", deleted)
					}
					if operation == "login" {
						if err = s.FinishAttempt(ctx, attempt.ID, false, nil, nil); err != nil {
							t.Fatal(err)
						}
						attempt.Release()
					} else if err = s.UpdateSub2Import(ctx, task.ID, "failed", false, 0, ""); err != nil {
						t.Fatal(err)
					}
					if err = s.DeleteAccountByID(ctx, a.ID); err != nil {
						t.Fatal(err)
					}
				} else if deleted != nil || !errors.Is(started, ErrAccountNotFound) {
					t.Fatalf("delete=%v, start=%v", deleted, started)
				}
			}
		})
	}
}

func TestCredentialsAreEncryptedAndRoundTrip(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	const emailCodeURL = "https://api.icmail.pro/api/free/v4/getcode?id=fixture@example.test"
	account, err := s.UpsertCredentials(ctx, Credentials{Email: "User@Example.com", Password: "pw-do-not-store", TOTPSecret: "totp-secret", EmailCodeURL: emailCodeURL, Proxy: "http://user:pass@proxy"})
	if err != nil {
		t.Fatal(err)
	}
	if account.Email != "user@example.com" || account.Status != "new" {
		t.Fatalf("account = %+v", account)
	}
	got, err := s.GetCredentials(ctx, "USER@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got.Password != "pw-do-not-store" || got.TOTPSecret != "totp-secret" || got.EmailCodeURL != emailCodeURL || got.Proxy == "" {
		t.Fatalf("credentials did not round-trip: %+v", got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "accounts.db"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "pw-do-not-store") || strings.Contains(string(raw), "totp-secret") || strings.Contains(string(raw), emailCodeURL) {
		t.Fatal("plaintext secret found in sqlite database")
	}
	info, err := os.Stat(filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("key mode = %o, want 600", info.Mode().Perm())
	}
}

func TestWrongKeyCannotOpenExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key")
	s, err := Open(dbPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	wrongKey := filepath.Join(dir, "wrong.key")
	if err := os.WriteFile(wrongKey, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dbPath, wrongKey); err == nil {
		t.Fatal("database opened with a different encryption key")
	}
}

func TestWrongKeyLeavesDatabaseUnchanged(t *testing.T) {
	s, dir := testStore(t)
	dbPath, keyPath := filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key")
	if _, err := s.db.Exec(`DROP INDEX sub2_imports_state_updated;
		INSERT INTO accounts(id,email,password_cipher,plan_type,last_success_at,created_at,updated_at)
			VALUES(1,'legacy@example.test',X'01','plus',2,1,2);
		INSERT INTO login_attempts(account_id,status,started_at,finished_at) VALUES(1,'success',1,2);
		PRAGMA journal_mode=DELETE;`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertState := func(db *sql.DB, wantMode string, wantIndex int, wantSource sql.NullString) {
		t.Helper()
		var mode string
		var index int
		var source sql.NullString
		if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name='sub2_imports_state_updated'`).Scan(&index); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT observation_source FROM login_attempts WHERE account_id=1`).Scan(&source); err != nil {
			t.Fatal(err)
		}
		if mode != wantMode || index != wantIndex || source != wantSource {
			t.Fatalf("journal mode=%q index count=%d observation source=%+v, want %q, %d, %+v", mode, index, source, wantMode, wantIndex, wantSource)
		}
	}
	wrongKey := filepath.Join(dir, "wrong.key")
	if err := os.WriteFile(wrongKey, []byte(strings.Repeat("x", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dbPath, wrongKey); err == nil || !strings.Contains(err.Error(), "key does not match") {
		t.Fatalf("open with wrong key: %v", err)
	}
	probe, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = probe.Close() })
	assertState(probe, "delete", 0, sql.NullString{})
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dbPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	assertState(reopened.db.DB, "wal", 1, sql.NullString{String: "legacy_oauth_login", Valid: true})
}

func TestOpenWithMissingEncryptionMarker(t *testing.T) {
	for _, tc := range []struct{ name, prepare string }{
		{"new_database", ""},
		{"no_table", `DROP TABLE store_meta`},
		{"no_marker", `DELETE FROM store_meta WHERE key='encryption_check'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			dbPath, keyPath := filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key")
			ctx := context.Background()
			fixture := Credentials{Email: "legacy@example.test", Password: "fixture-legacy-password"}
			if tc.prepare != "" {
				s, err := Open(dbPath, keyPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				if _, err := s.UpsertCredentials(ctx, fixture); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(tc.prepare); err != nil {
					t.Fatal(err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				s, err := Open(dbPath, keyPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				var sealed []byte
				if err := s.db.QueryRow(`SELECT value_cipher FROM store_meta WHERE key='encryption_check'`).Scan(&sealed); err != nil {
					t.Fatal(err)
				}
				if marker, err := s.open(sealed); err != nil || marker != encryptionCheckMarker {
					t.Fatalf("could not decrypt the initialized key check: %v", err)
				}
				if tc.prepare != "" {
					if got, err := s.GetCredentials(ctx, fixture.Email); err != nil || got.Password != fixture.Password {
						t.Fatalf("could not read the legacy credential with the original key: %v", err)
					}
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestOpenRejectsUnreadableEncryptionMarker(t *testing.T) {
	for _, tc := range []struct{ name, prepare, wantErr string }{
		{"bad_ciphertext", `UPDATE store_meta SET value_cipher=X'00' WHERE key='encryption_check'`, "key does not match"},
		{"bad_column", `ALTER TABLE store_meta RENAME COLUMN value_cipher TO damaged_cipher`, "read encryption key check"},
		{"not_a_table", `DROP TABLE store_meta; CREATE VIEW store_meta AS SELECT '' AS key, X'' AS value_cipher`, "invalid encryption key check table"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := testStore(t)
			if _, err := s.db.Exec(`DROP INDEX sub2_imports_state_updated; ` + tc.prepare); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			dbPath, keyPath := filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key")
			if _, err := Open(dbPath, keyPath); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("could not verify rejection of unreadable key check: %v", err)
			}
			probe, err := sql.Open("sqlite", dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close()
			var indexCount int
			if err := probe.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name='sub2_imports_state_updated'`).Scan(&indexCount); err != nil {
				t.Fatal(err)
			}
			if indexCount != 0 {
				t.Fatalf("startup changed indexes before rejecting the invalid key check")
			}
		})
	}
}

func TestAttemptHistoryBusySuccessAndFailure(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	if _, err := s.UpsertCredentials(ctx, Credentials{Email: "a@example.com", Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "a@example.com", Password: "pw2"})
	if err != nil {
		t.Fatal(err)
	}
	if account.Status != "running" {
		t.Fatalf("status = %q, want running", account.Status)
	}
	if _, err := s.StartAttempt(ctx, "a@example.com"); !errors.Is(err, ErrAccountBusy) {
		t.Fatalf("busy error = %v", err)
	}
	if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{AccessToken: "access", RefreshToken: "refresh", PlanType: "plus", ExpiresAt: 123}, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	account, err = s.GetAccount(ctx, "a@example.com")
	if err != nil || account.Status != "active" || account.PlanType != "plus" || account.LastSuccessAt.IsZero() || account.LastAttemptAt.IsZero() {
		t.Fatalf("successful account = %+v, err=%v", account, err)
	}

	attempt, err = s.StartAttempt(ctx, "a@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, attempt.ID, false, nil, &Failure{Stage: "network", Code: "upstream_timeout", Message: "connection timeout", Retryable: true}); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	account, err = s.GetAccount(ctx, "a@example.com")
	if err != nil || account.Status != "failed" || account.LastErrorCode != "upstream_timeout" || account.LastSuccessAt.IsZero() {
		t.Fatalf("failed account = %+v, err=%v", account, err)
	}
	history, err := s.ListAttempts(ctx, "a@example.com", 10)
	if err != nil || len(history) != 2 || history[0].Status != "failed" || history[1].Status != "success" {
		t.Fatalf("history = %+v, err=%v", history, err)
	}
}

func TestDeletedAccountRetainsOnlySafeHistoryAndDeactivatedIsRetained(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	for _, scenario := range []struct {
		name, email, code, status string
	}{
		{name: "deactivated", email: "deactivated@example.com", code: "account_deactivated", status: "deactivated"},
		{name: "deleted", email: "deleted@example.com", code: "account_deleted", status: "deleted"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if _, err := s.UpsertCredentials(ctx, Credentials{Email: scenario.email, Password: "pw", TOTPSecret: "totp", Proxy: "http://proxy"}); err != nil {
				t.Fatal(err)
			}
			attempt, err := s.StartAttempt(ctx, scenario.email)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.FinishAttempt(ctx, attempt.ID, false, nil, &Failure{Code: scenario.code, AccountStatus: scenario.status}); err != nil {
				t.Fatal(err)
			}
			attempt.Release()
			account, err := s.GetAccount(ctx, scenario.email)
			if err != nil || account.Status != scenario.status || !account.IsOfficialUnavailable() {
				t.Fatalf("official tombstone = %+v, err=%v", account, err)
			}
			var events int
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM account_lifecycle_events WHERE account_id=? AND status=? AND code=? AND source='official'`, account.ID, scenario.status, scenario.code).Scan(&events); err != nil || events != 1 {
				t.Fatalf("lifecycle audit count=%d err=%v", events, err)
			}
			if _, err := s.StartAttempt(ctx, scenario.email); !errors.Is(err, ErrAccountOfficialUnavailable) {
				t.Fatalf("official account accepted new login: %v", err)
			}
			var attemptStatus, code string
			if err := s.db.QueryRowContext(ctx, `SELECT status,error_code FROM login_attempts WHERE account_id=? AND id=?`, account.ID, attempt.ID).Scan(&attemptStatus, &code); err != nil || attemptStatus != "failed" || code != scenario.code {
				t.Fatalf("retained attempt = %s/%s, err=%v", attemptStatus, code, err)
			}
		})
	}
	deleted, err := s.GetAccount(ctx, "deleted@example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`UPDATE accounts SET access_token_cipher=X'01',refresh_token_cipher=X'02',expires_at=123 WHERE id=?`,
		`INSERT INTO account_recovery_tasks(account_id,sub2_account_id,state,created_at,updated_at) VALUES(?,42,'queued',1,1)`,
		`INSERT INTO account_deliveries(account_id,credential_version,destination_key,state,created_at,updated_at) VALUES(?,1,'test','queued',1,1)`,
		`INSERT INTO account_credential_repairs(account_id,state,updated_at) VALUES(?,'queued',1)`,
	} {
		if _, err := s.db.ExecContext(ctx, query, deleted.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.FinalizeDeletedAccount(ctx, deleted.ID); err != nil {
		t.Fatal(err)
	}
	retained, err := s.GetAccount(ctx, "deleted@example.com")
	if err != nil || retained.ID != deleted.ID || retained.Status != "deleted" || retained.AttemptCount != deleted.AttemptCount {
		t.Fatalf("retained deleted account = %+v, err=%v", retained, err)
	}
	var cleared bool
	if err := s.db.QueryRowContext(ctx, `SELECT length(password_cipher)=0 AND totp_cipher IS NULL AND proxy_cipher IS NULL AND access_token_cipher IS NULL AND refresh_token_cipher IS NULL AND expires_at=0 FROM accounts WHERE id=?`, deleted.ID).Scan(&cleared); err != nil || !cleared {
		t.Fatalf("deleted credentials were not cleared: %v", err)
	}
	for _, table := range []string{"account_recovery_tasks", "account_deliveries", "account_credential_repairs"} {
		var count int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table+` WHERE account_id=? AND state='canceled'`, deleted.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("canceled work in %s: count=%d", table, count)
		}
	}
	if _, _, err := s.GetOAuthResultByID(ctx, deleted.ID); !errors.Is(err, ErrAccountOfficialUnavailable) {
		t.Fatalf("deleted account OAuth lookup = %v", err)
	}
	if _, err := s.GetAccountByID(ctx, deleted.ID); err != nil {
		t.Fatalf("official tombstone was removed: %v", err)
	}
}

func TestRecoverInterrupted(t *testing.T) {
	dir := t.TempDir()
	dbPath, keyPath := filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key")
	s, err := Open(dbPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertCredentials(context.Background(), Credentials{Email: "crash@example.com", Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	attempt, err := s.StartAttempt(context.Background(), "crash@example.com")
	if err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dbPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	account, err := s.GetAccount(context.Background(), "crash@example.com")
	if err != nil || account.Status != "interrupted" {
		t.Fatalf("recovered account = %+v, err=%v", account, err)
	}
}

func TestOAuthResultAndSub2ImportTaskRoundTrip(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	if _, err := s.UpsertCredentials(ctx, Credentials{Email: "oauth@example.com", Password: "pw"}); err != nil {
		t.Fatal(err)
	}
	attempt, err := s.StartAttempt(ctx, "oauth@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{AccessToken: "at-secret", RefreshToken: "rt-secret", ChatGPTAccountID: "acct-1", OrganizationID: "org-1", PlanType: "plus", ExpiresAt: 123}, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	account, err := s.GetAccount(ctx, "oauth@example.com")
	if err != nil {
		t.Fatal(err)
	}
	email, result, err := s.GetOAuthResultByID(ctx, account.ID)
	if err != nil || email != "oauth@example.com" || result.AccessToken != "at-secret" || result.RefreshToken != "rt-secret" {
		t.Fatalf("oauth result = email=%q result=%+v err=%v", email, result, err)
	}
	task, inserted, err := s.CreateOrGetSub2Import(ctx, "sub2-test", account.ID, "op-1", "idem-1", []byte(`{"data":{}}`))
	if err != nil || !inserted || task.State != "queued" {
		t.Fatalf("created task = %+v inserted=%v err=%v", task, inserted, err)
	}
	same, inserted, err := s.CreateOrGetSub2Import(ctx, "sub2-test", account.ID, "op-2", "idem-2", []byte(`{"different":true}`))
	if err != nil || inserted || same.ID != task.ID || same.OperationID != "op-1" {
		t.Fatalf("duplicate task = %+v inserted=%v err=%v", same, inserted, err)
	}
	payload, err := s.GetSub2ImportPayload(ctx, task.ID)
	if err != nil || string(payload) != `{"data":{}}` {
		t.Fatalf("payload = %q err=%v", payload, err)
	}
	if err := s.MarkSub2ImportSending(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
