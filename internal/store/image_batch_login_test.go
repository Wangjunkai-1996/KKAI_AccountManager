package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func directImageStore(t *testing.T) (*Store, context.Context, string) {
	t.Helper()
	s, dir := testStore(t)
	ctx := context.Background()
	if err := s.ConfigureImageSupply(ctx, "auth", "image"); err != nil {
		t.Fatal(err)
	}
	return s, ctx, dir
}

func directImageRequest(n int) ImageLoginRequest {
	return ImageLoginRequest{RequestKey: fmt.Sprintf("image-login-4366314c-635f-4c4c-a2b3-%012x", n),
		Email: "personal@example.test", Password: "fixture-password"}
}

func admitDirectImage(t *testing.T, s *Store, ctx context.Context, req ImageLoginRequest) ImageLoginReceipt {
	t.Helper()
	receipt, replayed, err := s.SubmitImageLoginRequest(ctx, req)
	if err != nil || replayed || receipt.Disposition != "accepted" || receipt.EnrollmentSource != ImageSourceDirect {
		t.Fatalf("direct admission = %+v replayed=%v err=%v", receipt, replayed, err)
	}
	return receipt
}

func directImageQuery(t *testing.T, s *Store, ctx context.Context, keys ...string) []ImageLoginQueryItem {
	t.Helper()
	query, err := s.QueryImageLoginRequests(ctx, keys)
	if err != nil || !query.Success || len(query.Items) != len(keys) {
		t.Fatalf("query = %+v err=%v", query, err)
	}
	return query.Items
}

func directImageClaim(t *testing.T, s *Store, ctx context.Context, lane string) ImageTask {
	t.Helper()
	task, err := s.ClaimImageTask(ctx, lane)
	if err != nil || task == nil {
		t.Fatalf("%s task = %+v err=%v", lane, task, err)
	}
	return *task
}

func directImageInstall(t *testing.T, s *Store, ctx context.Context, r ImageLoginReceipt) ImageRemoteAccount {
	t.Helper()
	login := directImageClaim(t, s, ctx, "login")
	if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "fixture-web-at", RefreshToken: "fixture-web-rt", ExpectedEmail: *r.Email}); err != nil {
		t.Fatal(err)
	}
	control := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, control); err != nil {
		t.Fatal(err)
	}
	quota := 4
	row := ImageRemoteAccount{SourceInstance: "auth", AccountID: r.AccountID, OperationID: control.OperationID, DesiredState: "active",
		State: "ready", AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision, CredentialRevision: 1,
		WebUserID: strptr("web-user"), WorkspaceID: strptr("personal-workspace"), PlanType: strptr("free"), QuotaRemaining: &quota}
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatal(err)
	}
	return row
}

const imageQuotaFragment = `"quota_mode":"unreported","quota_remaining":null,"quota_reset_at":null,"quota_checked_at":"2026-12-15T09:59:00.000000Z","checked_at":"2026-12-15T09:59:00.000000Z"`

func TestImageQuotaEvidenceDecode(t *testing.T) {
	for _, invalid := range []string{
		`"quota_mode":"invalid",` + imageQuotaFragment,
		`"quota_remaining":4,` + imageQuotaFragment,
		`"quota_reset_at":null,` + imageQuotaFragment,
		`"quota_checked_at":null,` + imageQuotaFragment,
		`"checked_at":null,` + imageQuotaFragment,
		`"QUOTA_MODE":"unreported",` + imageQuotaFragment,
		`"quota_mode":"unreported","quota_remaining":null`,
		`"quota_mode":"unreported","quota_reset_at":null`,
		`"quota_mode":"unreported","quota_remaining":2,"quota_reset_at":null`,
		`"quota_mode":"unreported","quota_remaining":null,"quota_reset_at":"0001-01-01T00:00:00Z"`,
		`"quota_mode":"invalid","quota_remaining":4`,
		`"quota_mode":null,"quota_remaining":4`,
	} {
		var row ImageRemoteAccount
		if err := json.Unmarshal([]byte("{"+invalid+"}"), &row); err == nil {
			t.Errorf("accepted conflicting fields %s", invalid)
		}
		if row.QuotaMode != "" || row.QuotaRemaining != nil {
			t.Errorf("invalid quota survived decoding %s", invalid)
		}
	}
}

func TestImageQuotaEvidenceWindow(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	checked := now.Add(-time.Minute)
	at := func(stamp time.Time) string { return `"` + stamp.Format(time.RFC3339Nano) + `"` }
	for _, tc := range []struct {
		name, reset string
		valid       bool
	}{
		{"null", "null", true},
		{"before_check", at(checked.Add(-time.Microsecond)), true},
		{"at_check", at(checked), true},
		{"after_check", at(checked.Add(time.Microsecond)), false},
		{"before_read", at(now.Add(-time.Microsecond)), false},
		{"at_read", at(now), false},
		{"after_read", at(now.Add(time.Microsecond)), true},
		{"old_check", "null", true},
		{"future_check", "null", false},
		{"different_times", "null", false},
		{"missing_time", "null", false},
		{"blocked", "null", false},
		{"uncertain", "null", false},
		{"uncertain_positive", "null", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fragment := strings.Replace(imageQuotaFragment, `"quota_reset_at":null`, `"quota_reset_at":`+tc.reset, 1)
			switch tc.name {
			case "old_check":
				fragment = strings.ReplaceAll(fragment, "09:59:00", "08:59:00")
			case "future_check":
				fragment = strings.ReplaceAll(fragment, "09:59:00", "10:00:01")
			case "different_times":
				fragment = strings.Replace(fragment, "09:59:00", "09:59:01", 1)
			case "missing_time":
				fragment = strings.Replace(fragment, `,"checked_at":"2026-12-15T09:59:00.000000Z"`, "", 1)
			case "blocked":
				fragment += `,"dispatch_block_reason":"generation_lease"`
			case "uncertain":
				fragment += `,"quota_uncertain":true`
			case "uncertain_positive":
				fragment = strings.Replace(fragment, `"quota_mode":"unreported","quota_remaining":null`, `"quota_uncertain":true,"quota_remaining":4`, 1)
			}
			var row ImageRemoteAccount
			if err := json.Unmarshal([]byte("{"+fragment+"}"), &row); err != nil {
				t.Fatal(err)
			}
			row.AccountID, row.SourceInstance, row.OperationID = 2, "auth", "sample"
			row.State, row.DesiredState = "ready", "active"
			row.AcceptedRevision, row.ActiveRevision, row.CredentialRevision = 1, 1, 1
			row.WebUserID, row.WorkspaceID, row.PlanType = strptr("user"), strptr("space"), strptr("free")
			s, ctx, _ := directImageStore(t)
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.db.ExecContext(ctx, `INSERT INTO image_bindings
 (source_instance,target_instance,auth_account_id,managed_revision,accepted_revision,active_revision,
 credential_revision,desired_state,state,web_user_id,remote_json,updated_at,enrollment_source)
 VALUES('auth','image',2,1,1,1,1,'active','ready','user',?,1,'direct_image')`, string(raw)); err != nil {
				t.Fatal(err)
			}
			cfg := imageConfig{Source: "auth", Target: "image", ImageSupplySettings: ImageSupplySettings{Configured: true, LastReconciledAt: &now}}
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			got, err := imageSupplyRow(ctx, tx, cfg, 2, false, now)
			if err != nil || got.ImageSupply == nil || got.ImageSupply.Schedulable != tc.valid || !reflect.DeepEqual(got.ImageSupply.QuotaRemaining, row.QuotaRemaining) {
				t.Fatalf("unexpected readback %+v err=%v", got.ImageSupply, err)
			}
			if row.QuotaUncertain && (got.ImageSupply.DispatchBlockReason != "quota_unknown" || got.ImageSupply.QuotaMode != "") {
				t.Fatalf("uncertain evidence must be blocked: %+v", got.ImageSupply)
			}
			overview, err := imageSupplyOverview(ctx, tx, cfg, now)
			want := boolInt(tc.valid)
			if err != nil || overview.Ready != want || overview.QuotaUnknown != want || overview.QuotaTotalUnknown != want || overview.QuotaRemaining != 0 {
				t.Fatalf("unexpected quota totals %+v err=%v", overview, err)
			}
		})
	}
}

