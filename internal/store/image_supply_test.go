package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// imageSupplyOAuth records a successful AUTH login while retaining the
// account's OAuth material for the isolation assertions below.
func imageSupplyOAuth(t *testing.T, s *Store, email, plan, access, refresh string) Account {
	t.Helper()
	ctx := context.Background()
	a, attempt, err := s.BeginAttempt(ctx, Credentials{Email: email, Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: plan, AccessToken: access, RefreshToken: refresh}, nil); err != nil {
		attempt.Release()
		t.Fatal(err)
	}
	attempt.Release()
	return a
}

func imageSupplyConfigured(t *testing.T, enabled bool) (*Store, context.Context, Account) {
	t.Helper()
	ctx := context.Background()
	s, _ := testStore(t)
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	if enabled {
		if _, err := s.SetImageSupplyEnabled(ctx, true, 0); err != nil {
			t.Fatal(err)
		}
	}
	imageSupplyOAuth(t, s, "image@example.test", "team", "auth-team-at", "auth-team-rt")
	a := imageSupplyOAuth(t, s, "image@example.test", "free", "auth-free-at", "auth-free-rt")
	return s, ctx, a
}

func imageSupplyBindingRow(t *testing.T, s *Store, ctx context.Context, accountID int64) ImageSupplyRow {
	t.Helper()
	list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{View: "bindings"})
	if err != nil {
		t.Fatal(err)
	}
	if list.Total != 1 || len(list.Rows) != 1 || list.Rows[0].AccountID != accountID || list.Rows[0].ImageSupply == nil {
		t.Fatalf("unexpected image rows: %+v", list)
	}
	return list.Rows[0]
}

func TestImageSupplyPaidToFreeAndCredentialIsolation(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)

	var phase, state string
	var automatic int
	if err := s.db.QueryRowContext(ctx, `SELECT phase,state,automatic FROM image_tasks WHERE binding_id=(SELECT id FROM image_bindings WHERE auth_account_id=?) AND operation_id IS NOT NULL`, account.ID).Scan(&phase, &state, &automatic); err != nil {
		t.Fatal(err)
	}
	if phase != "login" || state != "queued" || automatic != 1 {
		t.Fatalf("unexpected enrollment task phase=%s state=%s automatic=%d", phase, state, automatic)
	}

	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim image login task=%+v err=%v", task, err)
	}
	if task.Credentials != nil {
		t.Fatal("login task unexpectedly exposed image credentials before browser login")
	}
	if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveImageLoginResult(ctx, *task, ImageCredentials{AccessToken: "image-at", RefreshToken: "image-rt", ExpectedEmail: account.Email}); err != nil {
		t.Fatal(err)
	}
	control, err := s.ClaimImageTask(ctx, "control")
	if err != nil || control == nil || control.Phase != "apply" {
		t.Fatalf("claim image control task=%+v err=%v", control, err)
	}
	if err = s.MarkImageTaskSent(ctx, *control); err != nil {
		t.Fatal(err)
	}
	_, authResult, err := s.GetOAuthResultByID(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if authResult.AccessToken != "auth-free-at" || authResult.RefreshToken != "auth-free-rt" {
		t.Fatalf("image login modified AUTH OAuth material: %+v", authResult)
	}
}

func TestImageSupplySettingsAndActionCAS(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	row := imageSupplyBindingRow(t, s, ctx, account.ID)
	if _, err := s.SetImageSupplyEnabled(ctx, false, 0); !errors.Is(err, ErrImageStale) {
		t.Fatalf("stale settings revision error=%v", err)
	}

	req := ImageSupplyAction{RequestKey: "image-remove-1", AccountID: account.ID, Action: "remove",
		ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: row.SourceVersion}
	first, replay, err := s.ApplyImageSupplyAction(ctx, req)
	if err != nil || replay || first.OperationID == "" {
		t.Fatalf("first action receipt=%+v replay=%v err=%v", first, replay, err)
	}
	second, replay, err := s.ApplyImageSupplyAction(ctx, req)
	if err != nil || !replay || second.OperationID != first.OperationID {
		t.Fatalf("replayed action receipt=%+v replay=%v err=%v", second, replay, err)
	}
	req.Action = "resume"
	if _, _, err = s.ApplyImageSupplyAction(ctx, req); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("same request key with another action error=%v", err)
	}
}

