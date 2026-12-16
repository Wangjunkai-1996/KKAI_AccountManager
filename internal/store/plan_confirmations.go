package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var (
	ErrPlanConfirmationNotFound       = errors.New("plan confirmation not found")
	ErrPlanConfirmationConflict       = errors.New("plan confirmation request key conflict")
	ErrPlanConfirmationInvalid        = errors.New("invalid plan confirmation request")
	ErrInspectionConfirmationDeferred = errors.New("inspection confirmation deferred")
	ErrPlanConfirmationStale          = errors.New("plan confirmation changed")
)

const (
	PlanQueued         = "queued"
	PlanRunning        = "running"
	PlanRetryWait      = "retry_wait"
	PlanCompleted      = "completed"
	PlanRequiresAction = "requires_action"
	PlanFailed         = "failed"
	PlanCanceled       = "canceled"
	PlanSkipped        = "skipped"
	PlanSuperseded     = "superseded"
)

type PlanConfirmationCounts struct {
	Requested       int `json:"requested"`
	Accepted        int `json:"accepted"`
	AlreadyRunning  int `json:"already_running"`
	Skipped         int `json:"skipped"`
	Finished        int `json:"finished"`
	Free            int `json:"free"`
	Paid            int `json:"paid"`
	PlanUnconfirmed int `json:"plan_unconfirmed"`
	Failed          int `json:"failed"`
	RequiresAction  int `json:"requires_action"`
	Canceled        int `json:"canceled"`
	Superseded      int `json:"superseded"`
}

type PlanConfirmationItem struct {
	InspectionBatchID string     `json:"-"`
	ID                int64      `json:"id"`
	AccountID         int64      `json:"account_id"`
	Disposition       string     `json:"disposition"`
	State             string     `json:"state"`
	Outcome           *string    `json:"outcome"`
	ReasonCode        *string    `json:"reason_code"`
	OwnerBatchID      *string    `json:"owner_batch_id"`
	NextRetryAt       *time.Time `json:"next_retry_at"`
	SourceVersion     int64      `json:"-"`
	AttemptID         int64      `json:"-"`
	RetryCount        int        `json:"-"`
	WorkspaceEventID  int64      `json:"-"`
}

type PlanConfirmationBatch struct {
	InspectionResume *InspectionConfirmationResume `json:"inspection_resume,omitempty"`
	ID               string                        `json:"id"`
	State            string                        `json:"state"`
	Trigger          string                        `json:"trigger"`
	PauseReason      *string                       `json:"pause_reason"`
	CreatedAt        time.Time                     `json:"created_at"`
	FinishedAt       *time.Time                    `json:"finished_at"`
	Counts           PlanConfirmationCounts        `json:"counts"`
	Items            []PlanConfirmationItem        `json:"items,omitempty"`
}

type PlanConfirmationWork struct {
	PlanConfirmationItem
	BatchID string
	Trigger string
}

func (s *Store) migratePlanConfirmations() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS plan_confirmation_batches (
 id TEXT PRIMARY KEY NOT NULL, request_key TEXT UNIQUE NOT NULL, request_hash TEXT NOT NULL,
 trigger TEXT NOT NULL CHECK(trigger IN ('manual','workspace')),
 state TEXT NOT NULL DEFAULT 'active' CHECK(state IN ('active','stopping','completed','stopped')),
 created_at INTEGER NOT NULL, finished_at INTEGER
);
CREATE TABLE IF NOT EXISTS plan_confirmation_items (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 batch_id TEXT NOT NULL REFERENCES plan_confirmation_batches(id) ON DELETE RESTRICT,
 account_id INTEGER NOT NULL CHECK(account_id>0),
 disposition TEXT NOT NULL CHECK(disposition IN ('accepted','already_running','skipped')),
 state TEXT NOT NULL CHECK(state IN ('queued','running','retry_wait','completed','requires_action','failed','skipped','canceled','superseded')),
 source_version INTEGER NOT NULL CHECK(source_version>=0),
 outcome TEXT CHECK(outcome IN ('free','paid','plan_unconfirmed')),
 reason_code TEXT,
 owner_item_id INTEGER REFERENCES plan_confirmation_items(id) ON DELETE RESTRICT,
 workspace_event_id INTEGER REFERENCES account_lifecycle_events(id) ON DELETE RESTRICT,
 attempt_id INTEGER REFERENCES login_attempts(id) ON DELETE SET NULL,
 retry_count INTEGER NOT NULL DEFAULT 0 CHECK(retry_count>=0),
 next_retry_at INTEGER, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, finished_at INTEGER,
 UNIQUE(batch_id,account_id),
 CHECK((state='completed')=(outcome IS NOT NULL)),
 CHECK(disposition='accepted' OR (state='skipped' AND attempt_id IS NULL))
);
CREATE UNIQUE INDEX IF NOT EXISTS plan_confirmation_active_account ON plan_confirmation_items(account_id)
 WHERE disposition='accepted' AND state IN ('queued','running','retry_wait');