func TestImageQuotaMergeHistory(t *testing.T) {
	checked := time.Date(2026, 12, 15, 9, 59, 0, 0, time.UTC)
	newer, reset := checked.Add(time.Minute), checked.Add(time.Hour)
	rev, total, successes := int64(7), 5, int64(20)
	zero, balance, updated := 0, 3, 2
	old := ImageRemoteAccount{SourceInstance: "auth", AccountID: 1, OperationID: "test-op", State: "ready",
		QuotaRemaining: &balance, QuotaCheckedAt: &checked, CheckedAt: &checked, QuotaResetAt: &reset,
		ImageUsageSnapshot: ImageUsageSnapshot{UsageRevision: &rev, SuccessfulImagesTotal: &successes,
			QuotaTotal: &total, CycleSuccessRanges: [][]int{{1, 2}}, LastUsedAt: &checked}}
	row := old
	row.CheckedAt, row.QuotaCheckedAt, row.QuotaRemaining = &newer, &newer, &updated
	row.mergeUsage(old)
	if row.QuotaRemaining == nil || *row.QuotaRemaining != updated || !row.QuotaCheckedAt.Equal(newer) {
		t.Fatalf("new check lost on unchanged usage revision %+v", row)
	}
	unreported := row
	unreported.QuotaMode, unreported.QuotaRemaining = "unreported", nil
	unreported.mergeUsage(old)
	if unreported.QuotaMode != "unreported" || unreported.QuotaRemaining != nil || !unreported.QuotaCheckedAt.Equal(newer) ||
		unreported.QuotaTotal != nil || len(unreported.CycleSuccessRanges) != 0 || unreported.successfulImages() != successes {
		t.Fatalf("old quota leaked into unreported evidence %+v", unreported)
	}
	later := newer.Add(time.Minute)
	row.CheckedAt, row.QuotaCheckedAt = &later, &later
	row.mergeUsage(unreported)
	if row.QuotaMode != "" || row.QuotaRemaining == nil || *row.QuotaRemaining != updated {
		t.Fatalf("new numeric observation lost %+v", row)
	}
	stale := rev - 1
	nextCycle := reset.Add(time.Hour)
	for _, tc := range []string{"unknown", "zero", "conflict", "regressed", "cycle_changed", "new_identity", "older_check"} {
		t.Run(tc, func(t *testing.T) {
			next := old
			switch tc {
			case "unknown":
				next.QuotaRemaining, next.QuotaCheckedAt = nil, nil
			case "zero":
				next.QuotaRemaining = &zero
			case "conflict":
				next.QuotaMode = "unreported"
			case "regressed":
				next.UsageRevision, next.QuotaRemaining, next.QuotaMode = &stale, nil, "unreported"
			case "cycle_changed":
				next.UsageRevision, next.QuotaResetAt = &stale, &nextCycle
			case "new_identity":
				next.UsageRevision, next.WorkspaceID = &stale, strptr("changed")
			case "older_check":
				next.mergeUsage(unreported)
			}
			if tc != "older_check" {
				next.mergeUsage(old)
			}
			if next.QuotaMode != "" || next.QuotaRemaining != nil && *next.QuotaRemaining != 0 ||
				tc == "zero" && next.QuotaRemaining == nil || next.successfulImages() != successes ||
				next.LastUsedAt == nil || !next.LastUsedAt.Equal(checked) {
				t.Fatalf("invalid balance or lost history %+v", next)
			}
			if (tc == "cycle_changed" || tc == "new_identity") && (next.QuotaTotal != nil || len(next.CycleSuccessRanges) != 0) {
				t.Fatalf("inherited an unrelated cycle %+v", next)
			}
		})
	}
}

