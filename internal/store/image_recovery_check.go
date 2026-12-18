package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"strconv"
	"time"
)

// InspectImageStorage runs outside the normal scan while writes are suspended.
func (s *Store) InspectImageStorage(ctx context.Context) (bool, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return false, err
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id
 WHERE b.source_instance=? AND b.target_instance=? AND t.sent=1 AND t.state NOT IN ('done','superseded'))`, cfg.Source, cfg.Target).Scan(&pending)
	return pending, err
}

// The independent check observes only durable receipts. It never advances
// operations or derives a successful outcome from an account count.
type ImageRecoveryCheck struct {
	guard ImageSyncGuard
	local map[int64]imageRecoveryRow
}

type imageRecoveryRow struct {
	binding       imageBinding
	operation     string
	result        imageOperationResult
	sent, pending bool
	legacy        bool
}

func readImageRecoveryRows(ctx context.Context, tx *sql.Tx, cfg imageConfig) (map[int64]imageRecoveryRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+qualifiedImageColumns("b", imageBindingColumns)+`,
 coalesce(t.operation_id,''),coalesce(t.result_json,'{}'),coalesce(t.sent=1 AND t.state='done' AND t.desired_state=b.desired_state
 AND t.permanent=b.permanent AND t.enrollment_source=b.enrollment_source AND t.phase IN ('apply','verify'),0),
 EXISTS(SELECT 1 FROM image_tasks p WHERE p.binding_id=b.id AND p.sent=1
 AND p.state NOT IN ('done','superseded'))
 FROM image_bindings b LEFT JOIN image_tasks t ON t.binding_id=b.id AND t.managed_revision=b.accepted_revision AND t.phase<>'review'
 WHERE b.source_instance=? AND b.target_instance=?`, cfg.Source, cfg.Target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[int64]imageRecoveryRow)
	for rows.Next() {
		var r imageRecoveryRow
		var raw, resultJSON string
		if err = rows.Scan(append(r.binding.scanValues(&raw), &r.operation, &resultJSON, &r.sent, &r.pending)...); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &r.binding.Remote); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(resultJSON), &r.result); err != nil {
			return nil, err
		}
		r.legacy = resultJSON == "{}" // The schema's original history default.
		result[r.binding.AccountID] = r
	}
	return result, rows.Err()
}

func (s *Store) BeginImageRecoveryCheck(ctx context.Context, at time.Time) (*ImageRecoveryCheck, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil || cfg.InventoryEpochPending || !integrityPause(cfg.PausedReason) || cfg.LastReconciledAt == nil || !cfg.LastReconciledAt.Equal(at) {
		return nil, err
	}
	rows, err := readImageRecoveryRows(ctx, tx, cfg)
	if err != nil {
		return nil, err
	}
	return &ImageRecoveryCheck{imageSyncGuard(cfg), rows}, nil
}

func (r imageRecoveryRow) matches(remote ImageRemoteAccount) bool {
	b := r.binding
	if !r.sent || r.operation == "" || r.operation != remote.OperationID || b.Remote.OperationID != r.operation ||
		b.SourceInstance != remote.SourceInstance || b.AccountID != remote.AccountID || b.ManagedRevision != b.AcceptedRevision ||
		b.AcceptedRevision <= 0 || b.AcceptedRevision != remote.AcceptedRevision || b.ActiveRevision != remote.ActiveRevision || b.ActiveRevision != b.AcceptedRevision ||
		b.CredentialRevision != remote.CredentialRevision || b.DesiredState != remote.DesiredState ||
		b.TerminalBlocked != remote.TerminalBlocked || b.Permanent != remote.Permanent {
		return false
	}
	switch remote.DesiredState {
	case "active":
		// Prove the installed operation from its durable result. Later health
		// observations do not grant dispatch or permission to reauthorize.
		revisionMatches := r.result.AcceptedRevision == b.AcceptedRevision && r.result.ActiveRevision == b.ActiveRevision &&
			r.result.CredentialRevision > 0 && r.result.CredentialRevision <= b.CredentialRevision
		installed := r.result.Outcome == "installed" && revisionMatches
		// Applied enrollments prove the write while quota is explicitly unknown.
		applied := r.result.Outcome == "applied" && revisionMatches && r.result.Reason != nil &&
			*r.result.Reason == "quota_unreported" && r.result.ObservedAt != nil && !r.result.ObservedAt.IsZero() &&
			b.EnrollmentSource == ImageSourceDirect && b.State == "quota_wait" && b.Remote.QuotaRemaining == nil &&
			remote.State == "ready" && remote.QuotaMode == "unreported" && remote.QuotaRemaining == nil
		// Preserve legacy matching without inventing operation history. Only a
		// recorded installation can explain reauth or review state transitions.
		if r.legacy {
			installed = b.State == remote.State && remote.State != "reauth_required" ||
				(b.State == "ready" || b.State == "quota_wait") && (remote.State == "ready" || remote.State == "quota_wait")
		}
		return (installed || applied) &&
			!remote.Permanent && (remote.State == "ready" || remote.State == "quota_wait" || remote.State == "reauth_required" || remote.State == "review_required") &&
			b.WebUserID != "" && imageInstalledProfile(b, remote)
	case "removed":
		return b.State == remote.State && remote.State == "removed" && (!remote.Permanent || remote.TerminalBlocked)
	case "paused":
		return b.State == remote.State && remote.State == "paused" && !remote.Permanent && !remote.TerminalBlocked
	}
	return false
}

// Publish diagnostic changes only for the same scan, configuration and pause.
// A later complete scan, not this check, can replace an existing coverage gap.
func (s *Store) FinishImageRecoveryCheck(ctx context.Context, check *ImageRecoveryCheck, remote map[int64]ImageRemoteAccount, block string) error {
	if check == nil || !check.guard.IntegrityPaused() || block != "" && imageRecoveryCode(block) == "" {
		return ErrImageInvalid
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil || !check.guard.matches(cfg) {
		return err
	}
	current, err := readImageRecoveryRows(ctx, tx, cfg)
	if err != nil {
		return err
	}
	cfg.RecoveryRemovalTaskID = 0
	switch {
	case !reflect.DeepEqual(check.local, current):
		block = "snapshot_changed"
	case cfg.snapshotStale(time.Now().UTC()):
		block = "evidence_incomplete"
	case block == "":
		matched := 0
		var pendingCount int
		var missingPending imageBinding
		for id, local := range current {
			if local.pending {
				pendingCount++
				if _, present := remote[id]; !present {
					missingPending = local.binding
				}
			}
			if local.binding.AcceptedRevision == 0 && local.binding.ActiveRevision == 0 && !local.binding.Permanent && !local.pending {
				continue
			}
			if local.matches(remote[id]) {
				matched++
				continue
			}
			if cfg.MissingReceipts == nil {
				cfg.MissingReceipts = make(map[int64]bool)
			}
			cfg.MissingReceipts[id] = true
		}
		if matched == 0 || matched != len(remote) || len(cfg.MissingReceipts) > 0 {
			block = "evidence_incomplete"
		}
		if pendingCount > 0 {
			block = "pending_write"
		}
		// Both completed reads agree that this binding is absent. Keep the
		// integrity pause and allow only a proven replacement of the missing write.
		if cfg.PausedReason == "reconcile_conflict" && len(remote) > 0 && pendingCount == 1 && missingPending.ID != 0 {
			cfg.RecoveryRemovalTaskID, err = imageRecoveryRemovalTask(ctx, tx, missingPending)
			if err != nil {
				return err
			}
		}
	}
	if block == "" {
		// Keep the recovery evidence and pause clearance in the same transaction.
		raw, err := json.Marshal(struct {
			RecoveredAt        time.Time  `json:"recovered_at"`
			PausedReason       string     `json:"paused_reason"`
			PausedAt           *time.Time `json:"paused_at,omitempty"`
			ConflictReason     string     `json:"conflict_reason,omitempty"`
			ConflictCount      int64      `json:"conflict_count,omitempty"`
			ConflictGeneration int64      `json:"conflict_generation"`
			ReceiptCount       int        `json:"receipt_count"`
		}{time.Now().UTC(), cfg.PausedReason, cfg.PausedAt, imageConflictCode(cfg.ConflictReason),
			cfg.ConflictCount, cfg.ConflictGeneration, len(remote)})
		if err != nil {
			return err
		}
		cipher, err := s.seal(string(raw))
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO store_meta(key,value_cipher) VALUES(?,?)`,
			"image_supply_recovery_v1:"+strconv.FormatInt(cfg.ConflictGeneration, 10), cipher); err != nil {
			return err
		}
		cfg.PausedReason = ""
		cfg.PausedAt = nil
		cfg.ConflictReason = ""
		cfg.ConflictCount = 0
	}
	cfg.RecoveryBlockReason = block
	if err = s.saveImageSettings(ctx, tx, cfg); err != nil {
		return err
	}
	return tx.Commit()
}
