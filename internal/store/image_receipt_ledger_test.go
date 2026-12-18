package store

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestImageUnreportedReceiptAcceptance(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	first := admitDirectImage(t, s, ctx, directImageRequest(1))
	// Simulate the existing sent checkpoint, without a login or a network call.
	if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET phase='verify',sent=1,state='retry_wait',
 login_progress_json=json_object('outcome','succeeded','input_revision',input_credential_revision)
 WHERE operation_id=?`, first.OperationID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE image_bindings SET state='validating' WHERE auth_account_id=?`, first.AccountID); err != nil {
		t.Fatal(err)
	}
	guard, err := s.BeginImageSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	row := ImageRemoteAccount{SourceInstance: "auth", AccountID: first.AccountID, OperationID: first.OperationID,
		DesiredState: "active", State: "ready", AcceptedRevision: first.ManagedRevision, ActiveRevision: first.ManagedRevision,
		CredentialRevision: 1, WebUserID: strptr("fixture"), WorkspaceID: strptr("fixture"), PlanType: strptr("free"), QuotaMode: "unreported"}
	read := func() *time.Time {
		t.Helper()
		q, err := s.QueryImageLoginRequests(ctx, []string{first.RequestKey}, ImageLoginQueryOptions{TimelineRequestKey: first.RequestKey})
		if err != nil {
			t.Fatal(err)
		}
		r := q.Items[0].Receipt
		if r.TaskState != "retry_wait" || r.OperationOutcome != "unknown" || r.ActiveRevision != 0 || r.QuotaRemaining != nil || r.Timeline.Steps["verify"].State == "done" {
			t.Fatal("delivery evidence was mistaken for final verification")
		}
		h, err := s.GetImageOperationHistory(ctx, first.OperationID)
		if err != nil || h == nil {
			t.Fatalf("history missing: %v", err)
		}
		at := r.Timeline.Steps["apply"].ObservedAt
		if (at == nil) != (h.UnreportedActiveObservedAt == nil) || at != nil && at.UnixMilli() != h.UnreportedActiveObservedAt.UnixMilli() {
			t.Fatal("activation evidence and delivery acknowledgement committed separately")
		}
		return at
	}
	wrong := row
	wrong.OperationID = "unknown-op"
	if err := s.ReconcileImageInventoryRow(ctx, "image", wrong, guard); !errors.Is(err, ErrImageConflict) || read() != nil {
		t.Fatal("mismatched operation recorded acceptance")
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER reject_diagnostic BEFORE UPDATE OF reason ON image_bindings
 BEGIN SELECT RAISE(ABORT,'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileImageInventoryRow(ctx, "image", row, guard); err == nil || errors.Is(err, ErrImageConflict) || read() != nil {
		t.Fatal("partial commit after failed diagnostic write")
	}
	if _, err := s.db.ExecContext(ctx, "DROP TRIGGER reject_diagnostic"); err != nil {
		t.Fatal(err)
	}
	var at *time.Time
	for i := 0; i < 2; i++ {
		if i == 0 {
			err = s.ReconcileImageAccount(ctx, "image", row)
		} else {
			err = s.ReconcileImageInventoryRow(ctx, "image", row, guard)
		}
		if ImageReconcileConflictReason(err) != "quota_unreported" {
			t.Fatalf("expected quota conflict, got %v", err)
		}
		got := read()
		if got == nil || at != nil && !got.Equal(*at) {
			t.Fatal("missing or overwritten delivery evidence")
		}
		at = got
	}
}

