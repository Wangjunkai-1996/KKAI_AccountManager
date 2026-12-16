package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

const (
	testImageEpochA = "11111111111111111111111111111111"
	testImageEpochB = "22222222222222222222222222222222"
)

func imageInventoryTestGuard(t *testing.T, s *Store, ctx context.Context) *ImageSyncGuard {
	t.Helper()
	guard, err := s.BeginImageSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return guard
}

func beginImageInventoryTest(t *testing.T, s *Store, ctx context.Context, epoch string) *ImageSyncGuard {
	t.Helper()
	if err := s.BeginImageInventoryEpoch(ctx, "image", "auth", epoch, imageInventoryTestGuard(t, s, ctx)); err != nil {
		t.Fatal(err)
	}
	return imageInventoryTestGuard(t, s, ctx)
}

func imageInventoryCached(t *testing.T, s *Store, ctx context.Context, accountID int64) ImageRemoteAccount {
	t.Helper()
	cfg, err := s.imageSettings(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := imageBindingFor(ctx, s.db, cfg, accountID)
	if err != nil {
		t.Fatal(err)
	}
	return binding.Remote
}

func imageInventoryVersion(row ImageRemoteAccount, epoch string, rowRevision, usageRevision int64, at time.Time) ImageRemoteAccount {
	row.InventoryEpoch, row.RowRevision, row.UsageRevision, row.ProjectionAt = epoch, &rowRevision, &usageRevision, &at
	return row
}

func TestImageInventoryRejectsRegressedRowsAndKeepsProjectionSeparate(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	legacy := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, directImageRequest(1)))
	at := time.Now().UTC()
	ready := imageInventoryVersion(legacy, testImageEpochA, 5, 0, at)
	guard := beginImageInventoryTest(t, s, ctx, testImageEpochA)
	if err := s.CompleteImageInventoryEpoch(ctx, at, testImageEpochA, []ImageRemoteAccount{ready}, guard); err != nil {
		t.Fatal(err)
	}
	guard = imageInventoryTestGuard(t, s, ctx)
	quota := 0
	wait := imageInventoryVersion(ready, testImageEpochA, 6, 1, at.Add(time.Minute))
	wait.State, wait.QuotaRemaining, wait.DispatchBlockReason = "quota_wait", &quota, "quota_zero"
	if err := s.ReconcileImageInventoryRow(ctx, "image", wait, guard); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileImageInventoryRow(ctx, "image", ready, guard); !errors.Is(err, ErrImageInventoryRowOutdated) {
		t.Fatalf("late ready=%v", err)
	}
	if err := s.ReconcileImageInventoryRow(ctx, "image", legacy, guard); !errors.Is(err, ErrImageInventoryRowOutdated) {
		t.Fatalf("late legacy=%v", err)
	}
	conflicts := []ImageRemoteAccount{
		imageInventoryVersion(ready, testImageEpochA, 7, 0, at),
		imageInventoryVersion(ready, testImageEpochA, 7, 1, at),
		imageInventoryVersion(ready, testImageEpochA, 6, 1, at),
	}
	for _, conflict := range conflicts {
		if err := s.ReconcileImageInventoryRow(ctx, "image", conflict, guard); !errors.Is(err, ErrImageInventoryProtocol) {
			t.Fatalf("conflicting row=%v", err)
		}
	}
	got := imageInventoryCached(t, s, ctx, ready.AccountID)
	if got.State != "quota_wait" || *got.RowRevision != 6 || *got.QuotaRemaining != 0 || !got.ProjectionStale {
		t.Fatalf("rejected row altered local evidence: state=%s revision=%d projection stale=%v", got.State, *got.RowRevision, got.ProjectionStale)
	}
	recovered := imageInventoryVersion(ready, testImageEpochA, 7, 2, at.Add(-time.Minute))
	if err := s.ReconcileImageInventoryRow(ctx, "image", recovered, guard); err != nil {
		t.Fatal(err)
	}
	got = imageInventoryCached(t, s, ctx, ready.AccountID)
	if got.State != "ready" || *got.RowRevision != 7 || *got.QuotaRemaining != 4 ||
		!got.ProjectionStale || got.DispatchBlockReason != "quota_zero" || !got.ProjectionAt.Equal(*wait.ProjectionAt) {
		t.Fatalf("clock rollback affected persisted data or cleared old projection: state=%s rev=%d stale=%v block=%s", got.State, *got.RowRevision, got.ProjectionStale, got.DispatchBlockReason)
	}
	recovered.ProjectionAt = wait.ProjectionAt
	if err := s.ReconcileImageInventoryRow(ctx, "image", recovered, guard); err != nil {
		t.Fatal(err)
	}
	got = imageInventoryCached(t, s, ctx, ready.AccountID)
	if got.ProjectionStale || got.DispatchBlockReason != "" {
		t.Fatal("valid projection did not clear stale marker")
	}
	conflictingProjection := recovered
	conflictingProjection.DispatchBlockReason = "quota_zero"
	if err := s.ReconcileImageInventoryRow(ctx, "image", conflictingProjection, guard); err != nil {
		t.Fatal(err)
	}
	got = imageInventoryCached(t, s, ctx, ready.AccountID)
	if !got.ProjectionStale || got.DispatchBlockReason != "" || got.State != "ready" {
		t.Fatal("conflicting projection replaced accepted evidence")
	}
}

