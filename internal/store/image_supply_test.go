package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	if _, err := s.SetImageSupplyEnabled(ctx, true, 0); !errors.Is(err, ErrImageStale) {
		t.Fatalf("same-value update bypassed stale revision: %v", err)
	}
	settings, err := s.SetImageSupplyEnabled(ctx, true, 1)
	if err != nil || !settings.Enabled || settings.Revision != 1 {
		t.Fatalf("same-value current revision changed settings: %+v %v", settings, err)
	}
	settings, err = s.SetImageSupplyEnabled(ctx, false, 1)
	if err != nil || settings.Enabled || settings.Revision != 2 {
		t.Fatalf("pause settings: %+v %v", settings, err)
	}
	if _, err := s.SetImageSupplyEnabled(ctx, false, 1); !errors.Is(err, ErrImageStale) {
		t.Fatalf("same-value pause accepted stale revision: %v", err)
	}
	settings, err = s.SetImageSupplyEnabled(ctx, true, 1)
	if !errors.Is(err, ErrImageStale) || settings.Enabled || settings.Revision != 2 {
		t.Fatalf("stale restore undid pause: %+v %v", settings, err)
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
	revision, total, remaining, slot := int64(2), 5, 4, 1
	used := time.Date(2026, 11, 29, 11, 30, 0, 0, time.UTC)
	reset := used.Add(24 * time.Hour)
	remote.QuotaRemaining, remote.QuotaResetAt = &remaining, &reset
	remote.ImageUsageSnapshot = ImageUsageSnapshot{UsageRevision: &revision, QuotaTotal: &total,
		CycleSuccessRanges: [][]int{{1, 1}}, RecentUsage: []ImageUsageEvent{
			{Seq: 1, At: used.Add(-time.Minute), Outcome: "failure", Charge: "unused", CycleResetAt: &reset, Slot: &slot,
				Stage: "do not expose upstream content", Code: "upstream content"},
			{Seq: 2, At: used, Outcome: "success", Charge: "used", CycleResetAt: &reset, Slot: &slot}}}
	if err = s2.ReconcileImageAccount(ctx2, "image", remote); err != nil {
		t.Fatal(err)
	}
	revision, remaining = 1, 5
	remote.RecentUsage = remote.RecentUsage[:1]
	if err = s2.ReconcileImageAccount(ctx2, "image", remote); err != nil {
		t.Fatal(err)
	}
	history := imageSupplyBindingRow(t, s2, ctx2, account2.ID).ImageSupply
	if history.LastUsedAt == nil || !history.LastUsedAt.Equal(used) || history.QuotaTotal == nil || *history.QuotaTotal != total ||
		*history.QuotaRemaining != 4 || len(history.RecentUsage) != 2 || history.RecentUsage[0].Stage != "" ||
		history.RecentUsage[0].Code != "worker_failed" || len(history.CycleSuccessRanges) != 1 {
		t.Fatalf("replayed usage or unsafe issue: %+v", history)
	}
	// A pre-telemetry producer can still report a new cycle. It must never
	// carry the previous total or its successful slots into that period.
	remote.ImageUsageSnapshot = ImageUsageSnapshot{}
	nextReset := reset.Add(24 * time.Hour)
	remote.QuotaResetAt = &nextReset
	if err = s2.ReconcileImageAccount(ctx2, "image", remote); err != nil {
		t.Fatal(err)
	}
	history = imageSupplyBindingRow(t, s2, ctx2, account2.ID).ImageSupply
	if history.QuotaTotal != nil || len(history.CycleSuccessRanges) != 0 || len(history.RecentUsage) != 2 || !history.LastUsedAt.Equal(used) {
		t.Fatalf("legacy cycle changed attempt history: %+v", history)
	}
	if err = s2.ReconcileImageAccount(ctx2, "wrong-image", remote); !errors.Is(err, ErrImageConflict) ||
		ImageReconcileConflictReason(err) != "configuration_mismatch" {
		t.Fatalf("wrong target accepted or misclassified: %v (%q)", err, ImageReconcileConflictReason(err))
	}
	wrongUser := remote
	wrongUser.WebUserID = strptr("wrong-user")
	if err = s2.ReconcileImageAccount(ctx2, "image", wrongUser); !errors.Is(err, ErrImageConflict) ||
		ImageReconcileConflictReason(err) != "web_user_mismatch" {
		t.Fatalf("wrong user accepted or misclassified: %v (%q)", err, ImageReconcileConflictReason(err))
	}
	remote.CredentialRevision = 0
	if err = s2.ReconcileImageAccount(ctx2, "image", remote); !errors.Is(err, ErrImageStale) ||
		ImageReconcileConflictReason(err) != "revision_regressed" {
		t.Fatalf("old revision accepted or misclassified: %v (%q)", err, ImageReconcileConflictReason(err))
	}
	remote.AcceptedRevision++
	remote.ActiveRevision++
	remote.CredentialRevision = 2
	remote.OperationID = "00000000-0000-4000-8000-000000000001"
	if err = s2.ReconcileImageAccount(ctx2, "image", remote); !errors.Is(err, ErrImageConflict) ||
		ImageReconcileConflictReason(err) != "receipt_missing" {
		t.Fatalf("unowned revision accepted or misclassified: %v (%q)", err, ImageReconcileConflictReason(err))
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
	if current := row.ImageSupply.CurrentTask; current == nil || current.Phase != "review" || current.State != "running" || current.Trigger != nil {
		t.Fatalf("active plan review hidden by an older task: %+v", current)
	}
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

func TestImageSupplyCurrentReauthorization(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	status := func() *ImageSupplyStatus { return imageSupplyBindingRow(t, s, ctx, account.ID).ImageSupply }
	claim := func(lane string) ImageTask {
		t.Helper()
		task, err := s.ClaimImageTask(ctx, lane)
		if err != nil || task == nil {
			t.Fatalf("claim %s: %v", lane, err)
		}
		return *task
	}
	login := claim("login")
	if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "web-at", RefreshToken: "web-rt", ExpectedEmail: account.Email}); err != nil {
		t.Fatal(err)
	}
	apply := claim("control")
	if err := s.MarkImageTaskSent(ctx, apply); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	next := now.Add(time.Hour)
	remote := ImageRemoteAccount{SourceInstance: "auth", AccountID: account.ID, DesiredState: "active", State: "quota_wait",
		OperationID: apply.OperationID, AcceptedRevision: apply.ManagedRevision, ActiveRevision: apply.ManagedRevision,
		CredentialRevision: 1, WebUserID: strptr("test-web-user"), CheckedAt: &now, NextCheckAt: &next}
	reconcile := func() {
		t.Helper()
		if err := s.ReconcileImageAccount(ctx, "image", remote); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	if st := status(); st.CurrentTask != nil || st.NextCheckAt == nil || !st.NextCheckAt.Equal(next) || st.NextRetryAt != nil {
		t.Fatalf("quota maintenance shown as a login task: %+v", st)
	}
	httpStatus := 401
	ob := &ImageObservation{ID: "id-not-for-display", Kind: "auth_invalid", Stage: "generate",
		Code: "token_revoked", SourceEndpoint: strptr("web_generation"), HTTPStatus: &httpStatus,
		ObservedWebUserID: remote.WebUserID, ManagedRevision: remote.ActiveRevision, CredentialRevision: remote.CredentialRevision, CheckedAt: now}
	remote.State, remote.Observation = "reauth_required", ob
	reconcile()
	if _, err := s.SetImageSupplyEnabled(ctx, false, 1); err != nil {
		t.Fatal(err)
	}
	if task := status().CurrentTask; task == nil || task.State != "queued" || task.Trigger == nil || !task.BlockedBySettings {
		t.Fatalf("expected a queued recovery held by settings: %+v", task)
	}
	if _, err := s.SetImageSupplyEnabled(ctx, true, 2); err != nil {
		t.Fatal(err)
	}
	recovery := claim("login")
	// Account busy delays the browser attempt; taking a claim does not count
	// as a login until the worker actually starts the browser.
	if err := s.SettleImageTask(ctx, recovery, "retry_wait", "account_busy", &now); err != nil {
		t.Fatal(err)
	}
	task := status().CurrentTask
	if task == nil || !task.Reauthorization || !task.Automatic || task.BlockedBySettings || task.Phase != "login" ||
		task.State != "retry_wait" || task.Attempts != 0 || task.NextRetryAt == nil || !task.NextRetryAt.Equal(now) {
		t.Fatalf("expected scheduled first retry: %+v", task)
	}
	recovery = claim("login")
	if err := s.MarkImageLoginStarted(ctx, recovery); err != nil {
		t.Fatal(err)
	}
	if err := s.SettleImageTask(ctx, recovery, "review_required", "account_unavailable", nil); err != nil {
		t.Fatal(err)
	}
	st := status()
	task = st.CurrentTask
	if st.State != "review_required" || st.Reason != "account_confirmation_required" || st.NextRetryAt != nil || st.NextCheckAt != nil ||
		task == nil || task.Phase != "review" || task.State != "queued" || task.Attempts != 0 || task.Trigger != nil {
		t.Fatalf("missing automatic account review: %+v %+v", st, task)
	}
	var originalAttempts int
	var originalObservation, originalState string
	if err := s.db.QueryRow(`SELECT attempts,source_observation_id,state FROM image_tasks WHERE id=?`, recovery.ID).
		Scan(&originalAttempts, &originalObservation, &originalState); err != nil || originalAttempts != 1 || originalObservation != ob.ID || originalState != "review_required" {
		t.Fatalf("review replaced original failure evidence: attempts=%d observation=%q state=%q err=%v", originalAttempts, originalObservation, originalState, err)
	}
	// A later receipt from another observation/version cannot explain this
	// recovery, even if it reports the same type of credential failure.
	changed := *ob
	changed.ID = "different-observation"
	remote.Observation = &changed
	reconcile()
	if current := status().CurrentTask; current == nil || current.Trigger != nil {
		t.Fatalf("incorrectly attributed another observation: %+v", current)
	}
	changed.ID, changed.CredentialRevision, remote.CredentialRevision = ob.ID, 2, 2
	reconcile()
	if current := status().CurrentTask; current == nil || current.Trigger != nil {
		t.Fatalf("incorrectly attributed another credential: %+v", current)
	}
	row := imageSupplyBindingRow(t, s, ctx, account.ID)
	_, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "pause-after-review", Action: "pause", AccountID: account.ID,
		ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: row.SourceVersion})
	if err != nil {
		t.Fatal(err)
	}
	if current := status().CurrentTask; current == nil || current.Phase != "apply" || current.Reauthorization || current.Trigger != nil {
		t.Fatalf("superseded task still displayed: %+v", current)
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
		if err = s.RecordImageLoginFailure(ctx, *task, Failure{Code: "invalid_client"}); err != nil {
			t.Fatal(err)
		}
		if err = s.RecordImageLoginFailure(ctx, *task, Failure{Code: "invalid_client"}); err != nil {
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
	if err = s.SetImageSupplyStatus(ctx, "integration_auth", nil); err != nil {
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
	if err != nil || settings.PausedReason != "invalid_client" {
		t.Fatalf("late success under management pause cleared breaker: %+v err=%v", settings, err)
	}
}

func strptr(value string) *string { return &value }

func TestImageSupplyUsageDiagnostic(t *testing.T) {
	const id = "1234567890abcdef1234567890abcdef"
	revision := int64(12)
	for _, tc := range []struct {
		name, diagnostic, outcome string
		want                      *ImageUsageDiagnostic
	}{
		{"recorded", `{"id":"` + id + `","stage":"stream","code":"upstream_stream_error","extra":"discard"}`, "failure", &ImageUsageDiagnostic{id, "stream", "upstream_stream_error"}},
		{"existing observation", `{"id":"` + id + `","stage":"poll","code":"upstream_timeout"}`, "failure", &ImageUsageDiagnostic{id, "poll", "upstream_timeout"}},
		{"local file required", `{"id":"` + id + `","stage":"stream","code":"image_local_file_required"}`, "failure", &ImageUsageDiagnostic{id, "stream", "image_local_file_required"}},
		{"text reply", `{"id":"` + id + `","stage":"stream","code":"image_text_only"}`, "failure", &ImageUsageDiagnostic{id, "stream", "image_text_only"}},
		{"missing image", `{"id":"` + id + `","stage":"poll","code":"image_result_missing"}`, "failure", &ImageUsageDiagnostic{id, "poll", "image_result_missing"}},
		{"upstream image quota", `{"id":"` + id + `","stage":"poll","code":"image_upstream_quota_exhausted"}`, "failure", &ImageUsageDiagnostic{id, "poll", "image_upstream_quota_exhausted"}},
		{"unsafe fields", `{"id":"` + id + `","stage":"private stage","code":"private message"}`, "failure", &ImageUsageDiagnostic{id, "unknown", "worker_failed"}},
		{"unsafe id", `{"id":"bad identifier","stage":"download","code":"upstream_http_error"}`, "failure", nil},
		{"wrong type", `{"id":["invalid"]}`, "failure", nil},
		{"legacy", `null`, "failure", nil},
		{"success", `{"id":"` + id + `","stage":"process","code":"local_processing_error"}`, "success", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var event ImageUsageEvent
			if err := json.Unmarshal([]byte(`{"diagnostic":`+tc.diagnostic+`}`), &event); err != nil {
				t.Fatal(err)
			}
			event.Seq, event.At, event.Outcome, event.Charge = 12, time.Now(), tc.outcome, "used"
			event.Stage, event.Code = "generate", "worker_failed"
			snapshot := ImageUsageSnapshot{UsageRevision: &revision, RecentUsage: []ImageUsageEvent{event}}
			if !snapshot.normalize() {
				t.Fatal("optional diagnostics invalidated the usage snapshot")
			}
			got := snapshot.RecentUsage[0].Diagnostic
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("diagnostic=%+v want=%+v", got, tc.want)
			}
		})
	}
}