CREATE UNIQUE INDEX IF NOT EXISTS plan_confirmation_attempt ON plan_confirmation_items(attempt_id) WHERE attempt_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS plan_confirmation_due ON plan_confirmation_items(state,next_retry_at,id);
`)
	if err != nil {
		return err
	}
	var exists bool
	if err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('login_attempts') WHERE name='plan_confirmation_item_id')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err = s.db.Exec(`ALTER TABLE login_attempts ADD COLUMN plan_confirmation_item_id INTEGER REFERENCES plan_confirmation_items(id) ON DELETE RESTRICT`); err != nil {
			return err
		}
	}
	_, err = s.db.Exec(`CREATE INDEX IF NOT EXISTS plan_confirmation_attempt_history ON login_attempts(plan_confirmation_item_id,id)`)
	return err
}

func normalizePlanConfirmationRequest(key string, ids []int64, internal bool) ([]int64, string, error) {
	if len(key) < 1 || len(key) > 128 || len(ids) < 1 || len(ids) > 100 || (!internal && (strings.HasPrefix(key, "workspace-") || strings.HasPrefix(key, "image-") || strings.HasPrefix(key, "inspection-"))) {
		return nil, "", ErrPlanConfirmationInvalid
	}
	for _, c := range key {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return nil, "", ErrPlanConfirmationInvalid
		}
	}
	ids = slices.Clone(ids)
	for _, id := range ids {
		if id <= 0 {
			return nil, "", ErrPlanConfirmationInvalid
		}
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	body, _ := json.Marshal(ids)
	hash := sha256.Sum256(body)
	return ids, hex.EncodeToString(hash[:]), nil
}

func (s *Store) CreatePlanConfirmation(ctx context.Context, key string, ids []int64) (PlanConfirmationBatch, bool, error) {
	return s.createPlanConfirmation(ctx, key, ids, 0)
}

// LookupPlanConfirmation returns a durable receipt even when new work is paused.
func (s *Store) LookupPlanConfirmation(ctx context.Context, key string, ids []int64) (PlanConfirmationBatch, bool, error) {
	_, hash, err := normalizePlanConfirmationRequest(key, ids, false)
	if err != nil {
		return PlanConfirmationBatch{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PlanConfirmationBatch{}, false, err
	}
	defer tx.Rollback()
	return lookupPlanConfirmationTx(ctx, tx, key, hash)
}

func lookupPlanConfirmationTx(ctx context.Context, tx *sql.Tx, key, hash string) (PlanConfirmationBatch, bool, error) {
	var id, storedHash string
	err := tx.QueryRowContext(ctx, `SELECT id,request_hash FROM plan_confirmation_batches WHERE request_key=?`, key).Scan(&id, &storedHash)
	if errors.Is(err, sql.ErrNoRows) {
		return PlanConfirmationBatch{}, false, nil
	}
	if err != nil {
		return PlanConfirmationBatch{}, false, err
	}
	if storedHash != hash {
		return PlanConfirmationBatch{}, false, ErrPlanConfirmationConflict
	}
	batch, err := readPlanConfirmationTx(ctx, tx, id)
	return batch, err == nil, err
}

var errWorkspaceOwnerVersion = errors.New("workspace review waiting for an older owner")

func (s *Store) createPlanConfirmation(ctx context.Context, key string, ids []int64, eventID int64, imageWork ...ImageTask) (PlanConfirmationBatch, bool, error) {
	return s.createPlanConfirmationSource(ctx, key, ids, eventID, nil, imageWork...)
}

func (s *Store) createPlanConfirmationSource(ctx context.Context, key string, ids []int64, eventID int64, inspection *InspectionFinding, imageWork ...ImageTask) (PlanConfirmationBatch, bool, error) {
	var empty PlanConfirmationBatch
	ids, hash, err := normalizePlanConfirmationRequest(key, ids, eventID > 0 || len(imageWork) > 0 || inspection != nil)
	if err != nil {
		return empty, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return empty, false, err
	}
	defer tx.Rollback()
	if existing, found, err := lookupPlanConfirmationTx(ctx, tx, key, hash); found || err != nil {
		return existing, found, err
	}
	if inspection != nil {
		if err = validateInspectionPlanSource(ctx, tx, *inspection); err != nil {
			return empty, false, err
		}
	}
	if len(imageWork) > 0 {
		if err := s.checkImageTaskTx(ctx, tx, imageWork[0], true); err != nil {
			return empty, false, err
		}
	}
	var bytes [16]byte
	if _, err = rand.Read(bytes[:]); err != nil {
		return empty, false, err
	}
	id := hex.EncodeToString(bytes[:])
	trigger := "manual"
	if eventID > 0 {
		trigger = "workspace"
	}
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `INSERT INTO plan_confirmation_batches(id,request_key,request_hash,trigger,created_at) VALUES(?,?,?,?,?)`, id, key, hash, trigger, now); err != nil {
		return empty, false, err
	}
	for _, accountID := range ids {
		account, reason, err := planConfirmationEligibilityTx(ctx, tx, accountID)
		if err == nil && inspection != nil && reason == "outside_scope" {
			reason, err = inspectionPlanCredentialsReason(ctx, tx, accountID)
		}
		if err != nil {
			return empty, false, err
		}
		disposition, state := "accepted", PlanQueued
		var owner, workspace any
		if eventID > 0 {
			workspace = eventID
			var version sql.NullInt64
			var sameWorkspace bool
			err = tx.QueryRowContext(ctx, `SELECT e.source_credential_version,
				(e.workspace_id IS NOT NULL AND trim(e.workspace_id)<>'' AND
				(e.source_credential_version=0 OR EXISTS(SELECT 1 FROM login_attempts observation
				    WHERE observation.id=e.source_credential_version AND observation.account_id=e.account_id
				    AND observation.status='success' AND observation.chatgpt_account_id=e.workspace_id)))
				FROM account_lifecycle_events e WHERE e.id=? AND e.account_id=?
				AND e.source='workspace_issue' AND e.parent_event_id IS NULL`, eventID, accountID).Scan(&version, &sameWorkspace)
			if err != nil {
				return empty, false, err
			}
			if !sameWorkspace || !version.Valid || version.Int64 != account.CredentialVersion {
				reason = "version_changed"
			}
			// Preserve the version that authorized this event, including skipped receipts.
			if version.Valid {
				account.CredentialVersion = version.Int64
			}
		}
		if reason != "" {
			disposition, state = "skipped", PlanSkipped
		} else {
			var ownerID, ownerVersion int64
			err = tx.QueryRowContext(ctx, `SELECT id,source_version FROM plan_confirmation_items WHERE account_id=? AND disposition='accepted' AND state IN ('queued','running','retry_wait')`, accountID).Scan(&ownerID, &ownerVersion)
			if err == nil {
				if eventID > 0 && ownerVersion != account.CredentialVersion {
					// Roll back the receipt so a later scan can reconsider the event.
					return empty, false, errWorkspaceOwnerVersion
				}
				owner = ownerID
				disposition, state, reason = "already_running", PlanSkipped, "already_running"
			} else if !errors.Is(err, sql.ErrNoRows) {
				return empty, false, err
			}
		}
		var finished any
		if state == PlanSkipped {
			finished = now
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO plan_confirmation_items(batch_id,account_id,disposition,state,source_version,reason_code,owner_item_id,workspace_event_id,created_at,updated_at,finished_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, accountID, disposition, state, account.CredentialVersion, nullString(reason), owner, workspace, now, now, finished); err != nil {
			return empty, false, err
		}
	}
	if err = settlePlanConfirmationBatchTx(ctx, tx, id); err != nil {
		return empty, false, err
	}
	batch, err := readPlanConfirmationTx(ctx, tx, id)
	if err != nil {
		return empty, false, err
	}
	return batch, false, tx.Commit()
}

func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func readPlanConfirmationTx(ctx context.Context, tx *sql.Tx, id string) (PlanConfirmationBatch, error) {
	var batch PlanConfirmationBatch
	var created int64
	var finished sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT id,state,trigger,created_at,finished_at FROM plan_confirmation_batches WHERE id=?`, id).Scan(&batch.ID, &batch.State, &batch.Trigger, &created, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return batch, ErrPlanConfirmationNotFound
	}
	if err != nil {
		return batch, err
	}
	batch.CreatedAt = time.UnixMilli(created).UTC()
	if finished.Valid {
		at := time.UnixMilli(finished.Int64).UTC()
		batch.FinishedAt = &at
	}
	rows, err := tx.QueryContext(ctx, `SELECT i.id,i.account_id,i.disposition,i.state,i.outcome,i.reason_code,o.batch_id,i.next_retry_at,i.source_version,COALESCE(i.attempt_id,0),i.retry_count,COALESCE(i.workspace_event_id,0) FROM plan_confirmation_items i LEFT JOIN plan_confirmation_items o ON o.id=i.owner_item_id WHERE i.batch_id=? ORDER BY i.id`, id)
	if err != nil {
		return batch, err
	}
	defer rows.Close()
	batch.Items = []PlanConfirmationItem{}
	for rows.Next() {
		var item PlanConfirmationItem
		var next sql.NullInt64
		if err = rows.Scan(&item.ID, &item.AccountID, &item.Disposition, &item.State, &item.Outcome, &item.ReasonCode, &item.OwnerBatchID, &next, &item.SourceVersion, &item.AttemptID, &item.RetryCount, &item.WorkspaceEventID); err != nil {
			return batch, err
		}
		if next.Valid {
			at := time.UnixMilli(next.Int64).UTC()
			item.NextRetryAt = &at
		}
		batch.Items = append(batch.Items, item)
		batch.Counts.Requested++
		switch item.Disposition {
		case "accepted":
			batch.Counts.Accepted++
		case "already_running":
			batch.Counts.AlreadyRunning++
		case "skipped":
			batch.Counts.Skipped++
		}
		if item.Disposition != "accepted" || planConfirmationActive(item.State) {
			continue
		}
		batch.Counts.Finished++
		if item.Outcome != nil {
			switch *item.Outcome {
			case "free":
				batch.Counts.Free++
			case "paid":
				batch.Counts.Paid++
			case "plan_unconfirmed":
				batch.Counts.PlanUnconfirmed++
			}
		}
		switch item.State {
		case PlanFailed:
			batch.Counts.Failed++
		case PlanRequiresAction:
			batch.Counts.RequiresAction++
		case PlanCanceled:
			batch.Counts.Canceled++
		case PlanSuperseded:
			batch.Counts.Superseded++
		}
	}
	return batch, rows.Err()
}