func TestImageBatchLoginQuotaUnknownRuntime(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	r := admitDirectImage(t, s, ctx, directImageRequest(1))
	login := directImageClaim(t, s, ctx, "login")
	if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "fixture-web-at", RefreshToken: "fixture-web-rt", ExpectedEmail: *r.Email}); err != nil {
		t.Fatal(err)
	}
	control := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, control); err != nil {
		t.Fatal(err)
	}
	revision, quota, total := int64(5), 4, 8
	checked := time.Now().UTC()
	recheck := checked.Add(time.Minute)
	row := ImageRemoteAccount{SourceInstance: "auth", AccountID: r.AccountID, OperationID: control.OperationID, DesiredState: "active",
		State: "quota_wait", AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision, CredentialRevision: 1,
		WebUserID: strptr("web-user"), WorkspaceID: strptr("personal-workspace"), PlanType: strptr("free"),
		ImageUsageSnapshot: ImageUsageSnapshot{UsageRevision: &revision, QuotaTotal: &total}}
	reconcile := func(got ImageRemoteAccount) {
		t.Helper()
		if err := s.ReconcileImageAccount(ctx, "image", got); err != nil {
			t.Fatal(err)
		}
	}
	history := func() ImageOperationHistory {
		t.Helper()
		got, err := s.GetImageOperationHistory(ctx, control.OperationID)
		if err != nil || got == nil {
			t.Fatalf("operation=%+v err=%v", got, err)
		}
		return *got
	}
	read := func(reason string, wantQuota *int, ready int) *ImageSupplyStatus {
		t.Helper()
		list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{})
		if err != nil || len(list.Rows) != 1 || list.Overview == nil || list.Overview.Ready != ready {
			t.Fatalf("list=%+v err=%v", list, err)
		}
		got := list.Rows[0].ImageSupply
		if got == nil || got.DispatchBlockReason != reason ||
			(got.QuotaRemaining == nil) != (wantQuota == nil) || wantQuota != nil && *got.QuotaRemaining != *wantQuota {
			t.Fatalf("supply=%+v want blocker=%q quota=%v", got, reason, wantQuota)
		}
		if ready == 1 && (list.Overview.QuotaRemaining != int64(quota) || list.Overview.QuotaTotal != int64(total) || list.Overview.QuotaMax != int64(quota)) ||
			ready == 0 && (list.Overview.QuotaRemaining != 0 || list.Overview.QuotaTotal != 0 || list.Overview.QuotaMax != 0) {
			t.Fatalf("overview=%+v", list.Overview)
		}
		return got
	}
	reconcile(row)
	if h := history(); h.TaskState != "running" || h.OperationOutcome != "unknown" {
		t.Fatalf("pending operation=%+v", h)
	}
	var hasPayload bool
	if err := s.db.QueryRowContext(ctx, "SELECT payload_cipher IS NOT NULL FROM image_tasks WHERE id=?", control.ID).Scan(&hasPayload); err != nil || !hasPayload {
		t.Fatalf("retained payload=%t err=%v", hasPayload, err)
	}
	candidate := row
	candidate.QuotaRemaining, candidate.DispatchBlockReason = &quota, "quota_stale"
	reconcile(candidate)
	if h := history(); h.TaskState != "running" || h.OperationOutcome != "unknown" {
		t.Fatalf("unverified balance accepted=%+v", h)
	}
	candidate = row
	candidate.State = "ready"
	if err := s.ReconcileImageAccount(ctx, "image", candidate); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("ready without a verified balance err=%v", err)
	}
	row.State, row.QuotaRemaining, row.QuotaCheckedAt = "ready", &quota, &checked
	reconcile(row)
	installed := history()
	if installed.TaskState != "done" || installed.OperationOutcome != "installed" {
		t.Fatalf("installed operation=%+v", installed)
	}
	read("", &quota, 1)
	row.DispatchBlockReason = "generation_lease"
	reconcile(row)
	read("generation_lease", &quota, 0)
	row.DispatchBlockReason = "unrecognized_remote_payload"
	reconcile(row)
	read("unknown", &quota, 0)
	row.DispatchBlockReason = ""
	reconcile(row)
	read("", &quota, 1)

	olderRevision, olderQuota := revision-1, quota-1
	olderTime := checked.Add(-time.Minute)
	candidate = row
	candidate.UsageRevision, candidate.QuotaRemaining, candidate.QuotaCheckedAt = &olderRevision, &olderQuota, &olderTime
	reconcile(candidate)
	if got := read("", &quota, 1); got.QuotaCheckedAt == nil || !got.QuotaCheckedAt.Equal(checked) {
		t.Fatalf("older receipt replaced quota evidence=%+v", got)
	}
	candidate = row
	candidate.QuotaCheckedAt = nil
	reconcile(candidate)
	if got := read("", &quota, 1); got.QuotaCheckedAt != nil {
		t.Fatalf("legacy receipt retained unsupported timestamp=%+v", got)
	}
	reconcile(row)
	if got := read("", &quota, 1); got.QuotaCheckedAt == nil || !got.QuotaCheckedAt.Equal(checked) {
		t.Fatalf("current matching receipt did not restore timestamp=%+v", got)
	}

	row.State, row.QuotaRemaining = "quota_wait", nil
	candidate = row
	candidate.WorkspaceID = strptr("different-workspace")
	if err := s.ReconcileImageAccount(ctx, "image", candidate); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("workspace mismatch err=%v", err)
	}
	reconcile(row) // Legacy receipt with the same usage revision.
	read("", nil, 0)
	row.DispatchBlockReason, row.QuotaRecheckNotBefore = "quota_unknown", &recheck
	row.Observation = &ImageObservation{ID: "quota-check", Code: "quota_exhausted", ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision}
	reconcile(row)
	if got := read("quota_unknown", nil, 0); got.QuotaObservationCode != "quota_exhausted" ||
		got.QuotaRecheckNotBefore == nil || !got.QuotaRecheckNotBefore.Equal(recheck) || got.QuotaCheckedAt == nil || !got.QuotaCheckedAt.Equal(checked) {
		t.Fatalf("quota wait=%+v", got)
	}
	if got := history(); got.TaskState != "done" || got.OperationOutcome != "installed" || !got.OperationObservedAt.Equal(*installed.OperationObservedAt) {
		t.Fatalf("operation changed=%+v", got)
	}
	nextRevision := revision + 1
	row.UsageRevision = &nextRevision
	row.State, row.QuotaRemaining, row.DispatchBlockReason = "ready", &quota, ""
	row.QuotaRecheckNotBefore, row.Observation = nil, nil
	reconcile(row)
	read("", &quota, 1)

	row.State, row.QuotaRemaining = "reauth_required", nil
	if err := s.ReconcileImageAccount(ctx, "image", row); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("authorization state without evidence err=%v", err)
	}
	httpStatus := 401
	row.Observation = &ImageObservation{ID: "auth-invalid", Kind: "auth_invalid", Code: "upstream_401", Stage: "quota",
		SourceEndpoint: strptr("web_conversation_init"), HTTPStatus: &httpStatus, ObservedWebUserID: row.WebUserID,
		ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision, CheckedAt: checked}
	reconcile(row)
	if got := read("", nil, 0); got.State != "recovering" || got.CurrentTask == nil || !got.CurrentTask.Reauthorization ||
		got.CurrentTask.Trigger == nil || got.CurrentTask.Trigger.Code != "upstream_401" {
		t.Fatalf("reauthorization with quota unknown=%+v", got)
	}
	// The recovery control task reads the previous operation before its PUT.
	reconcile(row)
	if got := read("", nil, 0); got.State != "recovering" || got.CurrentTask == nil || !got.CurrentTask.Reauthorization {
		t.Fatalf("old active receipt replaced pending recovery=%+v", got)
	}
	if got := history(); got.OperationOutcome != "installed" || !got.OperationObservedAt.Equal(*installed.OperationObservedAt) {
		t.Fatalf("original installed result changed=%+v", got)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := retireImageBindingsTx(ctx, tx, r.AccountID, "official_terminal"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	reconcile(row)
	if got := read("", nil, 0); got.State != "removing" || got.CurrentTask == nil || got.CurrentTask.Reauthorization {
		t.Fatalf("old active receipt blocked permanent removal=%+v", got)
	}
}

func TestImageBatchLoginEmailCodeRequestHash(t *testing.T) {
	s, _, _ := directImageStore(t)
	cfg := imageConfig{Source: "auth", Target: "image"}
	req := directImageRequest(1)
	legacy, err := json.Marshal([]any{"image-login-request:v1", cfg.Source, cfg.Target, req.RequestKey,
		req.Email, req.Password, req.TOTPSecret, req.ExpectedOperationID, req.ExpectedRevision})
	if err != nil {
		t.Fatal(err)
	}
	digest := hmac.New(sha256.New, s.imageRequestHMACKey)
	digest.Write(legacy)
	want := fmt.Sprintf("v1:%x", digest.Sum(nil))
	if got := s.imageLoginRequestHash(cfg, req); got != want {
		t.Fatal("legacy request hash changed")
	}
	req.EmailCodeURL = "https://api.icmail.pro/api/free/v4/getcode?id=fixture@example.test"
	if s.imageLoginRequestHash(cfg, req) == want {
		t.Fatal("mailbox URL did not affect the request hash")
	}
}

func TestImageBatchLoginConcurrentReceipts(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	type result struct {
		r        ImageLoginReceipt
		replayed bool
		err      error
	}
	start, done := make(chan struct{}), make(chan result, 3)
	for _, n := range []int{1, 1, 2} {
		go func(n int) {
			<-start
			r, replayed, err := s.SubmitImageLoginRequest(ctx, directImageRequest(n))
			if errors.Is(err, ErrAccountBusy) {
				// A losing new write can re-check the same key immediately after the winner, below.
				done <- result{r: ImageLoginReceipt{RequestKey: directImageRequest(n).RequestKey}, err: err}
				return
			}
			done <- result{r, replayed, err}
		}(n)
	}
	close(start)
	got := []result{<-done, <-done, <-done}
	var operation string
	accepted := 0
	for _, g := range got {
		if errors.Is(g.err, ErrAccountBusy) {
			req := directImageRequest(1)
			if g.r.RequestKey == directImageRequest(2).RequestKey {
				req = directImageRequest(2)
			}
			g.r, g.replayed, g.err = s.SubmitImageLoginRequest(ctx, req)
		}
		if g.err != nil || g.r.OperationID == "" {
			t.Fatalf("submission %+v", g)
		}
		if operation != "" && g.r.OperationID != operation {
			t.Fatalf("duplicate intent %+v", g.r)
		}
		operation = g.r.OperationID
		if !g.replayed && g.r.Disposition == "accepted" {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d operations", accepted)
	}
	keys := []string{directImageRequest(2).RequestKey, directImageRequest(3).RequestKey, directImageRequest(1).RequestKey}
	items := directImageQuery(t, s, ctx, keys...)
	for i, item := range items {
		if item.RequestKey != keys[i] || item.Found != (i != 1) || item.Found && item.Receipt.OperationID != operation {
			t.Fatalf("query item %d = %+v", i, item)
		}
	}
}

func TestImageBatchLoginExistingBindingControls(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	first := admitDirectImage(t, s, ctx, directImageRequest(1))
	lease, err := s.AcquireAccountRecovery(ctx, first.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	q, replayed, err := s.SubmitImageLoginRequest(ctx, directImageRequest(2))
	lease.Release()
	if err != nil || replayed || q.Disposition != "already_running" || q.OperationID != first.OperationID {
		t.Fatalf("association tried to get worker lease: %+v replay=%v err=%v", q, replayed, err)
	}
	directImageInstall(t, s, ctx, first)
	q, replayed, err = s.SubmitImageLoginRequest(ctx, directImageRequest(3))
	if err != nil || replayed || q.Disposition != "already_bound" || q.OperationOutcome != "installed" {
		t.Fatalf("healthy association: %+v replay=%v err=%v", q, replayed, err)
	}
	_, _, err = s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "pause-image", AccountID: first.AccountID, Action: "pause", ExpectedRevision: q.ControlRevision})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.SubmitImageLoginRequest(ctx, directImageRequest(4)); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("paused binding submission: %v", err)
	}
	if err = s.DeleteAccountByID(ctx, first.AccountID); err != nil {
		t.Fatal(err)
	}
	history := directImageQuery(t, s, ctx, first.RequestKey)[0].Receipt
	if history.Email != nil || history.OperationOutcome != "installed" || history.Relation != "superseded" {
		t.Fatalf("deleted account history %+v", history)
	}
}