func TestImageSupplyGeneratedImagesAcrossProducerUpgrade(t *testing.T) {
	now := time.Now().UTC()
	snapshot := func(revision int64, total *int64, successes ...int64) ImageRemoteAccount {
		s := ImageRemoteAccount{ImageUsageSnapshot: ImageUsageSnapshot{UsageRevision: &revision, SuccessfulImagesTotal: total}}
		for _, seq := range successes {
			s.RecentUsage = append(s.RecentUsage, ImageUsageEvent{Seq: seq, At: now, Outcome: "success", Charge: "used"})
		}
		return s
	}
	previous := snapshot(2, nil, 1, 2)
	check := func(in ImageRemoteAccount, want int64) {
		t.Helper()
		in.mergeUsage(previous)
		if got := in.successfulImages(); got != want {
			t.Fatalf("after %+v: got %d, want %d", in, got, want)
		}
		previous = in
	}
	total := int64(20)
	check(snapshot(2, &total, 1, 2), 20) // first absolute count has the same revision
	check(snapshot(2, &total, 1, 2), 20)
	check(snapshot(6, nil, 2, 4, 5), 22) // producer downgrade with overlapping window
	check(snapshot(4, &total, 2, 4), 22)
	check(ImageRemoteAccount{}, 22) // pre-telemetry producer
	total = 80
	check(snapshot(84, &total, 82, 83), 80) // actual count survives >64 events between reads
	total = 1
	check(snapshot(85, &total, 85), 81) // incremental evidence outruns reset/shorter baseline
}