func TestImageSupplyConfigurationRecoversFromMismatch(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureImageSupply(ctx, "other", "image"); err != nil {
		t.Fatal(err)
	}
	settings, err := s.ImageSupplySettings(ctx)
	if err != nil || settings.Configured || settings.PausedReason != "target_instance_mismatch" {
		t.Fatalf("mismatch settings=%+v err=%v", settings, err)
	}
	if err = s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	settings, err = s.ImageSupplySettings(ctx)
	if err != nil || !settings.Configured || settings.PausedReason != "" {
		t.Fatalf("recovered settings=%+v err=%v", settings, err)
	}
}

func TestImageSupplyRejectsStaleLoginAndRemoteRevision(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim image login task=%+v err=%v", task, err)
	}
	// A new AUTH OAuth result advances the source credential version and fences
	// the browser task before it can submit credentials for the old snapshot.
	imageSupplyOAuth(t, s, account.Email, "free", "auth-new-at", "auth-new-rt")
	if err = s.SaveImageLoginResult(ctx, *task, ImageCredentials{AccessToken: "image-at", RefreshToken: "image-rt", ExpectedEmail: account.Email}); !errors.Is(err, ErrImageStale) {
		t.Fatalf("stale browser task error=%v", err)
	}

	// Use a fresh fixture for the remote settlement path, since the previous
	// task was deliberately invalidated by the source version change.
	s2, ctx2, account2 := imageSupplyConfigured(t, true)
	task2, err := s2.ClaimImageTask(ctx2, "login")
	if err != nil || task2 == nil {
		t.Fatalf("claim second image task=%+v err=%v", task2, err)
	}
	if err = s2.MarkImageLoginStarted(ctx2, *task2); err != nil {
		t.Fatal(err)
	}
	if err = s2.SaveImageLoginResult(ctx2, *task2, ImageCredentials{AccessToken: "image-at", RefreshToken: "image-rt", ExpectedEmail: account2.Email}); err != nil {
		t.Fatal(err)
	}
	control2, err := s2.ClaimImageTask(ctx2, "control")
	if err != nil || control2 == nil {
		t.Fatalf("claim second control task=%+v err=%v", control2, err)
	}
	if err = s2.MarkImageTaskSent(ctx2, *control2); err != nil {
		t.Fatal(err)
	}
	webID := "web-user-1"
	remote := ImageRemoteAccount{SourceInstance: "auth", OperationID: control2.OperationID, DesiredState: "active", State: "ready",
		AccountID: account2.ID, AcceptedRevision: control2.ManagedRevision, ActiveRevision: control2.ManagedRevision, CredentialRevision: 1, WebUserID: &webID}
	if err = s2.ReconcileImageAccount(ctx2, "image", remote); err != nil {
		t.Fatal(err)
	}
	remote.CredentialRevision = 0
	if err = s2.ReconcileImageAccount(ctx2, "image", remote); !errors.Is(err, ErrImageStale) {
		t.Fatalf("old remote credential revision error=%v", err)
	}
	remote.AcceptedRevision++
	remote.ActiveRevision++
	remote.CredentialRevision = 2
	remote.OperationID = "00000000-0000-4000-8000-000000000001"
	if err = s2.ReconcileImageAccount(ctx2, "image", remote); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("unowned higher remote revision error=%v", err)
	}
}

