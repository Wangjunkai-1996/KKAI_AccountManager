package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

var (
	ErrImageInventoryEpochChanged = errors.New("image inventory epoch changed")
	ErrImageInventoryDraining     = errors.New("image inventory waiting for running tasks")
	ErrImageInventoryRowOutdated  = errors.New("image inventory row outdated")
	ErrImageInventoryProtocol     = errors.New("image inventory row revisions conflict")
)

var imageInventoryEpoch = regexp.MustCompile("^[0-9a-f]{32}$")

// BeginImageInventoryEpoch persists the dispatch gate before a candidate scan.
func (s *Store) BeginImageInventoryEpoch(ctx context.Context, target, source, epoch string, guard *ImageSyncGuard) error {
	_, err := s.beginImageInventoryEpoch(ctx, target, source, epoch, guard, nil, false)
	return err
}

// BeginImageInventoryScan advances a pending candidate's scan generation and
// returns the guard for that exact generation in the same transaction.
func (s *Store) BeginImageInventoryScan(ctx context.Context, target, source, epoch string, guard *ImageSyncGuard) (*ImageSyncGuard, error) {
	return s.beginImageInventoryEpoch(ctx, target, source, epoch, guard, nil, true)
}

// ObserveImageTaskInventoryEpoch records a changed epoch seen by an in-flight
// point or write request. A worker cannot replace a candidate already scanning.
func (s *Store) ObserveImageTaskInventoryEpoch(ctx context.Context, task ImageTask, epoch string) error {
	_, err := s.beginImageInventoryEpoch(ctx, task.TargetInstance, task.SourceInstance, epoch, nil, &task, false)
	return err
}

