package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestFreeAccountObservationsAndCounts(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	future := time.Now().Add(2 * time.Hour).Unix()
	past := time.Now().Add(-time.Hour).Unix()
	login := func(email, plan string, expiration *int64) (int64, int64) {
		t.Helper()
		a, attempt, err := s.BeginAttempt(ctx, Credentials{Email: email, Password: "never-show-this-password"})
		if err != nil {
			t.Fatal(err)
		}
		defer attempt.Release()
		err = s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: plan, AccessToken: "never-show-this-at", RefreshToken: "never-show-this-rt", ExpiresAt: future, AccessTokenExpiresAt: expiration}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return a.ID, attempt.ID
	}
	read := func(f FreeAccountFilter) FreeAccountList {
		t.Helper()
		got, err := s.ListFreeAccounts(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	login("alpha@example.test", "team", &future)
	login("alpha@example.test", "free", &future)
	alpha, latestAlpha := login("alpha@example.test", "Free", &future)
	login("beta@example.test", "free", &past)
	login("gamma@example.test", "free", &future)
	login("gamma@example.test", "", nil)
	paid, _ := login("restored@example.test", "free", &future)
	login("restored@example.test", "plus", &future)
	login("restored@example.test", "", nil)
	login("noexpiry@example.test", "free", nil)
	first, _ := login("login-missing@example.test", "free", &future)
	if _, err := s.db.Exec("UPDATE accounts SET password_cipher=X'' WHERE id=?", first); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE accounts SET last_error_code='timeout',status='failed' WHERE id=?", alpha); err != nil {
		t.Fatal(err)
	}
	got := read(FreeAccountFilter{})
	if got.Counts != (FreeAccountCounts{Total: 5, Available: 2, NeedsReconfirmation: 2, PlanUnconfirmed: 1}) || got.MatchedTotal != 2 || len(got.Rows) != 2 {
		t.Fatalf("counts=%+v rows=%d", got.Counts, len(got.Rows))
	}
	got = read(FreeAccountFilter{Q: "alpha"})
	if len(got.Rows) != 1 || got.Rows[0].Source != "paid_to_free" || got.Rows[0].CredentialVersion != latestAlpha || got.Rows[0].LastFreeAt == nil || got.Rows[0].ExpiresAt.Unix() != future {
		t.Fatalf("alpha=%+v", got)
	}
	encoded, _ := json.Marshal(got)
	if strings.Contains(string(encoded), "never-show") {
		t.Fatal("response contained stored secret")
	}
	got = read(FreeAccountFilter{Q: "login-missing"})
	if len(got.Rows) != 1 || got.Rows[0].CanConfirm || got.Rows[0].Source != "first_free" {
		t.Fatalf("missing login=%+v", got)
	}
	got = read(FreeAccountFilter{View: "candidates", Candidate: "historical_paid"})
	if len(got.Rows) != 1 || got.Rows[0].AccountID != paid || got.Rows[0].CurrentPlan != nil || got.Counts.Available != 0 {
		t.Fatalf("candidates=%+v", got)
	}
	got = read(FreeAccountFilter{Q: "gamma", Status: "all"})
	if len(got.Rows) != 1 || got.Rows[0].Eligibility != "plan_unconfirmed" || got.Rows[0].LastFreeAt == nil || got.Rows[0].ExpiresAt != nil {
		t.Fatalf("unknown=%+v", got)
	}
	got = read(FreeAccountFilter{Q: "%"})
	if got.Counts.Total != 0 {
		t.Fatal("LIKE wildcard used for a literal search")
	}
	got = read(FreeAccountFilter{Status: "all", Sort: "email_asc", Page: math.MaxInt, PageSize: 100})
	if len(got.Rows) != 0 || got.MatchedTotal != 5 {
		t.Fatalf("overflow page=%+v", got)
	}
	if _, err := s.ListFreeAccounts(ctx, FreeAccountFilter{Sort: "invalid"}); !errors.Is(err, ErrInvalidFreeAccountFilter) {
		t.Fatalf("invalid filter %v", err)
	}
}