func TestImageSupplyTerminalRetirementBlocksReenroll(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim image login task=%+v err=%v", task, err)
	}
	if err = s.MarkImageLoginStarted(ctx, *task); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveImageLoginResult(ctx, *task, ImageCredentials{AccessToken: "image-at", RefreshToken: "image-rt", ExpectedEmail: account.Email}); err != nil {
		t.Fatal(err)
	}
	control, err := s.ClaimImageTask(ctx, "control")
	if err != nil || control == nil {
		t.Fatalf("claim image control task=%+v err=%v", control, err)
	}
	if err = s.MarkImageTaskSent(ctx, *control); err != nil {
		t.Fatal(err)
	}
	webID := "web-user-2"
	if err = s.ReconcileImageAccount(ctx, "image", ImageRemoteAccount{SourceInstance: "auth", OperationID: control.OperationID, DesiredState: "active", State: "ready",
		AccountID: account.ID, AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision, CredentialRevision: 1, WebUserID: &webID}); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteAccountByID(ctx, account.ID); err != nil {
		t.Fatal(err)
	}
	var permanent int
	if err = s.db.QueryRowContext(ctx, `SELECT permanent FROM image_bindings WHERE auth_account_id=?`, account.ID).Scan(&permanent); err != nil {
		t.Fatal(err)
	}
	if permanent != 1 {
		t.Fatalf("source deletion did not permanently retire image binding: %d", permanent)
	}
	list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{View: "bindings"})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Rows) != 1 || len(list.Rows[0].ImageActions) != 0 {
		t.Fatalf("retired binding still offers automatic reenroll: %+v", list.Rows)
	}
}

func TestImageAuthInvalidEvidenceScope(t *testing.T) {
	user := "web-user"
	status401 := 401
	status200 := 200
	base := ImageObservation{Kind: "auth_invalid", Stage: "generate", Code: "upstream_401", SourceEndpoint: strptr("web_generation"), ObservedWebUserID: &user, HTTPStatus: &status401, CheckedAt: time.Now()}
	if !imageAuthInvalid(&base, user) {
		t.Fatal("trusted generation 401 was not accepted")
	}
	base.SourceEndpoint = strptr("web_download")
	if imageAuthInvalid(&base, user) {
		t.Fatal("download 401 was accepted as a token invalidation")
	}
	base.SourceEndpoint = strptr("web_generation")
	base.Code, base.HTTPStatus = "token_revoked", &status200
	if !imageAuthInvalid(&base, user) {
		t.Fatal("structured generation token revocation was not accepted")
	}
	base.SourceEndpoint, base.Stage, base.Code, base.HTTPStatus = strptr("web_oauth_refresh"), "refresh", "invalid_grant", &status401
	if !imageAuthInvalid(&base, user) {
		t.Fatal("refresh invalid_grant was not accepted")
	}
	base.Stage = "generate"
	if imageAuthInvalid(&base, user) {
		t.Fatal("invalid_grant outside refresh stage was accepted")
	}
}

func TestImageSupplyPlanReviewStopsAfterManualPause(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	login, err := s.ClaimImageTask(ctx, "login")
	if err != nil || login == nil {
		t.Fatalf("claim login=%+v err=%v", login, err)
	}
	if err = s.SaveImageLoginResult(ctx, *login, ImageCredentials{AccessToken: "image-at", RefreshToken: "image-rt", ExpectedEmail: account.Email}); err != nil {
		t.Fatal(err)
	}
	control, err := s.ClaimImageTask(ctx, "control")
	if err != nil || control == nil {
		t.Fatalf("claim delivery=%+v err=%v", control, err)
	}
	if err = s.MarkImageTaskSent(ctx, *control); err != nil {
		t.Fatal(err)
	}
	receipt := ImageRemoteAccount{SourceInstance: "auth", AccountID: account.ID, DesiredState: "active", OperationID: control.OperationID,
		AcceptedRevision: control.ManagedRevision, State: "review_required", Observation: &ImageObservation{ID: "candidate-review",
			Kind: "plan_unconfirmed", Code: "plan_missing", ManagedRevision: control.ManagedRevision}}
	if err = s.ReconcileImageAccount(ctx, "image", receipt); err != nil {
		t.Fatal(err)
	}
	review, err := s.ClaimImageTask(ctx, "control")
	if err != nil || review == nil || review.Phase != "review" {
		t.Fatalf("claim review=%+v err=%v", review, err)
	}
	if waiting, err := s.CreateImagePlanConfirmation(ctx, *review); err != nil || !waiting {
		t.Fatalf("create review waiting=%t err=%v", waiting, err)
	}
	plan, err := s.ClaimPlanConfirmation(ctx, false)
	if err != nil || plan == nil || plan.Trigger != "image" {
		t.Fatalf("claim plan=%+v err=%v", plan, err)
	}
	row := imageSupplyBindingRow(t, s, ctx, account.ID)
	if _, _, err = s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "pause-review", AccountID: account.ID, Action: "pause",
		ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: row.SourceVersion}); err != nil {
		t.Fatal(err)
	}
	lease, err := s.AcquireAccountRecovery(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if _, err = s.BeginPlanConfirmation(ctx, lease, *plan); !errors.Is(err, ErrAccountRecoveryVersionChanged) {
		t.Fatalf("manual pause allowed superseded plan to start: %v", err)
	}
}

