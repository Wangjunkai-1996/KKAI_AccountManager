package store

import (
	"context"
	"database/sql"
	"time"
)

func integrityPause(code string) bool {
	return code == "reconcile_conflict" || code == "target_state_regressed"
}

func imageConflictCode(reason string) string {
	switch reason {
	case "configuration_mismatch", "revision_regressed", "receipt_missing", "web_user_mismatch",
		"installed_state_invalid", "quota_unreported", "pending_receipt_mismatch", "cached_profile_mismatch",
		"saved_receipt_mismatch", "permanent_binding", "unexpected_receipt_state":
		return reason
	}
	return ""
}

func imageRecoveryCode(reason string) string {
	switch reason {
	case "cursor_invalid", "snapshot_unavailable", "snapshot_changed", "evidence_incomplete", "pending_write", "check_timeout":
		return reason
	}
	return ""
}

// Reuse the same event across retries of a single persistence attempt.
type ImageConflictEvent struct {
	id string
	at time.Time
}

func NewImageConflictEvent() ImageConflictEvent {
	id, err := newImageOperationID()
	if err != nil {
		return ImageConflictEvent{}
	}
	return ImageConflictEvent{id, time.Now().UTC()}
}

func (s *Store) RecordImageConflict(ctx context.Context, code string, cause error, event ImageConflictEvent) error {
	now := time.Now().UTC()
	if !integrityPause(code) || event.id == "" || now.Sub(event.at) > time.Minute {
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
	if _, ok := cfg.ConflictEvents[event.id]; ok {
		return nil
	}
	if cfg.ConflictEvents == nil {
		cfg.ConflictEvents = make(map[string]time.Time)
	}
	for id, at := range cfg.ConflictEvents {
		if now.Sub(at) > time.Minute {
			delete(cfg.ConflictEvents, id)
		}
	}
	cfg.ConflictEvents[event.id] = event.at
	if !integrityPause(cfg.PausedReason) {
		cfg.PausedAt = &event.at
		cfg.ConflictCount = 1
	} else if cfg.ConflictCount > 0 {
		cfg.ConflictCount++
	}
	cfg.ConflictGeneration++
	cfg.PausedReason = code
	cfg.ConflictReason = imageConflictCode(ImageReconcileConflictReason(cause))
	cfg.RecoveryBlockReason = ""
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		return err
	}
	return tx.Commit()
}