func TestFreeAccountCurrentVersionAndTerminalEvidence(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	expiry := time.Now().Add(time.Hour).Unix()
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "evidence@example.test", Password: "example"})
	if err != nil {
		t.Fatal(err)
	}
	res := Result{PlanType: "free", AccessToken: "example-at", RefreshToken: "example-rt", AccessTokenExpiresAt: &expiry}
	if err := s.FinishAttempt(ctx, attempt.ID, true, &res, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	if _, err := s.db.Exec(`INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at,source_credential_version)
		VALUES(?,?,'login_identity','identity_changed','identity_changed','test:one',1,?)`, account.ID, account.Email, attempt.ID); err != nil {
		t.Fatal(err)
	}
	read := func() FreeAccountList {
		t.Helper()
		v, e := s.ListFreeAccounts(ctx, FreeAccountFilter{Status: "all"})
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	if v := read(); v.Counts.NeedsReconfirmation != 1 {
		t.Fatalf("current block=%+v", v)
	}
	lease, err := s.AcquireAccountRecovery(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = lease.UpdateOAuthResult(ctx, 0, res); err != nil {
		t.Fatal(err)
	}
	lease.Release()
	if v := read(); v.Counts.Available != 1 {
		t.Fatalf("old block=%+v", v)
	}
	if _, err := s.db.Exec("UPDATE accounts SET status='deactivated',sub2_policy='official_unavailable' WHERE id=?", account.ID); err != nil {
		t.Fatal(err)
	}
	if v := read(); v.Counts.Total != 0 {
		t.Fatalf("terminal=%+v", v)
	}
}

func TestFreeAccountSourceAndRefreshEvidence(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	a, err := s.UpsertCredentials(ctx, Credentials{Email: "source@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE accounts SET access_token_cipher=X'01',refresh_token_cipher=X'02' WHERE id=?", a.ID); err != nil {
		t.Fatal(err)
	}
	success := func(plan, source string) {
		t.Helper()
		_, err := s.db.Exec(`INSERT INTO login_attempts(account_id,status,started_at,finished_at,plan_type,observation_source,access_token_expires_at) VALUES(?,'success',10,20,?,?,?)`, a.ID, plan, source, time.Now().Add(time.Hour).Unix())
		if err != nil {
			t.Fatal(err)
		}
	}
	failure := func(stage, code string, httpStatus int, started int64) {
		t.Helper()
		_, err := s.db.Exec(`INSERT INTO login_attempts(account_id,status,stage,error_code,http_status,started_at,finished_at) VALUES(?,'failed',?,?,?,?,30)`, a.ID, stage, code, httpStatus, started)
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(source, eligibility string) {
		t.Helper()
		got, err := s.ListFreeAccounts(ctx, FreeAccountFilter{Status: "all"})
		if err != nil || len(got.Rows) != 1 || got.Rows[0].Source != source || got.Rows[0].Eligibility != eligibility {
			t.Fatalf("want %s,%s; got=%+v err=%v", source, eligibility, got, err)
		}
	}
	success("team", "oauth_login")
	success("", "token_refresh")
	success("free", "oauth_login")
	check("unknown", "available")
	success("plus", "oauth_login")
	success("team", "legacy_oauth_login")
	success("free", "oauth_login")
	check("unknown", "available")
	success("plus", "oauth_login")
	success("free", "oauth_login")
	success("free", "oauth_login")
	check("paid_to_free", "available")
	success("", "token_refresh")
	success("free", "oauth_login")
	check("paid_to_free", "available")
	failure("token", "invalid_grant", 401, 21)
	failure("token_refresh", "timeout", 504, 21)
	failure("token_refresh", "token_revoked", 401, 10)
	check("paid_to_free", "available")
	failure("token_refresh", "token_revoked", 400, 21)
	check("paid_to_free", "needs_reconfirmation")
	success("free", "oauth_login")
	check("paid_to_free", "available")
	failure("token_refresh", "", 401, 21)
	check("paid_to_free", "needs_reconfirmation")
}
