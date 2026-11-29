package store

import (
	"context"
	"testing"
)

func quarantinedBindingFixture(t *testing.T, plan string) (*Store, Sub2Import, int64) {
	t.Helper()
	ctx := context.Background()
	s, _ := testStore(t)
	const email = "quarantined@example.test"
	newLifecycleAccount(t, s, email)
	finishLifecycleLogin(t, s, email, "team")
	old := bindLifecycleAccount(t, s, email)
	if _, err := s.db.Exec("UPDATE login_attempts SET chatgpt_account_id='old-workspace' WHERE id=?", old.CredentialVersion); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE sub2_imports SET state='cleanup_quarantined' WHERE id=?", old.ID); err != nil {
		t.Fatal(err)
	}
	b, err := s.GetSub2ImportByID(ctx, old.ID)
	if err != nil {
		t.Fatal(err)
	}
	if plan == "" {
		return s, b, b.CredentialVersion
	}
	attempt, err := s.StartAttempt(ctx, email)
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	workspace := "old-workspace"
	if plan == "free" {
		workspace = "personal"
	}
	if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{AccessToken: "test-at", RefreshToken: "test-rt", PlanType: plan, ChatGPTAccountID: workspace}, nil); err != nil {
		t.Fatal(err)
	}
	return s, b, attempt.ID
}

func TestQuarantinedBindingResolutions(t *testing.T) {
	for _, want := range []struct{ outcome, plan, state string }{
		{"free", "free", "cleanup_pending"}, {"paid", "plus", "imported"}, {"missing", "", "remote_missing"},
	} {
		t.Run(want.outcome, func(t *testing.T) {
			s, b, version := quarantinedBindingFixture(t, want.plan)
			ctx := context.Background()
			got, err := s.ResolveQuarantinedBinding(ctx, b, version, want.outcome, "old-workspace")
			if err != nil {
				t.Fatal(err)
			}
			targetVersion := b.CredentialVersion
			if want.outcome == "free" {
				targetVersion = version
				authorized, err := s.HasFreeSub2CleanupEvidence(ctx, got)
				if err != nil || !authorized {
					t.Fatalf("Free cleanup proof=%t err=%v", authorized, err)
				}
				w, err := s.Sub2CleanupWorkspace(ctx, got, true)
				if err != nil || w != "old-workspace" {
					t.Fatalf("cleanup workspace=%q err=%v", w, err)
				}
			}
			if got.ID != b.ID || got.OperationID != b.OperationID || got.Sub2AccountID != b.Sub2AccountID ||
				got.State != want.state || got.CredentialVersion != targetVersion {
				t.Fatalf("result %+v", got)
			}
			if _, err := s.ResolveQuarantinedBinding(ctx, b, version, want.outcome, "old-workspace"); err == nil {
				t.Fatal("stale replay succeeded")
			}
			var secretLen, n int
			if err := s.db.QueryRow(`SELECT length(payload_cipher),(SELECT COUNT(*) FROM account_lifecycle_events
				WHERE source='sub2_quarantine' AND binding_id=i.id AND operation_id=i.operation_id
				AND source_credential_version=? AND binding_version=?) FROM sub2_imports i WHERE id=?`, version, b.CredentialVersion, b.ID).Scan(&secretLen, &n); err != nil || secretLen != 0 || n != 1 {
				t.Fatalf("payload bytes=%d, audit records=%d err=%v", secretLen, n, err)
			}
		})
	}
}

func TestQuarantinedBindingStaleAndAmbiguousEvidence(t *testing.T) {
	for _, kind := range []string{"destination", "account", "operation", "binding_version", "new_version", "duplicate", "workspace", "paid_wrong_workspace", "unknown", "prior_untrusted", "prior_non_r1", "incompatible_previous", "official_without_grant", "unfrozen", "free_refresh", "write_fails"} {
		t.Run(kind, func(t *testing.T) {
			outcome, plan, workspace := "free", "free", "old-workspace"
			if kind == "unknown" {
				plan = "new_unknown_plan"
			}
			if kind == "paid_wrong_workspace" {
				plan, outcome = "plus", "paid"
			}
			if kind == "official_without_grant" {
				plan, outcome = "", "official"
			}
			s, b, version := quarantinedBindingFixture(t, plan)
			actual := b
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := s.db.Exec(query, args...); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "destination":
				b.DestinationKey = "elsewhere"
			case "account":
				b.AccountID++
			case "operation":
				b.OperationID = "replacement"
			case "binding_version":
				b.CredentialVersion++
			case "new_version":
				version++
			case "duplicate":
				exec(`INSERT INTO sub2_imports(destination_key,account_id,sub2_account_id,credential_version,operation_id,idempotency_key,payload_cipher,state,created_at,updated_at)
				VALUES(?,99,?,1,'other','other',X'','imported',1,1)`, b.DestinationKey, b.Sub2AccountID)
			case "workspace":
				workspace = ""
			case "paid_wrong_workspace":
				exec("UPDATE login_attempts SET chatgpt_account_id='different' WHERE id=?", version)
			case "unfrozen":
				exec("DELETE FROM account_lifecycle_events WHERE source='quarantine_plan'")
			case "free_refresh":
				exec("UPDATE login_attempts SET observation_source='token_refresh' WHERE id=?", version)
			case "prior_untrusted":
				exec("UPDATE login_attempts SET observation_source='legacy_account' WHERE id=?", b.CredentialVersion)
			case "prior_non_r1":
				exec("UPDATE login_attempts SET plan_type='enterprise' WHERE id=?", b.CredentialVersion)
			case "incompatible_previous":
				// A second Free cannot reuse the earlier R1 deletion authorization.
				finishLifecycleLogin(t, s, b.AccountEmail, "free")
				var err error
				version, err = s.GetAccountCredentialVersion(context.Background(), b.AccountID)
				if err != nil {
					t.Fatal(err)
				}
			case "official_without_grant":
				exec("UPDATE accounts SET status='deactivated',sub2_policy='official_unavailable' WHERE id=?", b.AccountID)
			case "write_fails":
				outcome = "missing"
				exec(`CREATE TRIGGER abort_quarantine BEFORE INSERT ON account_lifecycle_events WHEN NEW.source='sub2_quarantine'
				BEGIN SELECT RAISE(ABORT,'simulated storage failure'); END`)
			}
			if _, err := s.ResolveQuarantinedBinding(context.Background(), b, version, outcome, workspace); err == nil {
				t.Fatal("unsafe resolution succeeded")
			}
			assertLifecycleBinding(t, s, actual.ID, Sub2CleanupQuarantined, actual.CredentialVersion)
			var count int
			if err := s.db.QueryRow("SELECT COUNT(*) FROM account_lifecycle_events WHERE source IN ('sub2','sub2_quarantine')").Scan(&count); err != nil || count != 0 {
				t.Fatalf("partial audit records=%d err=%v", count, err)
			}
		})
	}
}