func (s *Store) beginImageInventoryEpoch(ctx context.Context, target, source, epoch string, guard *ImageSyncGuard, task *ImageTask, restartCandidate bool) (*ImageSyncGuard, error) {
	if !imageInventoryEpoch.MatchString(epoch) {
		return nil, ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !cfg.Configured || cfg.Source != source || cfg.Target != target {
		return nil, ErrImageUnconfigured
	}
	if cfg.RetiredInventoryEpochs[epoch] || cfg.InventoryEpoch == epoch {
		return nil, ErrImageInventoryEpochChanged
	}
	if task != nil {
		if cfg.InventoryEpoch != task.InventoryEpoch || cfg.InventoryEpochPending {
			return nil, ErrImageInventoryEpochChanged
		}
		if task.ClaimGeneration > 0 {
			if err = s.checkImageTaskTx(ctx, tx, *task, false); err != nil {
				return nil, err
			}
		} else if _, err = imageSupersededTaskCreated(ctx, tx, *task); err != nil {
			return nil, err
		}
	} else {
		if !guard.matches(cfg) {
			return nil, ErrImageStale
		}
		if restartCandidate && (!cfg.InventoryEpochPending || cfg.InventoryEpochCandidate != epoch) {
			return nil, ErrImageStale
		}
	}
	cfg.InventoryEpochPending = true
	cfg.InventoryEpochCandidate = epoch
	cfg.InventoryEpochGeneration++
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	updated := imageSyncGuard(cfg)
	return &updated, nil
}

// CompleteImageInventoryEpoch installs all candidate receipts and their local
// effects in the same transaction as the coverage result and gate release.
func (s *Store) CompleteImageInventoryEpoch(ctx context.Context, at time.Time, epoch string, rows []ImageRemoteAccount, guard *ImageSyncGuard) error {
	if !imageInventoryEpoch.MatchString(epoch) || at.IsZero() {
		return ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	if !guard.matches(cfg) || !cfg.InventoryEpochPending || epoch != cfg.InventoryEpochCandidate || cfg.RetiredInventoryEpochs[epoch] {
		return ErrImageStale
	}
	var running bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM image_tasks t
 JOIN image_bindings b ON b.id=t.binding_id WHERE b.source_instance=? AND b.target_instance=? AND t.state='running')
 OR EXISTS(SELECT 1 FROM plan_confirmation_items i JOIN plan_confirmation_batches b ON b.id=i.batch_id
           WHERE b.request_key LIKE 'image-%' AND i.state='running')`,
		cfg.Source, cfg.Target).Scan(&running); err != nil {
		return err
	}
	if running {
		return ErrImageInventoryDraining
	}
	seen := make(map[int64]string, len(rows))
	var previousID int64
	for _, row := range rows {
		if row.InventoryEpoch != epoch || row.SourceInstance != cfg.Source || row.AccountID <= previousID {
			return ErrImageInventoryProtocol
		}
		if err = s.reconcileImageAccountTx(ctx, tx, &cfg, row); err != nil {
			return err
		}
		previousID = row.AccountID
		seen[row.AccountID] = row.OperationID
	}
	if cfg.InventoryEpoch != "" && cfg.InventoryEpoch != epoch {
		if cfg.RetiredInventoryEpochs == nil {
			cfg.RetiredInventoryEpochs = make(map[string]bool)
		}
		cfg.RetiredInventoryEpochs[cfg.InventoryEpoch] = true
	}
	cfg.InventoryEpoch = epoch
	cfg.InventoryEpochCandidate = ""
	cfg.InventoryEpochPending = false
	if err = s.completeImageSupplySyncTx(ctx, tx, &cfg, at, seen, "snapshot_unavailable"); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ReconcileImageAccount(ctx context.Context, target string, row ImageRemoteAccount) error {
	return s.reconcileImageAccount(ctx, target, row, nil, nil)
}

func (s *Store) ReconcileImageInventoryRow(ctx context.Context, target string, row ImageRemoteAccount, guard *ImageSyncGuard) error {
	if guard == nil {
		return ErrImageInvalid
	}
	return s.reconcileImageAccount(ctx, target, row, guard, nil)
}

func (s *Store) ReconcileImageTaskReceipt(ctx context.Context, task ImageTask, row ImageRemoteAccount) error {
	return s.reconcileImageAccount(ctx, task.TargetInstance, row, nil, &task)
}

func (cfg imageConfig) checkInventoryResponse(epoch string, task *ImageTask) error {
	if task != nil && task.InventoryEpoch != cfg.InventoryEpoch {
		return ErrImageInventoryEpochChanged
	}
	if epoch == "" && cfg.InventoryEpoch != "" {
		return ErrImageInventoryRowOutdated
	}
	if epoch != cfg.InventoryEpoch || cfg.RetiredInventoryEpochs[epoch] {
		return ErrImageInventoryEpochChanged
	}
	if cfg.InventoryEpochPending && (task == nil || epoch == "") {
		return ErrImagePaused
	}
	return nil
}

func responseEpoch(epochs []string) string {
	if len(epochs) == 0 {
		return ""
	}
	return epochs[0]
}

type imageInventoryDigests struct {
	persisted string
	usage     string
}

func (row ImageRemoteAccount) validateInventoryRevision() error {
	if row.InventoryEpoch == "" && row.RowRevision == nil && row.ProjectionAt == nil {
		return nil
	}
	if !imageInventoryEpoch.MatchString(row.InventoryEpoch) ||
		row.RowRevision == nil || *row.RowRevision <= 0 || *row.RowRevision > maxImageSafeInteger ||
		row.UsageRevision == nil || *row.UsageRevision < 0 || *row.UsageRevision > maxImageSafeInteger ||
		row.ProjectionAt == nil || row.ProjectionAt.IsZero() ||
		row.SuccessfulImagesTotal != nil && (*row.SuccessfulImagesTotal < 0 || *row.SuccessfulImagesTotal > maxImageSafeInteger) ||
		row.QuotaRemaining != nil && (*row.QuotaRemaining < 0 || int64(*row.QuotaRemaining) > maxImageSafeInteger) {
		return ErrImageInventoryProtocol
	}
	return nil
}

func (row ImageRemoteAccount) inventoryDigests() (imageInventoryDigests, error) {
	usage, err := imageInventoryDigest(struct {
		ImageUsageSnapshot
		QuotaRemaining               *int
		QuotaMode                    string
		QuotaResetAt, QuotaCheckedAt *time.Time
		QuotaUncertain               bool
	}{row.ImageUsageSnapshot, row.QuotaRemaining, row.QuotaMode, row.QuotaResetAt, row.QuotaCheckedAt, row.QuotaUncertain})
	if err != nil {
		return imageInventoryDigests{}, err
	}
	row.InventoryEpoch, row.InventoryRowDigest, row.InventoryUsageDigest = "", "", ""
	row.RowRevision, row.InventoryUsageRevision, row.ProjectionAt, row.ProjectionStale = nil, nil, nil, false
	row.ProjectionRowRevision = 0
	row.DispatchBlockReason, row.CooldownUntil, row.QuotaRecheckNotBefore = "", nil, nil
	persisted, err := imageInventoryDigest(row)
	return imageInventoryDigests{persisted: persisted, usage: usage}, err
}

func imageInventoryDigest(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (row *ImageRemoteAccount) mergeInventoryRow(previous ImageRemoteAccount) error {
	if err := row.validateInventoryRevision(); err != nil {
		return err
	}
	if row.RowRevision == nil {
		if previous.RowRevision != nil {
			return ErrImageInventoryRowOutdated
		}
		return nil
	}
	digests, err := row.inventoryDigests()
	if err != nil {
		return err
	}
	row.InventoryRowDigest, row.InventoryUsageDigest = digests.persisted, digests.usage
	row.InventoryUsageRevision = row.UsageRevision
	sameEpoch := previous.InventoryEpoch == row.InventoryEpoch && previous.RowRevision != nil
	if sameEpoch {
		switch {
		case *row.RowRevision < *previous.RowRevision:
			return ErrImageInventoryRowOutdated
		case *row.RowRevision == *previous.RowRevision && digests.persisted != previous.InventoryRowDigest:
			return ErrImageInventoryProtocol
		case previous.InventoryUsageRevision == nil || *row.UsageRevision < *previous.InventoryUsageRevision:
			return ErrImageInventoryProtocol
		case *row.UsageRevision == *previous.InventoryUsageRevision && digests.usage != previous.InventoryUsageDigest:
			return ErrImageInventoryProtocol
		}
	}
	if !row.ImageUsageSnapshot.normalize() {
		return ErrImageInventoryProtocol
	}
	row.DispatchBlockReason = imageDispatchBlockReason(row.DispatchBlockReason)
	row.ProjectionStale = false
	row.ProjectionRowRevision = *row.RowRevision
	if sameEpoch && previous.ProjectionAt != nil {
		sameProjectionRevision := *row.RowRevision == previous.ProjectionRowRevision
		projectionEqual := row.DispatchBlockReason == previous.DispatchBlockReason &&
			imageProjectionTimeEqual(row.CooldownUntil, previous.CooldownUntil) &&
			imageProjectionTimeEqual(row.QuotaRecheckNotBefore, previous.QuotaRecheckNotBefore)
		if row.ProjectionAt.Before(*previous.ProjectionAt) ||
			sameProjectionRevision && row.ProjectionAt.Equal(*previous.ProjectionAt) && !projectionEqual {
			row.ProjectionAt, row.ProjectionRowRevision = previous.ProjectionAt, previous.ProjectionRowRevision
			row.CooldownUntil = previous.CooldownUntil
			row.QuotaRecheckNotBefore = previous.QuotaRecheckNotBefore
			row.DispatchBlockReason = previous.DispatchBlockReason
			row.ProjectionStale = true
		}
	}
	return nil
}

func markImageInventoryRowStale(ctx context.Context, tx *sql.Tx, cfg imageConfig, accountID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE image_bindings SET remote_json=json_set(remote_json,'$._projection_stale',json('true'))
 WHERE source_instance=? AND target_instance=? AND auth_account_id=?`, cfg.Source, cfg.Target, accountID)
	return err
}