func planConfirmationActive(state string) bool {
	return state == PlanQueued || state == PlanRunning || state == PlanRetryWait
}

func (s *Store) GetPlanConfirmation(ctx context.Context, id string) (PlanConfirmationBatch, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PlanConfirmationBatch{}, err
	}
	defer tx.Rollback()
	return readPlanConfirmationTx(ctx, tx, id)
}

func (s *Store) ListActivePlanConfirmations(ctx context.Context) ([]PlanConfirmationBatch, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM plan_confirmation_batches WHERE state IN ('active','stopping') ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	result := []PlanConfirmationBatch{}
	for _, id := range ids {
		batch, err := readPlanConfirmationTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		batch.Items = nil
		result = append(result, batch)
	}
	return result, nil
}

func settlePlanConfirmationBatchTx(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE plan_confirmation_batches SET state=CASE WHEN state='stopping' THEN 'stopped' ELSE 'completed' END,finished_at=? WHERE id=? AND state IN ('active','stopping') AND NOT EXISTS(SELECT 1 FROM plan_confirmation_items WHERE batch_id=? AND disposition='accepted' AND state IN ('queued','running','retry_wait'))`, time.Now().UnixMilli(), id, id)
	return err
}

func (s *Store) StopPlanConfirmation(ctx context.Context, id string) (PlanConfirmationBatch, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PlanConfirmationBatch{}, err
	}
	defer tx.Rollback()
	if _, err = readPlanConfirmationTx(ctx, tx, id); err != nil {
		return PlanConfirmationBatch{}, err
	}
	now := time.Now().UnixMilli()
	if err = stopCanceledInspectionTx(ctx, tx, id, now); err != nil {
		return PlanConfirmationBatch{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE plan_confirmation_batches SET state='stopping' WHERE id=? AND state='active'`, id); err != nil {
		return PlanConfirmationBatch{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE plan_confirmation_items SET state='canceled',reason_code='stopped',next_retry_at=NULL,finished_at=?,updated_at=? WHERE batch_id=? AND disposition='accepted' AND state IN ('queued','retry_wait')`, now, now, id); err != nil {
		return PlanConfirmationBatch{}, err
	}
	if err = settlePlanConfirmationBatchTx(ctx, tx, id); err != nil {
		return PlanConfirmationBatch{}, err
	}
	batch, err := readPlanConfirmationTx(ctx, tx, id)
	if err != nil {
		return batch, err
	}
	return batch, tx.Commit()
}

const imagePlanCurrent = `EXISTS (SELECT 1 FROM image_tasks task JOIN image_bindings binding ON binding.id=task.binding_id
 WHERE binding.auth_account_id=i.account_id AND binding.desired_state='active' AND binding.permanent=0 AND binding.terminal_blocked=0
 AND binding.managed_revision=task.managed_revision AND task.source_auth_version=i.source_version AND task.phase='review'
 AND task.state IN ('queued','running','retry_wait') AND b.request_key=printf('image-%d-%d',task.id,task.source_auth_version))`

// ClaimPlanConfirmation preserves the existing store API for non-service callers.
func (s *Store) ClaimPlanConfirmation(ctx context.Context, autoEnabled bool) (*PlanConfirmationWork, error) {
	return s.ClaimPlanConfirmationWithInspectionGate(ctx, autoEnabled, true)
}

func (s *Store) ClaimPlanConfirmationWithInspectionGate(ctx context.Context, autoEnabled, inspectionDispatchAllowed bool) (*PlanConfirmationWork, error) {
	tx, err := s.beginQueueTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	work := &PlanConfirmationWork{}
	imageCfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return nil, err
	}
	// A higher image intent can retire its plan confirmation before the browser
	// starts. Settle that receipt so it cannot block another plan request.
	rows, err := tx.QueryContext(ctx, `UPDATE plan_confirmation_items AS item SET state='superseded',reason_code='version_changed',next_retry_at=NULL,finished_at=?1,updated_at=?1
 WHERE item.id IN (SELECT i.id FROM plan_confirmation_items i JOIN plan_confirmation_batches b ON b.id=i.batch_id
 WHERE i.disposition='accepted' AND i.state IN ('queued','retry_wait') AND
 ((b.request_key LIKE 'image-%' AND NOT `+imagePlanCurrent+`) OR
 (b.request_key LIKE 'inspection-%' AND NOT `+inspectionPlanIdentityCurrent+`)))
 RETURNING batch_id`, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	var retired []string
	for rows.Next() {
		var batchID string
		if err = rows.Scan(&batchID); err != nil {
			rows.Close()
			return nil, err
		}
		retired = append(retired, batchID)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	for _, batchID := range retired {
		if err = settlePlanConfirmationBatchTx(ctx, tx, batchID); err != nil {
			return nil, err
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT i.id,i.account_id,i.source_version,COALESCE(i.attempt_id,0),i.retry_count,COALESCE(i.workspace_event_id,0),i.batch_id,
 CASE WHEN b.request_key LIKE 'image-%' THEN 'image' WHEN b.request_key LIKE 'inspection-%' THEN 'inspection' ELSE b.trigger END
 FROM plan_confirmation_items i JOIN plan_confirmation_batches b ON b.id=i.batch_id WHERE i.disposition='accepted'
 AND i.state IN ('queued','retry_wait') AND (i.next_retry_at IS NULL OR i.next_retry_at<=?) AND b.state='active'
 AND (CASE WHEN b.request_key LIKE 'image-%' THEN ? AND `+imagePlanCurrent+`
 WHEN b.request_key LIKE 'inspection-%' THEN ? AND `+inspectionPlanCurrent+`
 ELSE (b.trigger='manual' OR ?) END) ORDER BY i.id LIMIT 1`, time.Now().UnixMilli(), imageCfg.Enabled && imageCfg.Configured && !imageCfg.InventoryEpochPending && imagePausedReason(imageCfg) == "", autoEnabled && inspectionDispatchAllowed, autoEnabled).Scan(&work.ID, &work.AccountID, &work.SourceVersion, &work.AttemptID, &work.RetryCount, &work.WorkspaceEventID, &work.BatchID, &work.Trigger)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE plan_confirmation_items SET state='running',updated_at=? WHERE id=?`, time.Now().UnixMilli(), work.ID); err != nil {
		return nil, err
	}
	work.State = PlanRunning
	return work, tx.Commit()
}

// BeginPlanConfirmation retains the caller's account lease. It only starts an
// attempt for the existing identity and links it to the durable task atomically.
func (s *Store) BeginPlanConfirmation(ctx context.Context, lease *AccountRecoveryLease, work PlanConfirmationWork) (Attempt, error) {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.released || lease.store != s || lease.accountID != work.AccountID {
		return Attempt{}, ErrAccountBusy
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Attempt{}, err
	}
	defer tx.Rollback()
	if err = validatePlanWorkTx(ctx, tx, work, true); err != nil {
		return Attempt{}, err
	}
	if work.Trigger == "inspection" {
		if err = checkInspectionConfirmationTx(ctx, tx, work); err != nil {
			return Attempt{}, err
		}
	}
	if work.Trigger == "image" {
		var current bool
		if err = tx.QueryRowContext(ctx, `SELECT `+imagePlanCurrent+` FROM plan_confirmation_items i JOIN plan_confirmation_batches b ON b.id=i.batch_id WHERE i.id=?`, work.ID).Scan(&current); err != nil {
			return Attempt{}, err
		}
		if !current {
			return Attempt{}, ErrAccountRecoveryVersionChanged
		}
		cfg, err := s.imageSettings(ctx, tx)
		if err != nil {
			return Attempt{}, err
		}
		if !cfg.Configured || !cfg.Enabled || cfg.InventoryEpochPending || imagePausedReason(cfg) != "" {
			return Attempt{}, ErrImagePaused
		}
	}
	if work.AttemptID != 0 {
		var running bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM login_attempts WHERE id=? AND status='running')`, work.AttemptID).Scan(&running); err != nil {
			return Attempt{}, err
		}
		if running {
			return Attempt{}, ErrPlanConfirmationStale
		}
	}
	account, reason, err := planConfirmationEligibilityTx(ctx, tx, work.AccountID)
	if err == nil && work.Trigger == "inspection" && reason == "outside_scope" {
		reason, err = inspectionPlanCredentialsReason(ctx, tx, work.AccountID)
	}
	if err != nil {
		return Attempt{}, err
	}
	if reason != "" && reason != "already_running" {
		return Attempt{}, fmt.Errorf("%w: %s", ErrPlanConfirmationInvalid, reason)
	}
	if account.CredentialVersion != work.SourceVersion {
		return Attempt{}, ErrAccountRecoveryVersionChanged
	}
	now := time.Now().Unix()
	attemptID, err := beginLoginAttemptTx(ctx, tx, work.AccountID, now, true)
	if err != nil {
		return Attempt{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE login_attempts SET plan_confirmation_item_id=? WHERE id=?`, work.ID, attemptID); err != nil {
		return Attempt{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE plan_confirmation_items SET attempt_id=?,next_retry_at=NULL,updated_at=? WHERE id=?`, attemptID, time.Now().UnixMilli(), work.ID); err != nil {
		return Attempt{}, err
	}
	if err = tx.Commit(); err != nil {
		return Attempt{}, err
	}
	return Attempt{ID: attemptID, AccountID: work.AccountID, Email: account.Email, StartedAt: time.Unix(now, 0), Release: func() {}}, nil
}