func TestImageSupplyLoginBreakerIsIndependentFromManagementPause(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	for _, email := range []string{"breaker-2@example.test", "breaker-3@example.test"} {
		imageSupplyOAuth(t, s, email, "team", "auth-team-at", "auth-team-rt")
		imageSupplyOAuth(t, s, email, "free", "auth-free-at", "auth-free-rt")
	}
	task, err := s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim image login task=%+v err=%v", task, err)
	}
	for i := 0; i < 3; i++ {
		if err = s.RecordImageLoginFailure(ctx, *task, "invalid_client"); err != nil {
			t.Fatal(err)
		}
		if err = s.RecordImageLoginFailure(ctx, *task, "invalid_client"); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			settings, err := s.ImageSupplySettings(ctx)
			if err != nil || settings.PausedReason != "" {
				t.Fatalf("breaker opened before threshold: %+v err=%v", settings, err)
			}
		}
		if err = s.SettleImageTask(ctx, *task, "review_required", "invalid_client", nil); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			task, err = s.ClaimImageTask(ctx, "login")
			if err != nil || task == nil {
				t.Fatalf("claim image login task=%+v err=%v", task, err)
			}
		}
	}
	settings, err := s.ImageSupplySettings(ctx)
	if err != nil || settings.PausedReason != "invalid_client" {
		t.Fatalf("breaker settings=%+v err=%v", settings, err)
	}
	if err = s.SetImageSupplyStatus(ctx, "integration_auth", nil); err != nil {
		t.Fatal(err)
	}
	// Move the stored opening earlier so the fixture can validate time order
	// without depending on the system clock resolution.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	opened := time.Now().Add(-time.Minute)
	cfg.BreakerOpened = &opened
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{View: "bindings", Q: account.Email})
	if err != nil || len(list.Rows) != 1 {
		t.Fatalf("trial eligibility=%+v err=%v", list, err)
	}
	row := list.Rows[0]
	if _, _, err = s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "breaker-trial", AccountID: account.ID, Action: "retry", ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: row.SourceVersion}); err != nil {
		t.Fatal(err)
	}
	task, err = s.ClaimImageTask(ctx, "login")
	if err != nil || task == nil || task.Automatic {
		t.Fatalf("claim manual trial task=%+v err=%v", task, err)
	}
	if err = s.SaveImageLoginResult(ctx, *task, ImageCredentials{AccessToken: "image-at", RefreshToken: "image-rt", ExpectedEmail: account.Email}); err != nil {
		t.Fatal(err)
	}
	task, err = s.ClaimImageTask(ctx, "control")
	if err != nil || task == nil {
		t.Fatalf("claim trial control task=%+v err=%v", task, err)
	}
	if err = s.MarkImageTaskSent(ctx, *task); err != nil {
		t.Fatal(err)
	}
	if err = s.ReconcileImageAccount(ctx, "image", ImageRemoteAccount{SourceInstance: "auth", OperationID: task.OperationID, DesiredState: "active", State: "ready",
		AccountID: account.ID, AcceptedRevision: task.ManagedRevision, ActiveRevision: task.ManagedRevision, CredentialRevision: 1, WebUserID: strptr("web-user")}); err != nil {
		t.Fatal(err)
	}
	settings, err = s.ImageSupplySettings(ctx)
	if err != nil || settings.PausedReason != "integration_auth" {
		t.Fatalf("management pause was cleared with breaker: %+v err=%v", settings, err)
	}
	if err = s.SetImageSupplyStatus(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	settings, err = s.ImageSupplySettings(ctx)
	if err != nil || settings.PausedReason != "" {
		t.Fatalf("breaker did not reset: %+v err=%v", settings, err)
	}
}