// A complete page sequence is evidence of coverage only for the exact receipts
// observed in that pass. Persist gaps and the successful timestamp atomically.
func (cfg *imageConfig) checkImageCoverage(ctx context.Context, tx *sql.Tx, seen map[int64]string, block string) error {
	rows, err := tx.QueryContext(ctx, `SELECT auth_account_id, coalesce(json_extract(remote_json,'$.operation_id'),'')
 FROM image_bindings WHERE source_instance=? AND target_instance=? AND (accepted_revision>0 OR active_revision>0 OR state='ready')`, cfg.Source, cfg.Target)
	if err != nil {
		return err
	}
	defer rows.Close()
	cfg.MissingReceipts = nil
	for rows.Next() {
		var id int64
		var op string
		if err = rows.Scan(&id, &op); err != nil {
			return err
		}
		if op == "" || seen[id] != op {
			if cfg.MissingReceipts == nil {
				cfg.MissingReceipts = make(map[int64]bool)
			}
			cfg.MissingReceipts[id] = true
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if integrityPause(cfg.PausedReason) {
		if len(cfg.MissingReceipts) > 0 || len(seen) == 0 {
			block = "evidence_incomplete"
		}
		cfg.RecoveryBlockReason = imageRecoveryCode(block)
	}
	return nil
}

// ImageSyncGuard identifies the local state at the beginning of a read.
type ImageSyncGuard struct {
	generation, revision     int64
	source, target, pause    string
	at                       time.Time
	InventoryEpoch           string
	InventoryEpochPending    bool
	InventoryEpochCandidate  string
	inventoryEpochGeneration int64
}

func imageSyncGuard(cfg imageConfig) ImageSyncGuard {
	g := ImageSyncGuard{generation: cfg.ConflictGeneration, revision: cfg.Revision, source: cfg.Source, target: cfg.Target, pause: cfg.PausedReason,
		InventoryEpoch: cfg.InventoryEpoch, InventoryEpochPending: cfg.InventoryEpochPending,
		InventoryEpochCandidate: cfg.InventoryEpochCandidate, inventoryEpochGeneration: cfg.InventoryEpochGeneration}
	if cfg.LastReconciledAt != nil {
		g.at = cfg.LastReconciledAt.UTC()
	}
	return g
}

func (g *ImageSyncGuard) IntegrityPaused() bool { return g != nil && integrityPause(g.pause) }

// AfterReconcileConflict accounts for exactly one persisted conflict. Never
// adopt unrelated configuration, epoch or pause changes midway through a scan.
func (g ImageSyncGuard) AfterReconcileConflict() *ImageSyncGuard {
	g.pause = "reconcile_conflict"
	g.generation++
	return &g
}

func (g *ImageSyncGuard) matches(cfg imageConfig) bool {
	return g != nil && cfg.Configured && *g == imageSyncGuard(cfg)
}

func (s *Store) BeginImageSync(ctx context.Context) (*ImageSyncGuard, error) {
	cfg, err := s.imageSettings(ctx, s.db)
	if err != nil {
		return nil, err
	}
	g := imageSyncGuard(cfg)
	return &g, nil
}

func (s *Store) SetImageRecoveryBlock(ctx context.Context, reason string, guard *ImageSyncGuard) error {
	if imageRecoveryCode(reason) == "" {
		return ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil || !guard.matches(cfg) || !integrityPause(cfg.PausedReason) || cfg.RecoveryBlockReason == reason {
		return err
	}
	cfg.RecoveryBlockReason = reason
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		return err
	}
	return tx.Commit()
}

func (cfg imageConfig) snapshotStale(at time.Time) bool {
	stamp := cfg.LastReconciledAt
	return !cfg.Configured || cfg.InventoryEpochPending || stamp == nil || stamp.IsZero() || stamp.After(at) || at.Sub(*stamp) > 3*time.Minute
}

// These fields describe local evidence for the UI only.
func (b imageBinding) snapshotAvailable(source string, id int64, at time.Time) bool {
	r := b.Remote
	if r.ProjectionStale || r.QuotaUncertain || b.State != "ready" || r.State != "ready" || r.Permanent || !b.currentActiveRemote(source, id) ||
		r.DispatchBlockReason != "" || (r.CooldownUntil != nil && r.CooldownUntil.After(at)) {
		return false
	}
	if r.OperationID == "" || !imageInstalledProfile(b, r) {
		return false
	}
	if ob := r.Observation; ob != nil {
		if ob.Kind != "transient" || ob.ID == "" || ob.ManagedRevision != r.ActiveRevision || ob.CredentialRevision != r.CredentialRevision {
			return false
		}
		switch ob.Code {
		case "upstream_timeout", "upstream_5xx":
		default:
			return false
		}
	}
	if r.QuotaMode != "" {
		return b.quotaDiagnostic(source, id, at) == "unreported"
	}
	if r.QuotaRemaining == nil || *r.QuotaRemaining <= 0 || int64(*r.QuotaRemaining) > maxImageSafeInteger {
		return false
	}
	if r.QuotaCheckedAt != nil {
		if r.QuotaCheckedAt.IsZero() || r.QuotaCheckedAt.After(at) || *r.QuotaRemaining == 1 && at.Sub(*r.QuotaCheckedAt) >= time.Hour {
			return false
		}
	}
	return !r.quotaExpired(at)
}

func (r ImageRemoteAccount) quotaExpired(at time.Time) bool {
	return r.QuotaResetAt != nil && !at.Before(*r.QuotaResetAt) && (r.QuotaCheckedAt == nil || r.QuotaCheckedAt.Before(*r.QuotaResetAt))
}

func (b imageBinding) quotaDiagnostic(source string, id int64, at time.Time) string {
	r := b.Remote
	if !r.QuotaUncertain && r.QuotaMode == "unreported" && r.QuotaRemaining == nil && r.QuotaCheckedAt != nil && !r.QuotaCheckedAt.IsZero() &&
		r.CheckedAt != nil && r.CheckedAt.Equal(*r.QuotaCheckedAt) && !r.CheckedAt.After(at) && !r.quotaExpired(at) &&
		b.State == "ready" && r.State == "ready" && !r.Permanent && r.OperationID != "" && b.currentActiveRemote(source, id) &&
		r.WorkspaceID != nil && r.PlanType != nil && imageInstalledProfile(b, r) {
		return "unreported"
	}
	return ""
}