func TestImageBatchLoginRetainsLateDeliveryAcceptance(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	first := admitDirectImage(t, s, ctx, directImageRequest(1))
	login := directImageClaim(t, s, ctx, "login")
	if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "fixture-at", RefreshToken: "fixture-rt", ExpectedEmail: *first.Email}); err != nil {
		t.Fatal(err)
	}
	sent := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, sent); err != nil {
		t.Fatal(err)
	}
	pause, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "pause-before-delivery-readback", AccountID: first.AccountID,
		Action: "pause", ExpectedRevision: first.ControlRevision})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.NextSupersededImageTask(ctx)
	if err != nil || pending == nil || pending.OperationID != sent.OperationID {
		t.Fatalf("superseded readback = %+v, %v", pending, err)
	}
	read := func() *ImageLoginReceipt {
		t.Helper()
		query, err := s.QueryImageLoginRequests(ctx, []string{first.RequestKey}, ImageLoginQueryOptions{TimelineRequestKey: first.RequestKey})
		if err != nil || len(query.Items) != 1 || query.Items[0].Receipt == nil {
			t.Fatalf("query = %+v, %v", query, err)
		}
		return query.Items[0].Receipt
	}
	if before := read(); before.Timeline.Steps["apply"].State == "done" {
		t.Fatalf("local sent checkpoint proved delivery: %+v", before.Timeline)
	}
	remote := ImageRemoteAccount{SourceInstance: sent.SourceInstance, AccountID: sent.AccountID, OperationID: sent.OperationID,
		DesiredState: "active", State: "pending_validation", AcceptedRevision: sent.ManagedRevision}
	reconcile := func(remote ImageRemoteAccount) {
		t.Helper()
		if err := s.ReconcileSupersededImageTask(ctx, *pending, &remote, time.Now().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(remote)
	got := read()
	accepted := got.Timeline.Steps["apply"]
	if accepted.State != "done" || accepted.ObservedAt == nil || got.Timeline.Steps["verify"].State != "unknown" ||
		got.OperationOutcome != "unknown" || got.BindingOperationID != nil || got.AcceptedRevision != 0 || got.ActiveRevision != 0 ||
		got.SupersededByOperationID == nil || *got.SupersededByOperationID != pause.OperationID {
		t.Fatalf("late readback changed target binding or lost historical acceptance: %+v / %+v", got, got.Timeline)
	}
	reconcile(remote)
	if repeated := read().Timeline.Steps["apply"].ObservedAt; repeated == nil || !repeated.Equal(*accepted.ObservedAt) {
		t.Fatalf("repeated acceptance changed its observation time: %v → %v", accepted.ObservedAt, repeated)
	}
}

func TestImageBatchLoginCredentialConflict(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := directImageRequest(1)
	a, err := s.UpsertCredentials(ctx, Credentials{Email: req.Email, Password: req.Password, TOTPSecret: "JBSWY3DPEHPK3PXP"})
	if err != nil {
		t.Fatal(err)
	}
	wrong := req
	wrong.Password += " wrong"
	if _, _, err = s.SubmitImageLoginRequest(ctx, wrong); !errors.Is(err, ErrImageCredentialsReview) {
		t.Fatalf("different password: %v", err)
	}
	wrong = req
	wrong.TOTPSecret = "KRSXG5DSNFXGOIDB"
	if _, _, err = s.SubmitImageLoginRequest(ctx, wrong); !errors.Is(err, ErrImageCredentialsReview) {
		t.Fatalf("different totp: %v", err)
	}
	r := admitDirectImage(t, s, ctx, req)
	if r.AccountID != a.ID {
		t.Fatalf("changed identity %+v", r)
	}
	if _, _, err = s.SubmitImageLoginRequest(ctx, wrong); !errors.Is(err, ErrImageRequestConflict) {
		t.Fatalf("same key, other input: %v", err)
	}
	creds, err := s.GetCredentialsByID(ctx, a.ID)
	if err != nil || creds.TOTPSecret != "JBSWY3DPEHPK3PXP" || creds.Password != req.Password {
		t.Fatal("first submission rewrote stored login data")
	}
	input := directImageClaim(t, s, ctx, "login")
	if input.InputCredentialRevision != 1 {
		t.Fatalf("same input advanced revision: %+v", input)
	}
}

func TestImageBatchLoginLegacyMailboxAdmission(t *testing.T) {
	const mailbox = "https://api.icmail.pro/api/free/v4/getcode?id=fixture@example.test"
	const otherMailbox = "https://api.icmail.pro/api/free/v4/getcode?id=other@example.test"
	for _, tc := range []struct {
		name, saved, submitted, password, totp string
		conflict                               bool
		wantRevision                           int64
	}{
		{name: "fill missing", submitted: mailbox, wantRevision: 2},
		{name: "matching", saved: mailbox, submitted: mailbox, wantRevision: 1},
		{name: "omitted", saved: mailbox, wantRevision: 1},
		{name: "different link", saved: mailbox, submitted: otherMailbox, conflict: true},
		{name: "wrong password", submitted: mailbox, password: "wrong-password", conflict: true},
		{name: "wrong totp", submitted: mailbox, totp: "KRSXG5DSNFXGOIDB", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := directImageStore(t)
			req := directImageRequest(1)
			original := Credentials{Email: req.Email, Password: req.Password, TOTPSecret: "JBSWY3DPEHPK3PXP", Proxy: "direct", EmailCodeURL: tc.saved}
			a, err := s.UpsertCredentials(ctx, original)
			if err != nil {
				t.Fatal(err)
			}
			req.EmailCodeURL, req.TOTPSecret = tc.submitted, tc.totp
			if tc.password != "" {
				req.Password = tc.password
			}
			r, _, err := s.SubmitImageLoginRequest(ctx, req)
			wantMailbox := tc.saved
			if tc.conflict {
				if !errors.Is(err, ErrImageCredentialsReview) {
					t.Fatalf("expected credential review, got %v", err)
				}
				if task, err := s.ClaimImageTask(ctx, "login"); err != nil || task != nil {
					t.Fatal("rejected admission created login work")
				}
			} else {
				if err != nil || r.Disposition != "accepted" || r.AccountID != a.ID {
					t.Fatalf("admission: %+v %v", r, err)
				}
				if tc.submitted != "" {
					wantMailbox = tc.submitted
				}
				if again, replayed, err := s.SubmitImageLoginRequest(ctx, req); err != nil || !replayed || again.OperationID != r.OperationID {
					t.Fatalf("replay: %+v %v %v", again, replayed, err)
				}
				if task := directImageClaim(t, s, ctx, "login"); task.InputCredentialRevision != tc.wantRevision {
					t.Fatalf("task input revision = %d, want %d", task.InputCredentialRevision, tc.wantRevision)
				}
			}
			got, err := s.GetCredentialsByID(ctx, a.ID)
			if err != nil || got.EmailCodeURL != wantMailbox || got.Password != original.Password || got.TOTPSecret != original.TOTPSecret || got.Proxy != original.Proxy {
				t.Fatal("admission corrupted stored credentials")
			}
		})
	}
}