func imageProjectionTimeEqual(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

// Track the effect of an already accepted enrollment without promoting the
// binding to ready or replacing an installed revision during reauthorization.
func saveUnreportedImageActivationTx(ctx context.Context, tx *sql.Tx, b imageBinding, row ImageRemoteAccount, now int64) error {
	old := b.Remote
	if old.OperationID != "" && (old.OperationID != row.OperationID || old.SourceInstance != row.SourceInstance ||
		old.AccountID != row.AccountID || old.AcceptedRevision != row.AcceptedRevision ||
		old.WebUserID != nil && !sameImageIdentity(old.WebUserID, row.WebUserID)) {
		return &imageReconcileError{ErrImageConflict, "cached_profile_mismatch"}
	}
	if row.RowRevision == nil {
		row.mergeUsage(old)
	}
	row.ProjectionStale = true
	row.QuotaRemaining, row.QuotaTotal, row.CycleSuccessRanges = nil, nil, nil
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_bindings SET remote_json=?,active_revision=?,credential_revision=?,
 web_user_id=?,control_revision=control_revision+(state<>'quota_wait'),
 updated_at=CASE WHEN state<>'quota_wait' OR reason<>'quota_unreported' THEN ? ELSE updated_at END,
 state='quota_wait',reason='quota_unreported' WHERE id=?`,
		string(raw), row.ActiveRevision, row.CredentialRevision, *row.WebUserID, now, b.ID)
	return err
}

// A pending delivery can advance the observed version without replacing a
// previously installed receipt that still proves the local binding.
func saveImageVersionOnlyTx(ctx context.Context, tx *sql.Tx, b imageBinding, observed ImageRemoteAccount) error {
	if observed.RowRevision == nil {
		return nil
	}
	row := b.Remote
	row.InventoryEpoch, row.RowRevision, row.InventoryUsageRevision = observed.InventoryEpoch, observed.RowRevision, observed.InventoryUsageRevision
	row.InventoryRowDigest, row.InventoryUsageDigest = observed.InventoryRowDigest, observed.InventoryUsageDigest
	row.ProjectionStale = true
	raw, err := json.Marshal(row)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE image_bindings SET remote_json=? WHERE id=?`, string(raw), b.ID)
	return err
}