func TestImageSupplyReadyReceiptCannotRestoreUnknownQuota(t *testing.T) {
	s, ctx, account := imageSupplyConfigured(t, true)
	login := directImageClaim(t, s, ctx, "login")
	if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "web-at", RefreshToken: "web-rt", ExpectedEmail: account.Email}); err != nil {
		t.Fatal(err)
	}
	control := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, control); err != nil {
		t.Fatal(err)
	}
	quota, revision := 4, int64(3)
	row := ImageRemoteAccount{SourceInstance: "auth", AccountID: account.ID, DesiredState: "active", State: "ready",
		OperationID: control.OperationID, AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision,
		CredentialRevision: 1, WebUserID: strptr("test-web-user"), QuotaRemaining: &quota,
		ImageUsageSnapshot: ImageUsageSnapshot{UsageRevision: &revision}}
	reconcile := func(wantReady, wantQuota int, wantBlock string, wantCooldown *time.Time) {
		t.Helper()
		if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
			t.Fatal(err)
		}
		list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Sort: "quota_desc"})
		if err != nil || len(list.Rows) != 1 || list.Overview == nil || list.Overview.Ready != wantReady ||
			list.Overview.QuotaRemaining != int64(wantReady*max(wantQuota, 0)) {
			t.Fatalf("list = %+v overview = %+v err = %v", list, list.Overview, err)
		}
		status := list.Rows[0].ImageSupply
		if status.QuotaRemaining == nil && wantQuota >= 0 || status.QuotaRemaining != nil && *status.QuotaRemaining != wantQuota ||
			status.DispatchBlockReason != wantBlock || (status.CooldownUntil == nil) != (wantCooldown == nil) ||
			wantCooldown != nil && !status.CooldownUntil.Equal(*wantCooldown) {
			t.Fatalf("status = %+v, want quota %d, block %q, cooldown %v", status, wantQuota, wantBlock, wantCooldown)
		}
	}
	reconcile(1, quota, "", nil)
	until := time.Date(2026, 12, 12, 5, 11, 41, 500000000, time.UTC)
	row.DispatchBlockReason, row.CooldownUntil = "image_poll_cooldown", &until
	reconcile(0, quota, "image_poll_cooldown", &until)
	older, invalid := revision-1, int64(-1)
	row.DispatchBlockReason, row.CooldownUntil = "", nil
	for _, staleRevision := range []int64{older, invalid} {
		row.UsageRevision = &staleRevision
		reconcile(0, quota, "image_poll_cooldown", &until)
	}
	row.UsageRevision, row.DispatchBlockReason = &revision, "image_poll_cooldown"
	reconcile(0, quota, "image_poll_cooldown", nil)
	row.DispatchBlockReason = ""
	reconcile(1, quota, "", nil)
	row.QuotaRemaining = nil
	reconcile(0, -1, "", nil)
	nextRevision := revision + 1
	row.UsageRevision, row.QuotaRemaining = &nextRevision, &quota
	reconcile(1, quota, "", nil)
	zero := 0
	row.State, row.QuotaRemaining, row.DispatchBlockReason = "quota_wait", &zero, "quota_zero"
	reconcile(0, 0, "quota_zero", nil)
	row.State, row.QuotaRemaining, row.DispatchBlockReason = "quota_wait", nil, "quota_unknown"
	row.CooldownUntil = &until
	reconcile(0, -1, "quota_unknown", &until)
	row.UsageRevision = nil
	row.State, row.QuotaRemaining, row.DispatchBlockReason, row.CooldownUntil = "ready", &quota, "", nil
	reconcile(1, quota, "", nil)
}