func TestImageActivationObservationPreventsReplay(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	first := admitDirectImage(t, s, ctx, directImageRequest(1))
	// An older checkpoint has no login timeline and no installed binding.
	if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET phase='verify',sent=1,state='retry_wait',
 login_progress_json=NULL WHERE operation_id=?`, first.OperationID); err != nil {
		t.Fatal(err)
	}
	task := directImageClaim(t, s, ctx, "control")
	if err := s.CheckImagePointMissing(ctx, task); err != nil {
		t.Fatal(err)
	}
	// An inventory observation arrives between the empty point read and dispatch.
	row := ImageRemoteAccount{SourceInstance: "auth", AccountID: first.AccountID, OperationID: first.OperationID,
		DesiredState: "active", State: "ready", AcceptedRevision: first.ManagedRevision, ActiveRevision: first.ManagedRevision,
		CredentialRevision: 1, WebUserID: strptr("fixture"), WorkspaceID: strptr("fixture"), PlanType: strptr("free"), QuotaMode: "unreported"}
	if err := s.ReconcileImageAccount(ctx, "image", row); ImageReconcileConflictReason(err) != "quota_unreported" {
		t.Fatalf("unexpected observation: %v", err)
	}
	if err := s.MarkImageTaskSent(ctx, task); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("replay not blocked at dispatch: %v", err)
	}
	if err := s.CheckImagePointMissing(ctx, task); !errors.Is(err, ErrImageStale) {
		t.Fatalf("empty read lost earlier activation evidence: %v", err)
	}
	h, err := s.GetImageOperationHistory(ctx, first.OperationID)
	if err != nil || h == nil || h.UnreportedActiveObservedAt == nil || h.OperationOutcome != "unknown" || h.OperationObservedAt != nil {
		t.Fatalf("unexpected history: %+v err=%v", h, err)
	}
}

func TestImageRemovalRequiresFinalReceipt(t *testing.T) {
	s, ctx, original, failure := imageRemovalFixture(t)
	if err := s.StopImageLoginFailure(ctx, original, failure, failure.Code); err != nil {
		t.Fatal(err)
	}
	task := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, task); err != nil {
		t.Fatal(err)
	}
	task.Sent = true
	if err := s.CheckImagePointMissing(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := s.SettleImageTask(ctx, task, "retry_wait", "supply_paused", nil); err != nil {
		t.Fatal(err)
	}
	check := func(wantState, wantOutcome string) {
		t.Helper()
		h, err := s.GetImageOperationHistory(ctx, task.OperationID)
		if err != nil || h == nil || h.TaskState != wantState || h.OperationOutcome != wantOutcome {
			t.Fatalf("history=%+v err=%v", h, err)
		}
	}
	check("retry_wait", "unknown")
	row := ImageRemoteAccount{SourceInstance: task.SourceInstance, AccountID: task.AccountID, OperationID: task.OperationID,
		DesiredState: "removed", State: "removed", AcceptedRevision: task.ManagedRevision, ActiveRevision: task.ManagedRevision}
	for i := 0; i < 2; i++ {
		if err := s.ReconcileImageAccount(ctx, task.TargetInstance, row); err != nil {
			t.Fatal(err)
		}
		check("done", "removed")
	}
}

// The temporary store contains only synthetic receipts. Exercise the actual
// read-only pre-stop check without entering the deploy script's main function.
func TestImageReceiptIdleGate(t *testing.T) {
	s, ctx, dir := directImageStore(t)
	now := time.Now().UTC()
	epoch := beginImageInventoryTest(t, s, ctx, testImageEpochA)
	if err := s.CompleteImageInventoryEpoch(ctx, now, testImageEpochA, nil, epoch); err != nil {
		t.Fatal(err)
	}
	guard := imageInventoryTestGuard(t, s, ctx)
	_, err := s.db.ExecContext(ctx, `
INSERT INTO image_bindings(id,source_instance,target_instance,auth_account_id,managed_revision,accepted_revision,desired_state,intent_reason,state,updated_at,enrollment_source)
VALUES(1,'auth','image',1,1,1,'active','enroll','validating',1,'direct_image'),
      (2,'auth','image',2,2,0,'removed','operator_remove','validating',1,'direct_image');
INSERT INTO image_tasks(binding_id,operation_id,desired_state,reason,managed_revision,state,phase,sent,created_at,updated_at,enrollment_source)
SELECT id, 'fixture-'||id,desired_state,intent_reason,managed_revision,'retry_wait','verify',1,1,1,enrollment_source FROM image_bindings;`)
	if err != nil {
		t.Fatal(err)
	}
	gate := func(want int) {
		t.Helper()
		cmd := exec.Command("python3", "-IB", "-c", `
from pathlib import Path
import sys, runpy
sys.path.insert(0, str(Path('../../scripts').resolve()))
gate = runpy.run_path('../../scripts/auth-deploy-release.py')
counts = gate['counts'](Path(sys.argv[1]))
want = int(sys.argv[2])
assert counts['image_writes_unresolved'] == want, counts
try:
    gate['assert_idle'](counts)
except RuntimeError as exc:
    if not want or 'image_writes_unresolved' not in str(exc): raise
else:
    assert not want, 'unresolved writes passed the gate'
`, filepath.Join(dir, "accounts.db"), strconv.Itoa(want))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("gate: %v %s", err, out)
		}
		t.Logf("image_writes_unresolved=%d idle=%t", want, want == 0)
	}
	pending := imageInventoryVersion(ImageRemoteAccount{SourceInstance: "auth", AccountID: 1, OperationID: "fixture-1",
		DesiredState: "active", State: "ready", AcceptedRevision: 1, ActiveRevision: 1, CredentialRevision: 1,
		WebUserID: strptr("test"), WorkspaceID: strptr("test"), PlanType: strptr("free"), QuotaMode: "unreported"}, testImageEpochA, 5, 2, now)
	apply := func(row ImageRemoteAccount) error { return s.ReconcileImageInventoryRow(ctx, "image", row, guard) }
	gate(2)
	if err := apply(pending); err != nil {
		t.Fatalf("unreported: %v", err)
	}
	gate(1)
	removed := imageInventoryVersion(ImageRemoteAccount{SourceInstance: "auth", AccountID: 2, OperationID: "fixture-2",
		DesiredState: "removed", State: "removed", AcceptedRevision: 2, ActiveRevision: 2}, testImageEpochA, 6, 0, now)
	wrong := removed
	wrong.OperationID = "unrelated"
	if err := apply(wrong); !errors.Is(err, ErrImageConflict) {
		t.Fatalf("wrong receipt: %v", err)
	}
	gate(1)
	if err := apply(removed); err != nil {
		t.Fatal(err)
	}
	gate(0)
	// A positive assertion of zero is different from an unreported balance.
	zero := 0
	exhausted := pending
	exhausted.State, exhausted.QuotaMode, exhausted.QuotaRemaining, exhausted.DispatchBlockReason = "quota_wait", "", &zero, "quota_zero"
	exhausted.QuotaCheckedAt = &now
	stale := imageInventoryVersion(exhausted, testImageEpochA, 4, 1, now)
	if err := apply(stale); !errors.Is(err, ErrImageInventoryRowOutdated) {
		t.Fatalf("old evidence closed pending delivery: %v", err)
	}
	if err := apply(exhausted); !errors.Is(err, ErrImageInventoryProtocol) {
		t.Fatalf("contradictory revision: %v", err)
	}
	gate(0)
	exhausted = imageInventoryVersion(exhausted, testImageEpochA, 7, 3, now)
	for range 2 {
		if err := apply(exhausted); err != nil {
			t.Fatal(err)
		}
		if err := apply(removed); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[int]string{1: "applied", 2: "removed"} {
		var outcome, state string
		if err := s.db.QueryRowContext(ctx, `SELECT state,json_extract(result_json,'$.outcome') FROM image_tasks WHERE binding_id=?`, id).Scan(&state, &outcome); err != nil || state != "done" || outcome != want {
			t.Fatalf("id=%d state=%s outcome=%s err=%v", id, state, outcome, err)
		}
	}
	list, err := s.ListImageSupplyAccounts(ctx, ImageSupplyFilter{})
	if err != nil || list.Overview.Ready != 0 || list.Overview.QuotaRemaining != 0 {
		t.Fatalf("unexpected availability %+v %v", list.Overview, err)
	}
	gate(0)
}

func TestImageReceiptConflictingHistory(t *testing.T) {
	s, ctx, original, failure := imageRemovalFixture(t)
	if err := s.StopImageLoginFailure(ctx, original, failure, failure.Code); err != nil {
		t.Fatal(err)
	}
	task := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET result_json='{"outcome":"validation_failed"}' WHERE id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	row := ImageRemoteAccount{SourceInstance: task.SourceInstance, AccountID: task.AccountID, OperationID: task.OperationID,
		DesiredState: "removed", State: "removed", AcceptedRevision: task.ManagedRevision, ActiveRevision: task.ManagedRevision}
	if err := s.ReconcileImageAccount(ctx, task.TargetInstance, row); ImageReconcileConflictReason(err) != "saved_receipt_mismatch" {
		t.Fatalf("contradictory history accepted: %v", err)
	}
	h, err := s.GetImageOperationHistory(ctx, task.OperationID)
	if err != nil || h == nil || h.TaskState != "running" || h.OperationOutcome != "validation_failed" {
		t.Fatalf("changed history: %+v %v", h, err)
	}
}

func TestImageVerificationClosureRollbackAndUpgrade(t *testing.T) {
	s, ctx, dir := directImageStore(t)
	const op = "00000000-0000-4000-8000-000000000002"
	_, err := s.db.Exec(`
INSERT INTO image_bindings(id,source_instance,target_instance,auth_account_id,managed_revision,desired_state,intent_reason,state,updated_at,enrollment_source)
VALUES(1,'auth','image',1,2,'removed','operator_remove','validating',1,'direct_image');
INSERT INTO image_tasks(binding_id,operation_id,desired_state,reason,managed_revision,state,phase,sent,created_at,updated_at,enrollment_source,last_reason)
VALUES(1,?,'removed','operator_remove',2,'retry_wait','verify',1,1,1,'direct_image','removal_unconfirmed');
CREATE TRIGGER reject_closure BEFORE UPDATE OF verification_closed_at ON image_tasks
 BEGIN SELECT RAISE(ABORT,'audit unavailable'); END;`, op)
	if err != nil {
		t.Fatal(err)
	}
	task := directImageClaim(t, s, ctx, "control")
	if err := s.SettleImageTask(ctx, task, "retry_wait", "removal_unconfirmed", nil); err == nil {
		t.Fatal("closure committed without audit")
	}
	h, err := s.GetImageOperationHistory(ctx, op)
	if err != nil || h == nil || h.VerificationClosure != nil || h.Stopped || h.TaskState != "running" || h.TaskReason == nil || *h.TaskReason != "removal_unconfirmed" {
		t.Fatalf("partial closure after rollback: %+v err=%v", h, err)
	}
	// Emulate a prior version with an already stopped task and no audit columns.
	if _, err = s.db.Exec(`DROP TRIGGER reject_closure;
ALTER TABLE image_tasks DROP COLUMN verification_closed_at;
ALTER TABLE image_tasks DROP COLUMN verification_close_reason;
UPDATE image_tasks SET state='retry_wait',last_reason='removal_unconfirmed_stopped';`); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	h, err = reopened.GetImageOperationHistory(ctx, op)
	if err != nil || h == nil || h.OperationOutcome != "unknown" || h.VerificationClosure == nil ||
		h.VerificationClosure.State != "closed_unknown" || h.VerificationClosure.Reason != "removal_unconfirmed" || h.VerificationClosure.ClosedAt.IsZero() {
		t.Fatalf("legacy stop lost: %+v err=%v", h, err)
	}
}

func TestImageAcceptedEnrollmentUnknownQuotaLedger(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := admitDirectImage(t, s, ctx, directImageRequest(1))
	if _, err := s.db.ExecContext(ctx, `UPDATE image_tasks SET phase='verify',sent=1,state='retry_wait' WHERE operation_id=?;
UPDATE image_bindings SET state='validating',accepted_revision=managed_revision,
 remote_json=json_object('source_instance','auth','account_id',auth_account_id,'operation_id',?,
 'accepted_revision',managed_revision,'state','pending_validation','quota_remaining',7)`, req.OperationID, req.OperationID); err != nil {
		t.Fatal(err)
	}
	row := ImageRemoteAccount{SourceInstance: "auth", AccountID: req.AccountID, OperationID: req.OperationID,
		DesiredState: "active", State: "ready", AcceptedRevision: req.ManagedRevision, ActiveRevision: req.ManagedRevision,
		CredentialRevision: 1, WebUserID: strptr("user"), WorkspaceID: strptr("workspace"), PlanType: strptr("free"), QuotaMode: "unreported"}
	read := func(want int64) {
		t.Helper()
		cfg, err := s.imageSettings(ctx, s.db)
		if err != nil {
			t.Fatal(err)
		}
		b, err := imageBindingFor(ctx, s.db, cfg, req.AccountID)
		wantBinding, wantTask, wantOutcome := "validating", "retry_wait", "unknown"
		if want > 0 {
			wantBinding, wantTask, wantOutcome = "quota_wait", "done", "applied"
		}
		if err != nil || b.ActiveRevision != want || b.Remote.ActiveRevision != want || b.AcceptedRevision != req.ManagedRevision || b.State != wantBinding {
			t.Fatalf("active=%d cached=%d state=%s err=%v", b.ActiveRevision, b.Remote.ActiveRevision, b.State, err)
		}
		h, err := s.GetImageOperationHistory(ctx, req.OperationID)
		if err != nil || h == nil || h.TaskState != wantTask || h.OperationOutcome != wantOutcome || (h.RemoteEffect == "applied") != (want != 0) {
			t.Fatalf("effect mismatch: %+v %v", h, err)
		}
		if want == 0 {
			return
		}
		if b.CredentialRevision != row.CredentialRevision || b.Remote.CredentialRevision != row.CredentialRevision ||
			b.Remote.OperationID != req.OperationID || b.Remote.QuotaMode != "unreported" || b.Remote.QuotaRemaining != nil ||
			!b.Remote.ProjectionStale || b.snapshotAvailable(cfg.Source, req.AccountID, time.Now()) {
			t.Fatal("remote effect was mixed with a previous quota or availability")
		}
	}
	for _, target := range []string{"active_revision ON image_bindings", "result_json ON image_tasks"} {
		if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER reject_activation BEFORE UPDATE OF `+target+`
 BEGIN SELECT RAISE(ABORT,'fixture failure'); END`); err != nil {
			t.Fatal(err)
		}
		if err := s.ReconcileImageAccount(ctx, "image", row); err == nil || errors.Is(err, ErrImageConflict) {
			t.Fatalf("expected transactional failure on %s: %v", target, err)
		}
		read(0)
		if _, err := s.db.ExecContext(ctx, "DROP TRIGGER reject_activation"); err != nil {
			t.Fatal(err)
		}
	}
	wrongOperation := row
	wrongOperation.OperationID = "unrelated"
	if err := s.ReconcileImageAccount(ctx, "image", wrongOperation); ImageReconcileConflictReason(err) != "receipt_missing" {
		t.Fatalf("mismatched operation accepted: %v", err)
	}
	read(0)
	for range 2 {
		if err := s.ReconcileImageAccount(ctx, "image", row); err != nil {
			t.Fatalf("unexpected quota diagnostic: %v", err)
		}
		read(req.ManagedRevision)
	}
	wrong := row
	wrong.WebUserID = strptr("other")
	if err := s.ReconcileImageAccount(ctx, "image", wrong); ImageReconcileConflictReason(err) != "web_user_mismatch" {
		t.Fatalf("foreign profile accepted: %v", err)
	}
	wrong = row
	wrong.ActiveRevision = 0
	if err := s.ReconcileImageAccount(ctx, "image", wrong); !errors.Is(err, ErrImageStale) {
		t.Fatalf("active revision regressed: %v", err)
	}
	read(req.ManagedRevision)
}