func TestImageInventoryCandidateRollbackAndGateSurvivesReopen(t *testing.T) {
	s, ctx, dir := directImageStore(t)
	legacy := directImageInstall(t, s, ctx, admitDirectImage(t, s, ctx, directImageRequest(1)))
	at := time.Now().UTC()
	ready := imageInventoryVersion(legacy, testImageEpochA, 15, 3, at)
	guard := beginImageInventoryTest(t, s, ctx, testImageEpochA)
	if err := s.CompleteImageInventoryEpoch(ctx, at, testImageEpochA, []ImageRemoteAccount{ready}, guard); err != nil {
		t.Fatal(err)
	}

	guard = beginImageInventoryTest(t, s, ctx, testImageEpochB)
	candidate := imageInventoryVersion(legacy, testImageEpochB, 1, 0, at.Add(time.Second))
	balance := 9
	candidate.QuotaRemaining = &balance
	invalid := candidate
	invalid.AccountID++
	invalid.RowRevision = nil
	if err := s.CompleteImageInventoryEpoch(ctx, at.Add(time.Second), testImageEpochB, []ImageRemoteAccount{candidate, invalid}, guard); !errors.Is(err, ErrImageInventoryProtocol) {
		t.Fatalf("invalid candidate=%v", err)
	}
	if got := imageInventoryCached(t, s, ctx, ready.AccountID); got.InventoryEpoch != testImageEpochA || *got.QuotaRemaining != 4 {
		t.Fatal("failed candidate changed the first receipt")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	cfg, err := reopened.ImageSupplySettings(ctx)
	if err != nil || !cfg.InventoryEpochPending || !cfg.LastReconciledAt.Equal(at) {
		t.Fatalf("pending state or original timestamp lost: %+v %v", cfg, err)
	}
	req := directImageRequest(2)
	req.Email = "another@example.test"
	if _, _, err := reopened.SubmitImageLoginRequest(ctx, req); !errors.Is(err, ErrImagePaused) {
		t.Fatalf("new batch admission bypassed persisted gate: %v", err)
	}
	scanStartGuard := imageInventoryTestGuard(t, reopened, ctx)
	probe, err := reopened.BeginImageInventoryScan(ctx, "image", "auth", testImageEpochB, scanStartGuard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.BeginImageInventoryScan(ctx, "image", "auth", testImageEpochB, scanStartGuard); !errors.Is(err, ErrImageStale) {
		t.Fatalf("same scan guard started a second candidate scan: %v", err)
	}
	if err := reopened.CompleteImageInventoryEpoch(ctx, at.Add(time.Second), testImageEpochB, []ImageRemoteAccount{candidate}, guard); !errors.Is(err, ErrImageStale) {
		t.Fatalf("superseded candidate scan=%v", err)
	}
	if err := reopened.CompleteImageInventoryEpoch(ctx, at.Add(time.Second), testImageEpochB, []ImageRemoteAccount{candidate}, probe); err != nil {
		t.Fatal(err)
	}
	got := imageInventoryCached(t, reopened, ctx, ready.AccountID)
	if got.InventoryEpoch != testImageEpochB || *got.RowRevision != 1 || *got.UsageRevision != 0 || *got.QuotaRemaining != 9 {
		t.Fatal("new epoch did not establish its own revision baseline")
	}
	active := imageInventoryTestGuard(t, reopened, ctx)
	if active.InventoryEpochPending || active.InventoryEpoch != testImageEpochB {
		t.Fatal("commit did not promote epoch and clear gate")
	}
	if err := reopened.BeginImageInventoryEpoch(ctx, "image", "auth", testImageEpochA, active); !errors.Is(err, ErrImageInventoryEpochChanged) {
		t.Fatalf("retired epoch opened another gate: %v", err)
	}
	if err := reopened.ReconcileImageAccount(ctx, "image", ready); !errors.Is(err, ErrImageInventoryEpochChanged) {
		t.Fatalf("late retired receipt=%v", err)
	}
}

func TestImageInventoryBlocksNewWorkAndLetsRunningTaskSettle(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	at := time.Now().UTC()
	if err := s.CompleteImageInventoryEpoch(ctx, at, testImageEpochA, nil, beginImageInventoryTest(t, s, ctx, testImageEpochA)); err != nil {
		t.Fatal(err)
	}
	receipt := admitDirectImage(t, s, ctx, directImageRequest(1))
	login := directImageClaim(t, s, ctx, "login")
	if err := s.SaveImageLoginResult(ctx, login, ImageCredentials{AccessToken: "fixture-at", RefreshToken: "fixture-rt", ExpectedEmail: *receipt.Email}); err != nil {
		t.Fatal(err)
	}
	task := directImageClaim(t, s, ctx, "control")
	if err := s.MarkImageTaskSent(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := s.ObserveImageTaskInventoryEpoch(ctx, task, testImageEpochB); err != nil {
		t.Fatal(err)
	}
	guard := imageInventoryTestGuard(t, s, ctx)
	if claimed, err := s.ClaimImageTask(ctx, "control"); err != nil || claimed != nil {
		t.Fatalf("new claim bypassed gate: claimed=%v err=%v", claimed != nil, err)
	}
	if err := s.MarkImageTaskSent(ctx, task); !errors.Is(err, ErrImagePaused) {
		t.Fatalf("new side effect after gate: %v", err)
	}
	if err := s.CompleteImageInventoryEpoch(ctx, at.Add(time.Second), testImageEpochB, nil, guard); !errors.Is(err, ErrImageInventoryDraining) {
		t.Fatalf("candidate completed while task was running: %v", err)
	}
	quota := 4
	oldRow := imageInventoryVersion(ImageRemoteAccount{SourceInstance: "auth", AccountID: task.AccountID,
		OperationID: task.OperationID, DesiredState: "active", State: "ready", AcceptedRevision: task.ManagedRevision,
		ActiveRevision: task.ManagedRevision, CredentialRevision: 1, WebUserID: strptr("synthetic-user"),
		WorkspaceID: strptr("synthetic-workspace"), PlanType: strptr("free"), QuotaRemaining: &quota}, testImageEpochA, 3, 0, at)
	if err := s.ReconcileImageTaskReceipt(ctx, task, oldRow); err != nil {
		t.Fatalf("valid receipt from draining epoch: %v", err)
	}
	candidate := imageInventoryVersion(oldRow, testImageEpochB, 1, 0, at)
	if err := s.CompleteImageInventoryEpoch(ctx, at.Add(time.Second), testImageEpochB, []ImageRemoteAccount{candidate}, guard); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileImageTaskReceipt(ctx, task, oldRow); err == nil {
		t.Fatal("old claim accepted a receipt after candidate promotion")
	}
}

func TestImageInventoryCandidate2308Rows(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	const count = 2308
	if _, err := s.db.ExecContext(ctx, `WITH RECURSIVE ids(id) AS (
 SELECT 1 UNION ALL SELECT id+1 FROM ids WHERE id<?
)
INSERT INTO image_bindings(source_instance,target_instance,auth_account_id,managed_revision,desired_state,state,updated_at)
SELECT 'auth','image',id,1,'paused','validating',1 FROM ids`, count); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO image_tasks(binding_id,operation_id,managed_revision,desired_state,phase,state,sent,created_at,updated_at)
SELECT id,'synthetic-'||auth_account_id,1,'paused','verify','retry_wait',1,1,1 FROM image_bindings`); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	rows := make([]ImageRemoteAccount, 0, count)
	for id := int64(1); id <= count; id++ {
		rows = append(rows, imageInventoryVersion(ImageRemoteAccount{SourceInstance: "auth", AccountID: id,
			OperationID: fmt.Sprintf("synthetic-%d", id), DesiredState: "paused", State: "paused",
			AcceptedRevision: 1, ActiveRevision: 1}, testImageEpochA, id, 0, at))
	}
	guard := beginImageInventoryTest(t, s, ctx, testImageEpochA)
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER reject_last_inventory_row BEFORE UPDATE OF remote_json ON image_bindings
 WHEN NEW.auth_account_id=2308 BEGIN SELECT RAISE(ABORT,'synthetic candidate write failure'); END`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := s.CompleteImageInventoryEpoch(ctx, at, testImageEpochA, rows, guard); err == nil {
		t.Fatal("late candidate write failure did not abort")
	}
	rollbackElapsed := time.Since(start)
	var changed int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM image_bindings b
 JOIN image_tasks t ON t.binding_id=b.id WHERE b.state<>'validating' OR b.remote_json<>'{}' OR t.state<>'retry_wait'`).Scan(&changed); err != nil || changed != 0 {
		t.Fatalf("rollback retained %d changed rows, err=%v", changed, err)
	}
	cfg, err := s.ImageSupplySettings(ctx)
	if err != nil || !cfg.InventoryEpochPending || cfg.LastReconciledAt != nil {
		t.Fatalf("rollback changed gate or coverage, err=%v", err)
	}
	if _, err := s.db.ExecContext(ctx, `DROP TRIGGER reject_last_inventory_row`); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if err := s.CompleteImageInventoryEpoch(ctx, at, testImageEpochA, rows, guard); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	var committed int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM image_bindings b
 JOIN image_tasks t ON t.binding_id=b.id WHERE b.state='paused' AND t.state='done'`).Scan(&committed); err != nil || committed != count {
		t.Fatalf("applied %d of %d, err=%v", committed, count, err)
	}
	t.Logf("%d synthetic receipts and task outcomes: rollback after final-row write failure %s, successful apply %s", count, rollbackElapsed, elapsed)
}