func strptr(value string) *string { return &value }

func TestImageSupplyOverviewAndQuotaOrder(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	login := func(email string, plans ...string) int64 {
		t.Helper()
		var a Account
		for _, plan := range plans {
			a = imageSupplyOAuth(t, s, email+"@example.test", plan, "fixture-at", "fixture-rt")
		}
		return a.ID
	}
	// These accounts predate configuration. Enterprise is a supported historical
	// paid plan even if a later empty observation makes the Free UI source unknown.
	login("backfill", "enterprise", "", "free")
	login("first", "free")
	login("unknown", "", "free")
	missing := login("missing", "free")
	ready := login("ready", "free")
	nullQuota := login("null", "free")
	waiting := login("waiting", "free")
	outside := login("outside", "team")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE login_attempts SET access_token_expires_at=?", time.Now().Add(time.Hour).Unix())
	exec("UPDATE accounts SET password_cipher=X'' WHERE id=?", missing)
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	binding := func(account int64, state string, quota any) {
		exec(`INSERT INTO image_bindings (source_instance,target_instance,auth_account_id,state,remote_json,updated_at)
 VALUES('auth','image',?,?,json_object('quota_remaining',?),1)`, account, state, quota)
	}
	binding(ready, "ready", 15)
	binding(nullQuota, "ready", nil)
	binding(waiting, "quota_wait", 0)
	binding(outside, "ready", 30)
	// An unrelated instance cannot affect either the coverage or the quota scale.
	exec(`INSERT INTO image_bindings (source_instance,target_instance,auth_account_id,state,remote_json,updated_at)
 VALUES('other','image',?,'ready','{"quota_remaining":1000}',1)`, ready)
	want := ImageSupplyOverview{FreeAvailable: 7, FreeReady: 2, FreeBoundOther: 1, FreeUnbound: 4, Backfill: 1,
		FirstFree: 1, Unknown: 1, NeedsCredentials: 1, Bindings: 4, Ready: 3, QuotaRemaining: 45, QuotaUnknown: 1, QuotaMax: 30}
	for _, tc := range []struct {
		sort   string
		page   int
		wantID int64
	}{{"", 1, ready}, {"quota_asc", 1, waiting}, {"quota_asc", 2, ready}, {"quota_desc", 1, outside}, {"quota_desc", 4, nullQuota}} {
		got, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Sort: tc.sort, Page: tc.page, PageSize: 1})
		if err != nil || got.Overview == nil || *got.Overview != want || got.Total != 4 || len(got.Rows) != 1 || got.Rows[0].AccountID != tc.wantID {
			t.Fatalf("sort %q page %d: overview=%+v rows=%+v err=%v", tc.sort, tc.page, got.Overview, got.Rows, err)
		}
	}
	filtered, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Q: "no-matches"})
	if err != nil || filtered.Total != 0 || filtered.Overview == nil || *filtered.Overview != want {
		t.Fatalf("filtered overview=%+v total=%d err=%v", filtered.Overview, filtered.Total, err)
	}
	candidates, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{View: "backfill"})
	if err != nil || candidates.Total != want.Backfill || candidates.Overview != nil {
		t.Fatalf("backfill=%+v err=%v", candidates, err)
	}
}