func TestQuarantinedBindingIndependentTerminalGrant(t *testing.T) {
	ctx := context.Background()
	s, b, version := quarantinedBindingFixture(t, "free")
	legacyKey := b.OfficialCleanupEvidenceKey(version)
	if _, err := s.db.Exec(`INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at)
		VALUES(?,?,'official','deactivated','deactivated_workspace',?,1)`, b.AccountID, b.AccountEmail, legacyKey); err != nil {
		t.Fatal(err)
	}
	attempt, err := s.StartAttempt(ctx, b.AccountEmail)
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	if err := s.FinishAttempt(ctx, attempt.ID, false, nil, &Failure{Stage: "official", Code: "account_deleted", Message: "test account deleted", HTTPStatus: 403}); err != nil {
		t.Fatal(err)
	}
	assertLifecycleBinding(t, s, b.ID, Sub2CleanupQuarantined, b.CredentialVersion)
	account, err := s.GetAccountByID(ctx, b.AccountID)
	if err != nil || !account.IsOfficialUnavailable() {
		t.Fatalf("local terminal=%v err=%v", account.IsOfficialUnavailable(), err)
	}
	var cleared bool
	if err := s.db.QueryRow("SELECT length(password_cipher)=0 AND access_token_cipher IS NULL AND refresh_token_cipher IS NULL FROM accounts WHERE id=?", b.AccountID).Scan(&cleared); err != nil || !cleared {
		t.Fatalf("local secrets cleared=%v err=%v", cleared, err)
	}
	got, err := s.ResolveQuarantinedBinding(ctx, b, version, "official", "old-workspace")
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := s.Sub2CleanupWorkspace(ctx, got, false)
	if err != nil || workspace != "old-workspace" {
		t.Fatalf("terminal cleanup workspace=%q err=%v", workspace, err)
	}
	ok, err := s.HasOfficialSub2CleanupEvidence(ctx, got)
	if err != nil || !ok {
		t.Fatalf("fresh grant=%v err=%v", ok, err)
	}
	// Correcting the parent immediately invalidates its child grant.
	_, err = s.db.Exec(`INSERT INTO account_lifecycle_events(account_id,email,source,status,dedupe_key,observed_at,parent_event_id)
		SELECT account_id,email,'workspace_correction','corrected','test-correction',1,id FROM account_lifecycle_events
		WHERE dedupe_key='login_attempt:'||?`, attempt.ID)
	if err != nil {
		t.Fatal(err)
	}
	ok, err = s.HasOfficialSub2CleanupEvidence(ctx, got)
	if err != nil || ok {
		t.Fatalf("corrected grant=%v err=%v", ok, err)
	}
}

func TestQuarantinedBindingDirectTerminalProbeOnlyRetiresLocally(t *testing.T) {
	s, b, version := quarantinedBindingFixture(t, "")
	ctx := context.Background()
	event := LifecycleEvent{Source: "official", Status: "deactivated", Code: "account_disabled", DedupeKey: b.OfficialCleanupEvidenceKey(version)}
	if err := s.MarkOfficialUnavailable(ctx, b.AccountID, version, b, event); err != nil {
		t.Fatal(err)
	}
	account, err := s.GetAccountByID(ctx, b.AccountID)
	if err != nil || !account.IsOfficialUnavailable() {
		t.Fatalf("terminal state=%v err=%v", account.IsOfficialUnavailable(), err)
	}
	if _, err := s.ResolveQuarantinedBinding(ctx, b, version, "official", "old-workspace"); err == nil {
		t.Fatal("unfrozen remote response authorized cleanup")
	}
	assertLifecycleBinding(t, s, b.ID, Sub2CleanupQuarantined, version)
}