func validatePlanWorkTx(ctx context.Context, tx *sql.Tx, work PlanConfirmationWork, starting bool) error {
	var state, batch string
	var source, attempt int64
	err := tx.QueryRowContext(ctx, `SELECT i.state,b.state,i.source_version,COALESCE(i.attempt_id,0) FROM plan_confirmation_items i JOIN plan_confirmation_batches b ON b.id=i.batch_id WHERE i.id=? AND i.account_id=? AND i.batch_id=?`, work.ID, work.AccountID, work.BatchID).Scan(&state, &batch, &source, &attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPlanConfirmationNotFound
	}
	if err != nil {
		return err
	}
	if state != PlanRunning || source != work.SourceVersion || attempt != work.AttemptID || (starting && batch != "active") {
		return ErrPlanConfirmationStale
	}
	return nil
}

func (s *Store) SettlePlanConfirmation(ctx context.Context, work PlanConfirmationWork, state, reason string, next *time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = validatePlanWorkTx(ctx, tx, work, false); err != nil {
		return err
	}
	if err = finishPlanItemTx(ctx, tx, work, state, "", reason, next); err != nil {
		return err
	}
	return tx.Commit()
}

func finishPlanItemTx(ctx context.Context, tx *sql.Tx, work PlanConfirmationWork, state, outcome, reason string, next *time.Time) error {
	return finishPlanItemCountedTx(ctx, tx, work, state, outcome, reason, next, true)
}