func TestImageBatchLoginLegacyMailboxRollback(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := directImageRequest(1)
	a, err := s.UpsertCredentials(ctx, Credentials{Email: req.Email, Password: req.Password})
	if err != nil {
		t.Fatal(err)
	}
	req.EmailCodeURL = "https://api.icmail.pro/api/free/v4/getcode?id=fixture@example.test"
	if _, err := s.db.Exec(`CREATE TRIGGER reject_image_admission BEFORE INSERT ON image_tasks BEGIN SELECT RAISE(ABORT,'admission failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SubmitImageLoginRequest(ctx, req); err == nil {
		t.Fatal("admission unexpectedly succeeded")
	}
	if got, err := s.GetCredentialsByID(ctx, a.ID); err != nil || got.EmailCodeURL != "" {
		t.Fatal("failed admission committed a mailbox")
	}
	if _, err := s.db.Exec(`DROP TRIGGER reject_image_admission`); err != nil {
		t.Fatal(err)
	}
	admitDirectImage(t, s, ctx, req)
	if task := directImageClaim(t, s, ctx, "login"); task.InputCredentialRevision != 2 {
		t.Fatal("failed admission advanced the stored revision")
	}
}

func TestImageDirectInputRevisionAndOrdinaryObservation(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := directImageRequest(1)
	r := admitDirectImage(t, s, ctx, req)
	directImageInstall(t, s, ctx, r)
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: req.Email, Password: req.Password})
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	if err = s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "team", ChatGPTAccountID: "unrelated-workspace", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	history := directImageQuery(t, s, ctx, r.RequestKey)[0].Receipt
	if history.Relation != "current" || history.BindingState == nil || *history.BindingState != "ready" {
		t.Fatalf("ordinary observation changed direct binding: %+v", history)
	}
	_, _, err = s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "pause-before-replace", AccountID: r.AccountID, Action: "pause",
		ExpectedRevision: history.ControlRevision, ExpectedSourceVersion: attempt.ID})
	if err != nil {
		t.Fatal(err)
	}
	control := directImageClaim(t, s, ctx, "control")
	if err = s.MarkImageTaskSent(ctx, control); err != nil {
		t.Fatal(err)
	}
	if err = s.ReconcileImageAccount(ctx, "image", ImageRemoteAccount{SourceInstance: "auth", AccountID: r.AccountID, OperationID: control.OperationID,
		DesiredState: "paused", State: "paused", AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision, CredentialRevision: 1, WebUserID: strptr("web-user")}); err != nil {
		t.Fatal(err)
	}
	row := imageSupplyBindingRow(t, s, ctx, account.ID)
	_, _, err = s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "resume-before-replace", AccountID: r.AccountID, Action: "resume",
		ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: attempt.ID})
	if err != nil {
		t.Fatal(err)
	}
	old := directImageClaim(t, s, ctx, "login")
	if old.InputCredentialRevision != 1 {
		t.Fatalf("same credential advanced version: %+v", old)
	}
	changed := "changed-password"
	if _, err = s.PatchAccountCredentials(ctx, r.AccountID, CredentialPatch{Password: &changed, ContinuationTarget: "none"}, false); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveImageLoginResult(ctx, old, ImageCredentials{AccessToken: "stale-at", RefreshToken: "stale-rt", ExpectedEmail: req.Email}); !errors.Is(err, ErrImageStale) {
		t.Fatalf("stale worker write: %v", err)
	}
	if next, err := s.ClaimImageTask(ctx, "login"); err != nil || next != nil {
		t.Fatalf("old inputs became dispatchable: %+v %v", next, err)
	}
}

func TestImageDirectRemainsActiveAfterOrdinaryPlanChange(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := directImageRequest(1)
	r := admitDirectImage(t, s, ctx, req)
	row := directImageInstall(t, s, ctx, r)
	row.PlanType = strptr("plus")
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatalf("verified paid receipt: %v", err)
	}
	row.PlanType = nil
	if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
		t.Fatalf("verified image receipt without a reported plan: %v", err)
	}
	for i := 0; i < 2; i++ {
		_, attempt, err := s.BeginAttempt(ctx, Credentials{Email: req.Email, Password: req.Password})
		if err != nil {
			t.Fatal(err)
		}
		err = s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "plus", ChatGPTAccountID: "personal-workspace", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil)
		attempt.Release()
		if err != nil {
			t.Fatal(err)
		}
	}
	if task, err := s.ClaimImageTask(ctx, "control"); err != nil || task != nil {
		t.Fatalf("ordinary plan observation paused verified image capability: %+v %v", task, err)
	}
	if task, err := s.ClaimImageTask(ctx, "login"); err != nil || task != nil {
		t.Fatalf("ordinary plan observation issued another login: %+v %v", task, err)
	}
	got := directImageQuery(t, s, ctx, r.RequestKey)[0].Receipt
	if got.OperationOutcome != "installed" || got.BindingState == nil || *got.BindingState != "ready" {
		t.Fatalf("verified image capability lost: %+v", got)
	}
}

func TestImageDirectReauthorizationDeduplicates(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	r := admitDirectImage(t, s, ctx, directImageRequest(1))
	row := directImageInstall(t, s, ctx, r)
	code := 401
	row.State = "reauth_required"
	row.Observation = &ImageObservation{ID: "auth-observation", Kind: "auth_invalid", Stage: "plan", Code: "upstream_401", SourceEndpoint: strptr("web_accounts"), ObservedWebUserID: row.WebUserID,
		HTTPStatus: &code, ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision, CheckedAt: time.Now()}
	for i := 0; i < 2; i++ {
		if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetImageSupplyEnabled(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	task := directImageClaim(t, s, ctx, "login")
	if task.Reason != "reauthorize" || task.SourceVersion != 0 || !task.Automatic || task.ManagedRevision != r.ManagedRevision+1 {
		t.Fatalf("wrong deduplicated recovery: %+v", task)
	}
	if task, err := s.ClaimImageTask(ctx, "login"); err != nil || task != nil {
		t.Fatalf("duplicate recovery: %+v %v", task, err)
	}
}

func TestImageBatchLoginPauseAndTrialBoundaries(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := directImageRequest(1)
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: req.Email, Password: req.Password})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "free", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	row := imageSupplyBindingRow(t, s, ctx, account.ID)
	if row.ImageSupply.CurrentTask == nil || !row.ImageSupply.CurrentTask.Automatic {
		t.Fatalf("missing dormant auto work: %+v", row.ImageSupply)
	}
	first, _, err := s.SubmitImageLoginRequest(ctx, req)
	if err != nil || first.Disposition != "already_running" || first.EnrollmentSource != imageSourceAuthFree {
		t.Fatalf("manual continuation %+v %v", first, err)
	}
	task := directImageClaim(t, s, ctx, "login")
	if task.Automatic || task.BreakerTrial || task.OperationID != first.OperationID {
		t.Fatalf("manual continuation replaced its task or gained diagnostic permission: %+v", task)
	}
	opened := time.Now().Add(-time.Minute).UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	cfg.BreakerWindow, cfg.BreakerOpened, cfg.BreakerReason, cfg.BreakerAccounts = &opened, &opened, "invalid_client", []int64{1, 2, 3}
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.SubmitImageLoginRequest(ctx, directImageRequest(2)); !errors.Is(err, ErrImagePaused) {
		t.Fatalf("batch bypassed breaker: %v", err)
	}
	if _, replayed, err := s.SubmitImageLoginRequest(ctx, req); err != nil || !replayed {
		t.Fatalf("breaker blocks old read: %v", err)
	}
	if err = s.SettleImageTask(ctx, task, "review_required", "invalid_client", nil); err != nil {
		t.Fatal(err)
	}
	row = imageSupplyBindingRow(t, s, ctx, account.ID)
	if _, _, err = s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "explicit-single-diagnosis", AccountID: account.ID, Action: "retry", ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: row.SourceVersion}); err != nil {
		t.Fatal(err)
	}
	trial := directImageClaim(t, s, ctx, "login")
	if !trial.BreakerTrial || trial.OperationID == first.OperationID {
		t.Fatalf("invalid explicit diagnosis %+v", trial)
	}
	if err = s.SaveImageLoginResult(ctx, trial, ImageCredentials{AccessToken: "fixture-trial-at", RefreshToken: "fixture-trial-rt", ExpectedEmail: req.Email}); err != nil {
		t.Fatal(err)
	}
	control := directImageClaim(t, s, ctx, "control")
	if err = s.MarkImageTaskSent(ctx, control); err != nil {
		t.Fatal(err)
	}
	result := ImageRemoteAccount{SourceInstance: "auth", AccountID: account.ID, OperationID: control.OperationID, DesiredState: "active", State: "ready",
		AcceptedRevision: control.ManagedRevision, ActiveRevision: control.ManagedRevision, CredentialRevision: 1, WebUserID: strptr("fixture-user")}
	if err = s.ReconcileImageAccount(ctx, "image", result); err != nil {
		t.Fatal(err)
	}
	cfg, err = s.imageSettings(ctx, s.db)
	if err != nil || cfg.BreakerOpened != nil {
		t.Fatalf("verified diagnosis failed to clear breaker: %+v %v", cfg, err)
	}
}

func TestImageDirectMigrationAndLegacyTasks(t *testing.T) {
	s, ctx, dir := directImageStore(t)
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: "legacy@example.test", Password: "legacy-password"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "free", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	// Strip the new schema from a separate fixture to simulate a real older install.
	for _, sql := range []string{
		"DROP TRIGGER legacy_login_credentials_revision",
		"ALTER TABLE accounts DROP COLUMN login_credentials_revision",
		"ALTER TABLE image_bindings DROP COLUMN enrollment_source",
		"ALTER TABLE image_bindings DROP COLUMN supplier",
		"ALTER TABLE image_tasks DROP COLUMN enrollment_source",
		"ALTER TABLE image_tasks DROP COLUMN input_credential_revision",
		"ALTER TABLE image_tasks DROP COLUMN breaker_trial",
		"ALTER TABLE image_tasks DROP COLUMN login_supplier",
		"ALTER TABLE image_tasks DROP COLUMN login_progress_json",
		"ALTER TABLE account_credential_repairs DROP COLUMN continuation_target",
		"ALTER TABLE account_credential_repairs DROP COLUMN image_task_id",
	} {
		if _, err = s.db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	for i := 0; i < 2; i++ {
		s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
		if err != nil {
			t.Fatal(err)
		}
		var rev int64
		var trial bool
		if err = s.db.QueryRow("SELECT login_credentials_revision FROM accounts WHERE id=?", account.ID).Scan(&rev); err != nil || rev != 1 {
			t.Fatalf("migration run %d version=%d err=%v", i, rev, err)
		}
		if err = s.db.QueryRow("SELECT breaker_trial FROM image_tasks WHERE operation_id IS NOT NULL").Scan(&trial); err != nil || trial {
			t.Fatalf("migration run %d implicit trial=%v err=%v", i, trial, err)
		}
		var progressAbsent bool
		if err = s.db.QueryRow("SELECT login_progress_json IS NULL FROM image_tasks WHERE operation_id IS NOT NULL").Scan(&progressAbsent); err != nil || !progressAbsent {
			t.Fatalf("migration run %d legacy progress absent=%v err=%v", i, progressAbsent, err)
		}
		var supplier string
		if err = s.db.QueryRow("SELECT login_supplier FROM image_tasks WHERE operation_id IS NOT NULL").Scan(&supplier); err != nil || supplier != "" {
			t.Fatalf("migration run %d legacy supplier=%q err=%v", i, supplier, err)
		}
		if i == 0 {
			s.Close()
		}
	}
	defer s.Close()
	if _, err = s.SetImageSupplyEnabled(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	task := directImageClaim(t, s, ctx, "login")
	if task.EnrollmentSource != imageSourceAuthFree || task.InputCredentialRevision != 0 {
		t.Fatalf("legacy task changed semantics %+v", task)
	}
	if err = s.MarkImageLoginStarted(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("UPDATE image_tasks SET breaker_trial=2 WHERE id=?", task.ID); err == nil {
		t.Fatal("migration accepted invalid diagnostic flag")
	}
}

func TestImageBatchLoginMalformedOptionalProgress(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	firstReq, secondReq := directImageRequest(1), directImageRequest(2)
	secondReq.Email = "another@example.test"
	first := admitDirectImage(t, s, ctx, firstReq)
	second := admitDirectImage(t, s, ctx, secondReq)
	if _, err := s.db.Exec("UPDATE image_tasks SET login_progress_json='{' WHERE operation_id=?", first.OperationID); err != nil {
		t.Fatal(err)
	}
	query, err := s.QueryImageLoginRequests(ctx, []string{firstReq.RequestKey, secondReq.RequestKey}, ImageLoginQueryOptions{TimelineRequestKey: firstReq.RequestKey})
	if err != nil {
		t.Fatal(err)
	}
	got := query.Items[0].Receipt
	if got == nil || got.OperationID != first.OperationID || got.LoginProgress != nil || got.Timeline == nil || got.Timeline.Steps["admission"].State != "done" {
		t.Fatalf("corrupt progress should preserve the original receipt and coarse timeline: %+v", got)
	}
	if got = query.Items[1].Receipt; got == nil || got.OperationID != second.OperationID || got.Timeline != nil {
		t.Fatalf("corrupt progress affected another receipt: %+v", got)
	}
}

func TestImageDirectOverviewAndReceiptHistory(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	firstReq := directImageRequest(1)
	first := admitDirectImage(t, s, ctx, firstReq)
	if _, err := s.db.Exec("UPDATE image_bindings SET supplier='remail' WHERE auth_account_id=?", first.AccountID); err != nil {
		t.Fatal(err)
	}
	replayedReceipt, replayed, err := s.SubmitImageLoginRequest(ctx, firstReq)
	if err != nil || !replayed || replayedReceipt.Supplier != "remail" {
		t.Fatalf("backfilled supplier changed legacy request replay: supplier=%q replayed=%t err=%v", replayedReceipt.Supplier, replayed, err)
	}
	remote := directImageInstall(t, s, ctx, first)
	remote.State, remote.QuotaRemaining = "quota_wait", new(int)
	if err := s.ReconcileImageAccount(ctx, "image", remote); err != nil {
		t.Fatal(err)
	}
	secondReq := directImageRequest(2)
	secondReq.Email = "other@example.test"
	second := admitDirectImage(t, s, ctx, secondReq)
	directImageInstall(t, s, ctx, second)
	account, attempt, err := s.BeginAttempt(ctx, Credentials{Email: firstReq.Email, Password: firstReq.Password})
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour).Unix()
	if err = s.FinishAttempt(ctx, attempt.ID, true, &Result{PlanType: "free", AccessTokenExpiresAt: &expires, ChatGPTAccountID: "personal-workspace", AccessToken: "fixture-at", RefreshToken: "fixture-rt"}, nil); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{})
	if err != nil || list.Overview.BindingsDirectImage != 2 || list.Overview.FreeCoveredDirectImage != 1 || list.Overview.FreeCovered != 1 || list.Overview.FreeAvailable != 1 || list.Overview.FreeReady != 0 {
		t.Fatalf("whole-pool vs Free intersection: %+v %v", list.Overview, err)
	}
	old := directImageQuery(t, s, ctx, first.RequestKey)[0].Receipt
	if old.Supplier != "remail" {
		t.Fatalf("historical receipt supplier=%q", old.Supplier)
	}
	paused, _, err := s.ApplyImageSupplyAction(ctx, ImageSupplyAction{RequestKey: "direct-history-pause", AccountID: account.ID, Action: "pause", ExpectedRevision: old.ControlRevision, ExpectedSourceVersion: attempt.ID})
	if err != nil {
		t.Fatal(err)
	}
	pending := directImageQuery(t, s, ctx, first.RequestKey)[0].Receipt
	if pending.OperationOutcome != "installed" || pending.Relation != "superseded" || *pending.SupersededByOperationID != paused.OperationID ||
		*pending.BindingOperationID != first.OperationID || *pending.QuotaRemaining != 0 || pending.BindingManagedRevision <= pending.AcceptedRevision {
		t.Fatalf("historical installation mixed with new pause: %+v", pending)
	}
}

func TestImageBatchLoginRetryPreconditions(t *testing.T) {
	s, ctx, dir := directImageStore(t)
	firstReq := directImageRequest(1)
	first := admitDirectImage(t, s, ctx, firstReq)
	task := directImageClaim(t, s, ctx, "login")
	if err := s.SettleImageTask(ctx, task, "review_required", "network_error", nil); err != nil {
		t.Fatal(err)
	}
	failed := directImageQuery(t, s, ctx, first.RequestKey)[0].Receipt
	if !failed.RetryAllowed || *failed.TaskReason != "network_error" || *failed.TaskPhase != "login" || failed.BindingOperationID != nil {
		t.Fatalf("login diagnosis missing: %+v", failed)
	}
	req := directImageRequest(2)
	req.ExpectedOperationID, req.ExpectedRevision = &failed.OperationID, &failed.ControlRevision
	next := admitDirectImage(t, s, ctx, req)
	if next.OperationID == first.OperationID || next.ManagedRevision != first.ManagedRevision+1 {
		t.Fatalf("new retry %+v", next)
	}
	stale := req
	stale.RequestKey = directImageRequest(3).RequestKey
	if current, _, err := s.SubmitImageLoginRequest(ctx, stale); !errors.Is(err, ErrImageStale) || current.OperationID != next.OperationID {
		t.Fatalf("stale retry %+v %v", current, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if again, replayed, err := s.SubmitImageLoginRequest(ctx, req); err != nil || !replayed || again.OperationID != next.OperationID {
		t.Fatalf("persisted retry %+v %v %v", again, replayed, err)
	}
	old := directImageQuery(t, s, ctx, firstReq.RequestKey)[0].Receipt
	if old.Relation != "superseded" || old.RetryAllowed || *old.TaskReason != "network_error" {
		t.Fatalf("old retry diagnosis lost %+v", old)
	}
}

func TestImageDirectRollbackCredentialRevision(t *testing.T) {
	s, ctx, dir := directImageStore(t)
	r := admitDirectImage(t, s, ctx, directImageRequest(1))
	task := directImageClaim(t, s, ctx, "login")
	if err := s.SaveImageLoginResult(ctx, task, ImageCredentials{AccessToken: "old-at", RefreshToken: "old-rt", ExpectedEmail: *r.Email}); err != nil {
		t.Fatal(err)
	}
	control := directImageClaim(t, s, ctx, "control")
	cipher, err := s.seal("rollback-edited")
	if err != nil {
		t.Fatal(err)
	}
	// The old writer does not mention login_credentials_revision.
	if _, err = s.db.Exec("UPDATE accounts SET password_cipher=? WHERE id=?", cipher, r.AccountID); err != nil {
		t.Fatal(err)
	}
	if err = s.MarkImageTaskSent(ctx, control); !errors.Is(err, ErrImageStale) {
		t.Fatalf("rollback let old inputs dispatch: %v", err)
	}
	s.Close()
	s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var revision int64
	if err = s.db.QueryRow("SELECT login_credentials_revision FROM accounts WHERE id=?", r.AccountID).Scan(&revision); err != nil || revision != 2 {
		t.Fatalf("reopened rollback revision=%d err=%v", revision, err)
	}
	if next, err := s.ClaimImageTask(ctx, "control"); err != nil || next != nil {
		t.Fatalf("rollback checkpoint republished: %+v %v", next, err)
	}
	failure := directImageQuery(t, s, ctx, r.RequestKey)[0].Receipt
	if *failure.TaskReason != "credentials_changed" || !failure.RetryAllowed {
		t.Fatalf("rollback diagnostics %+v", failure)
	}
}