func TestImageRemoteAccountCooldownTime(t *testing.T) {
	for _, tc := range []struct {
		fields string
		want   string
	}{
		{`,"cooldown_until":"2026-12-12T13:11:41+08:00"`, "2026-12-12T05:11:41Z"},
		{`,"cooldown_until":"2026-12-12T13:11:41.5+08:00"`, "2026-12-12T05:11:41.5Z"},
		{"", ""},
		{`,"cooldown_until":null`, ""},
		{`,"cooldown_until":12345`, ""},
		{`,"cooldown_until":"next hour"`, ""},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			prior := time.Now()
			row := ImageRemoteAccount{CooldownUntil: &prior}
			payload := `{"account_id":12,"dispatch_block_reason":"image_poll_cooldown","usage_revision":3` + tc.fields + `}`
			if err := json.Unmarshal([]byte(payload), &row); err != nil {
				t.Fatal(err)
			}
			got := ""
			if row.CooldownUntil != nil {
				got = row.CooldownUntil.Format(time.RFC3339Nano)
			}
			if got != tc.want || row.AccountID != 12 || row.DispatchBlockReason != "image_poll_cooldown" || row.UsageRevision == nil || *row.UsageRevision != 3 {
				t.Fatalf("decoded receipt = %+v, want cooldown time %q", row, tc.want)
			}
		})
	}
}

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
	var retired []int64
	for _, tc := range []struct{ status, policy string }{
		{"deleted", "unknown"}, {"deactivated", "unknown"}, {"deleted_or_deactivated", "unknown"},
		{"active", "official_unavailable"}, {"discarded", "unknown"}, {"active", "discarded"},
	} {
		a := imageSupplyOAuth(t, s, tc.status+"-"+tc.policy+"@retired.test", "free", "fixture-at", "fixture-rt")
		exec("UPDATE accounts SET status=?,sub2_policy=? WHERE id=?", tc.status, tc.policy, a.ID)
		retired = append(retired, a.ID)
	}
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	binding := func(account int64, state string, quota any) {
		exec(`INSERT INTO image_bindings (source_instance,target_instance,auth_account_id,state,desired_state,managed_revision,accepted_revision,active_revision,credential_revision,remote_json,updated_at)
 VALUES('auth','image',?,?,'active',1,1,1,1,
 json_object('account_id',?,'source_instance','auth','state',?,'desired_state','active','web_user_id','test-user','operation_id','test-operation',
 'accepted_revision',1,'active_revision',1,'credential_revision',1,'quota_remaining',?),1)`, account, state, account, state, quota)
	}
	binding(ready, "ready", 15)
	binding(nullQuota, "ready", nil)
	binding(waiting, "quota_wait", 0)
	binding(outside, "ready", 30)
	// Removed bindings retain their history even after the primary account
	// goes away. An old-format binding contributes its recorded successes only.
	binding(9999, "removed", nil)
	exec(`UPDATE image_bindings SET remote_json=json_set(remote_json,'$.successful_images_total',72) WHERE auth_account_id=9999`)
	exec(`UPDATE image_bindings SET remote_json=json_set(remote_json,'$.recent_usage',json('[{"seq":1,"outcome":"success"},{"seq":2,"outcome":"failure","charge":"used"}]')) WHERE auth_account_id=?`, waiting)
	exec(`UPDATE image_bindings SET remote_json=json_set(remote_json,'$.last_used_at','2026-11-29T12:00:00Z','$.quota_total',35) WHERE auth_account_id=?`, outside)
	exec(`UPDATE image_bindings SET remote_json=json_set(remote_json,'$.last_used_at','2026-11-29T12:00:00.1Z','$.quota_total',5) WHERE auth_account_id=?`, waiting)
	// Terminal accounts disappear only after removal completes.
	// Their lifetime output remains included, including legacy bindings without
	// permanent/terminal flags and direct-image accounts.
	for i, id := range retired {
		binding(id, "removed", nil)
		exec(`UPDATE image_bindings SET enrollment_source=?,remote_json=json_set(remote_json,'$.successful_images_total',14)
 WHERE auth_account_id=?`, []string{imageSourceAuthFree, ImageSourceDirect}[i%2], id)
	}
	// An unrelated instance cannot affect either the coverage or the quota scale.
	exec(`INSERT INTO image_bindings (source_instance,target_instance,auth_account_id,state,remote_json,updated_at)
 VALUES('other','image',?,'ready','{"quota_remaining":1000,"successful_images_total":100}',1)`, ready)
	want := ImageSupplyOverview{FreeAvailable: 7, FreeReady: 2, FreeReadyAuthFree: 2, FreeCovered: 3, FreeCoveredAuthFree: 3, BindingsAuthFree: 5, FreeBoundOther: 1, FreeUnbound: 4, Backfill: 1,
		FirstFree: 1, Unknown: 1, NeedsCredentials: 1, Bindings: 5, Ready: 2, QuotaRemaining: 45, QuotaMax: 30,
		QuotaTotal: 35, QuotaTotalUnknown: 1, GeneratedImages: 157}
	for _, tc := range []struct {
		sort   string
		page   int
		wantID int64
	}{
		{"", 1, waiting}, {"last_used_desc", 2, outside}, {"last_used_desc", 3, ready},
		{"quota_asc", 1, waiting}, {"quota_asc", 2, ready}, {"quota_desc", 1, outside}, {"quota_desc", 4, nullQuota},
		{"generated_desc", 1, 9999}, {"generated_desc", 2, waiting}, {"generated_desc", 3, outside},
		{"generated_desc", 4, ready}, {"generated_desc", 5, nullQuota},
		{"generated_asc", 1, outside}, {"generated_asc", 2, ready}, {"generated_asc", 4, waiting}, {"generated_asc", 5, 9999},
	} {
		got, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Sort: tc.sort, Page: tc.page, PageSize: 1})
		if err != nil || got.Overview == nil || *got.Overview != want || got.Total != 5 || len(got.Rows) != 1 || got.Rows[0].AccountID != tc.wantID {
			t.Fatalf("sort %q page %d: overview=%+v rows=%+v err=%v", tc.sort, tc.page, got.Overview, got.Rows, err)
		}
		if tc.wantID == waiting && *got.Rows[0].ImageSupply.SuccessfulImagesTotal != 1 {
			t.Fatal("old-format row disagrees with overview")
		}
	}
	filtered, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Q: "no-matches"})
	if err != nil || filtered.Total != 0 || filtered.Overview == nil || *filtered.Overview != want {
		t.Fatalf("filtered overview=%+v total=%d err=%v", filtered.Overview, filtered.Total, err)
	}
	filtered, err = s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Q: "example.test", Sort: "generated_desc", PageSize: 1})
	if err != nil || filtered.Total != 4 || filtered.Overview == nil || *filtered.Overview != want || len(filtered.Rows) != 1 || filtered.Rows[0].AccountID != waiting {
		t.Fatalf("filtered generated order=%+v err=%v", filtered, err)
	}
	candidates, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{View: "backfill"})
	if err != nil || candidates.Total != 3 || candidates.Overview != nil {
		t.Fatalf("backfill=%+v err=%v", candidates, err)
	}
	for _, id := range retired {
		account, err := s.GetAccountByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, query := range []string{account.Email, fmt.Sprint(id)} {
			list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Q: query})
			if err != nil || list.Total != 0 || len(list.Rows) != 0 || *list.Overview != want {
				t.Fatalf("retired search %q: %+v, %v", query, list, err)
			}
		}
	}
	for _, state := range []string{"removing", "review_required"} {
		exec("UPDATE image_bindings SET state=? WHERE auth_account_id=?", state, retired[0])
		list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Q: fmt.Sprint(retired[0])})
		if err != nil || list.Total != 1 || len(list.Rows) != 1 || list.Overview.Bindings != want.Bindings+1 {
			t.Fatalf("unfinished removal %q hidden: %+v, %v", state, list, err)
		}
	}
	exec("UPDATE image_bindings SET permanent=1 WHERE auth_account_id=9999")
	list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{Q: "9999"})
	if err != nil || list.Total != 0 || len(list.Rows) != 0 || list.Overview == nil ||
		list.Overview.Bindings != want.Bindings || list.Overview.GeneratedImages != want.GeneratedImages {
		t.Fatalf("permanent removal without account: %+v, %v", list, err)
	}
}