func finishPlanItemCountedTx(ctx context.Context, tx *sql.Tx, work PlanConfirmationWork, state, outcome, reason string, next *time.Time, countRetry bool) error {
	if !slices.Contains([]string{PlanRetryWait, PlanCompleted, PlanRequiresAction, PlanFailed, PlanCanceled, PlanSuperseded}, state) {
		return ErrPlanConfirmationInvalid
	}
	var batchState string
	var imageReview bool
	if err := tx.QueryRowContext(ctx, `SELECT state,request_key LIKE 'image-%' FROM plan_confirmation_batches WHERE id=?`, work.BatchID).Scan(&batchState, &imageReview); err != nil {
		return err
	}
	if imageReview && state == PlanRequiresAction {
		state, next = PlanFailed, nil
	}
	if batchState == "stopping" && state == PlanRetryWait {
		state, reason, next = PlanCanceled, "stopped", nil
	}
	now := time.Now().UnixMilli()
	var finished, retry any
	if state != PlanRetryWait {
		finished = now
	}
	if state == PlanRetryWait && next != nil {
		retry = next.UnixMilli()
	}
	_, err := tx.ExecContext(ctx, `UPDATE plan_confirmation_items SET state=?,outcome=?,reason_code=?,next_retry_at=?,finished_at=?,updated_at=?,retry_count=retry_count+? WHERE id=?`, state, nullString(outcome), nullString(reason), retry, finished, now, boolInt(countRetry && state == PlanRetryWait && reason != "account_busy" && reason != "auto_recovery_disabled" && reason != "inspection_confirmation_deferred"), work.ID)
	if err != nil {
		return err
	}
	return settlePlanConfirmationBatchTx(ctx, tx, work.BatchID)
}

func (s *Store) FinishPlanConfirmation(ctx context.Context, lease *AccountRecoveryLease, work PlanConfirmationWork, result *Result, failure *Failure, state, reason string, next *time.Time) error {
	lease.mu.Lock()
	defer lease.mu.Unlock()
	if lease.released || lease.store != s || lease.accountID != work.AccountID {
		return ErrAccountBusy
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = validatePlanWorkTx(ctx, tx, work, false); err != nil {
		return err
	}
	var current int64
	if err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM login_attempts WHERE account_id=? AND status='success'`, work.AccountID).Scan(&current); err != nil {
		return err
	}
	if current != work.SourceVersion {
		return ErrAccountRecoveryVersionChanged
	}
	if result != nil && (strings.TrimSpace(result.AccessToken) == "" || strings.TrimSpace(result.RefreshToken) == "") {
		return ErrOAuthCredentialsMissing
	}
	if err = s.finishAttemptTx(ctx, tx, work.AttemptID, result != nil, result, failure); err != nil {
		return err
	}
	outcome := ""
	if result != nil {
		state, outcome, reason, next = PlanCompleted, "plan_unconfirmed", "", nil
		if IsFreePlan(result.PlanType) {
			outcome = "free"
		} else if IsSub2PaidPlan(result.PlanType) {
			outcome = "paid"
		}
	} else {
		var status, policy string
		if err = tx.QueryRowContext(ctx, `SELECT status,sub2_policy FROM accounts WHERE id=?`, work.AccountID).Scan(&status, &policy); err != nil {
			return err
		}
		if (Account{Status: status, Sub2Policy: policy}).IsTerminalUnavailable() {
			state, reason, next = PlanFailed, "account_terminal", nil
		}
	}
	if outcome == "paid" {
		if err = resumeWorkspaceRecoveryTx(ctx, tx, work.ID, work.AccountID, work.AttemptID); err != nil {
			return err
		}
	}
	if err = finishPlanItemTx(ctx, tx, work, state, outcome, reason, next); err != nil {
		return err
	}
	return tx.Commit()
}

func cancelPlanConfirmationsTx(ctx context.Context, tx *sql.Tx, accountID, currentAttemptID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT batch_id FROM plan_confirmation_items WHERE account_id=? AND disposition='accepted' AND state IN ('queued','running','retry_wait') AND NOT EXISTS(SELECT 1 FROM login_attempts terminal WHERE terminal.id=? AND terminal.id=plan_confirmation_items.attempt_id AND terminal.plan_confirmation_item_id=plan_confirmation_items.id AND terminal.status='failed')`, accountID, currentAttemptID)
	if err != nil {
		return err
	}
	var batches []string
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		batches = append(batches, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `UPDATE plan_confirmation_items SET state='canceled',reason_code='account_terminal',next_retry_at=NULL,finished_at=?,updated_at=? WHERE account_id=? AND disposition='accepted' AND state IN ('queued','running','retry_wait') AND NOT EXISTS(SELECT 1 FROM login_attempts terminal WHERE terminal.id=? AND terminal.id=plan_confirmation_items.attempt_id AND terminal.plan_confirmation_item_id=plan_confirmation_items.id AND terminal.status='failed')`, now, now, accountID, currentAttemptID); err != nil {
		return err
	}
	for _, id := range batches {
		if err = settlePlanConfirmationBatchTx(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}

// RecoverPlanConfirmations runs after the general interrupted-attempt recovery.
// Successful attempts are settled before considering current account state.
func (s *Store) RecoverPlanConfirmations(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT i.id,i.account_id,i.batch_id,i.source_version,COALESCE(i.attempt_id,0),COALESCE(a.status,''),COALESCE(a.plan_type,''),COALESCE(a.error_code,''),COALESCE(a.retryable,0),i.next_retry_at,COALESCE(i.reason_code,''),EXISTS(SELECT 1 FROM login_attempts h WHERE h.plan_confirmation_item_id=i.id),CASE WHEN b.request_key LIKE 'inspection-%' THEN 'inspection' ELSE b.trigger END FROM plan_confirmation_items i JOIN plan_confirmation_batches b ON b.id=i.batch_id LEFT JOIN login_attempts a ON a.id=i.attempt_id AND a.account_id=i.account_id AND a.plan_confirmation_item_id=i.id WHERE i.disposition='accepted' AND i.state='running'`)
	if err != nil {
		return err
	}
	type pending struct {
		work               PlanConfirmationWork
		status, plan, code string
		itemReason         string
		hasHistory         bool
		retryable          bool
		nextRetryAt        sql.NullInt64
	}
	var list []pending
	for rows.Next() {
		var p pending
		if err = rows.Scan(&p.work.ID, &p.work.AccountID, &p.work.BatchID, &p.work.SourceVersion, &p.work.AttemptID, &p.status, &p.plan, &p.code, &p.retryable, &p.nextRetryAt, &p.itemReason, &p.hasHistory, &p.work.Trigger); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, p := range list {
		state, outcome, reason := PlanRetryWait, "", "interrupted"
		next := time.Now().UTC().Add(time.Minute)
		if p.status == "success" {
			state, reason, outcome = PlanCompleted, "", "plan_unconfirmed"
			if IsFreePlan(p.plan) {
				outcome = "free"
			} else if IsSub2PaidPlan(p.plan) {
				outcome = "paid"
			}
		} else {
			account, why, err := planConfirmationEligibilityTx(ctx, tx, p.work.AccountID)
			if err == nil && p.work.Trigger == "inspection" && why == "outside_scope" {
				why, err = inspectionPlanCredentialsReason(ctx, tx, p.work.AccountID)
			}
			if err != nil {
				return err
			}
			if why == "account_terminal" || why == "account_missing" {
				state, reason = PlanCanceled, why
			} else if account.CredentialVersion != p.work.SourceVersion {
				state, reason = PlanSuperseded, "version_changed"
			} else if why != "" {
				state, reason = PlanRequiresAction, why
			} else if p.status == "failed" {
				reason = p.code
				if reason == "" {
					reason = "login_failed"
				}
				if !p.retryable {
					state = PlanRequiresAction
				}
			} else if (p.work.AttemptID > 0 && p.status == "") || (p.work.Trigger == "inspection" && p.work.AttemptID == 0 && p.hasHistory) {
				state, reason = PlanRequiresAction, "attempt_unconfirmed"
			}
			if p.nextRetryAt.Valid {
				next = time.UnixMilli(p.nextRetryAt.Int64).UTC()
			}
		}
		countRetry := true
		if p.work.Trigger == "inspection" && state == PlanRetryWait {
			if p.work.AttemptID == 0 && !p.hasHistory {
				reason, countRetry = "inspection_confirmation_deferred", false
			} else if p.nextRetryAt.Valid && ((p.status == "failed" && p.retryable) || p.status == "interrupted") {
				// Claim retained this already-settled attempt; Begin would have
				// replaced it and cleared the retry timer atomically.
				reason, countRetry = p.itemReason, false
			}
		}
		if err = finishPlanItemCountedTx(ctx, tx, p.work, state, outcome, reason, &next, countRetry); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) EnqueueWorkspaceConfirmations(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT e.id,e.account_id FROM account_lifecycle_events e JOIN accounts a ON a.id=e.account_id WHERE e.source='workspace_issue' AND e.parent_event_id IS NULL AND e.source_credential_version IS NOT NULL AND e.workspace_id IS NOT NULL AND trim(e.workspace_id)<>'' AND e.source_credential_version=(SELECT COALESCE(MAX(id),0) FROM login_attempts WHERE account_id=e.account_id AND status='success') AND a.status NOT IN ('deleted','deactivated','deleted_or_deactivated','discarded') AND a.sub2_policy NOT IN ('official_unavailable','discarded') AND length(a.password_cipher)>0 AND NOT EXISTS(SELECT 1 FROM plan_confirmation_batches b WHERE b.request_key='workspace-'||e.id)
		AND NOT EXISTS(SELECT 1 FROM plan_confirmation_items i WHERE i.account_id=e.account_id AND i.disposition='accepted'
		    AND i.state IN ('queued','running','retry_wait') AND i.source_version<>e.source_credential_version)
		ORDER BY e.id LIMIT 100`)
	if err != nil {
		return err
	}
	type entry struct{ id, accountID int64 }
	var entries []entry
	for rows.Next() {
		var e entry
		if err = rows.Scan(&e.id, &e.accountID); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, _, err = s.createPlanConfirmation(ctx, fmt.Sprintf("workspace-%d", e.id), []int64{e.accountID}, e.id); err != nil && !errors.Is(err, errWorkspaceOwnerVersion) {
			return err
		}
	}
	return nil
}
