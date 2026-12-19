package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type CredentialPatch struct {
	Password, TOTPSecret, Proxy, EmailCodeURL *string
	ContinuationTarget                        string
	ExpectedImageOperationID                  string
	ExpectedImageRevision                     *int64
}

type CredentialRepair struct {
	ContinuationTarget string     `json:"continuation_target"`
	ImageTaskID        int64      `json:"-"`
	AccountID          int64      `json:"account_id"`
	Revision           int64      `json:"-"`
	SourceVersion      int64      `json:"-"`
	AttemptID          int64      `json:"-"`
	RecoveryTaskID     int64      `json:"-"`
	State              string     `json:"state"`
	RetryCount         int        `json:"retry_count"`
	NextRetryAt        *time.Time `json:"next_retry_at,omitempty"`
	LastError          string     `json:"last_error,omitempty"`
	ManualAction       string     `json:"manual_action,omitempty"`
	RequiresAction     bool       `json:"requires_action"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

func (s *Store) migrateCredentialRepairs() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS account_credential_repairs (
 account_id INTEGER PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
 revision INTEGER NOT NULL DEFAULT 1,
 source_version INTEGER NOT NULL DEFAULT 0,
 attempt_id INTEGER NOT NULL DEFAULT 0,
 recovery_task_id INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL,
 retry_count INTEGER NOT NULL DEFAULT 0,
 next_retry_at INTEGER,
 last_error TEXT NOT NULL DEFAULT '',
 manual_action TEXT NOT NULL DEFAULT '',
 updated_at INTEGER NOT NULL
);`)
	if err != nil {
		return err
	}
	var hasTaskID bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('account_credential_repairs') WHERE name='recovery_task_id')`).Scan(&hasTaskID); err != nil {
		return err
	}
	if !hasTaskID {
		_, err = s.db.Exec(`ALTER TABLE account_credential_repairs ADD COLUMN recovery_task_id INTEGER NOT NULL DEFAULT 0`)
	}
	return err
}

func migrateCredentialRepairImageTx(tx *sql.Tx) error {
	for _, column := range []struct{ name, definition string }{
		{"continuation_target", "TEXT NOT NULL DEFAULT 'sub2' CHECK(continuation_target IN ('none','sub2','image'))"},
		{"image_task_id", "INTEGER REFERENCES image_tasks(id)"},
	} {
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM pragma_table_info('account_credential_repairs') WHERE name=?)`, column.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec(`ALTER TABLE account_credential_repairs ADD COLUMN ` + column.name + ` ` + column.definition); err != nil {
				return err
			}
			if column.name == "continuation_target" {
				if _, err := tx.Exec(`UPDATE account_credential_repairs SET continuation_target='none' WHERE state='canceled'`); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

const credentialRepairSelect = `SELECT account_id,revision,source_version,attempt_id,recovery_task_id,continuation_target,COALESCE(image_task_id,0),state,retry_count,next_retry_at,last_error,manual_action,updated_at FROM account_credential_repairs`

func scanCredentialRepair(row scanner) (CredentialRepair, error) {
	var repair CredentialRepair
	var due sql.NullInt64
	var updated int64
	err := row.Scan(&repair.AccountID, &repair.Revision, &repair.SourceVersion, &repair.AttemptID, &repair.RecoveryTaskID, &repair.ContinuationTarget, &repair.ImageTaskID, &repair.State, &repair.RetryCount, &due, &repair.LastError, &repair.ManualAction, &updated)
	if err != nil {
		return repair, err
	}
	if due.Valid {
		at := time.UnixMilli(due.Int64)
		repair.NextRetryAt = &at
	}
	repair.RequiresAction, repair.UpdatedAt = repair.State == "requires_action", time.UnixMilli(updated)
	return repair, nil
}

// PatchAccountCredentials commits encrypted edits and the durable continuation
// together. It never changes identity or stored OAuth credentials.
func (s *Store) PatchAccountCredentials(ctx context.Context, id int64, patch CredentialPatch, autoContinue bool) (CredentialRepair, error) {
	if patch.Password == nil && patch.TOTPSecret == nil && patch.Proxy == nil && patch.EmailCodeURL == nil || patch.Password != nil && *patch.Password == "" {
		return CredentialRepair{}, errors.New("credential changes are required")
	}
	lease, err := s.AcquireAccountRecovery(ctx, id)
	if err != nil {
		return CredentialRepair{}, err
	}
	defer lease.Release()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CredentialRepair{}, err
	}
	defer tx.Rollback()
	account, err := scanAccount(tx.QueryRowContext(ctx, accountSelect+` WHERE id=?`, id))
	if err != nil {
		return CredentialRepair{}, err
	}
	if err := account.terminalError(); err != nil {
		return CredentialRepair{}, err
	}
	target := patch.ContinuationTarget
	if target == "" {
		target = "none"
		if autoContinue {
			target = "sub2"
		}
	}
	if target == "sub2" && account.IsFreeLocal() {
		target = "none"
	}
	if target != "sub2" && target != "image" && target != "none" {
		return CredentialRepair{}, ErrImageInvalid
	}
	if target != "image" && (patch.ExpectedImageOperationID != "" || patch.ExpectedImageRevision != nil) {
		return CredentialRepair{}, ErrImageInvalid
	}
	var binding imageBinding
	var imageVersion int64
	if target == "image" {
		if patch.ExpectedImageOperationID == "" || patch.ExpectedImageRevision == nil || *patch.ExpectedImageRevision < 0 {
			return CredentialRepair{}, ErrImageInvalid
		}
		cfg, err := s.imageSettings(ctx, tx)
		if err != nil {
			return CredentialRepair{}, err
		}
		if !cfg.Configured {
			return CredentialRepair{}, ErrImageUnconfigured
		}
		if cfg.InventoryEpochPending || imagePausedReason(cfg) != "" {
			return CredentialRepair{}, ErrImagePaused
		}
		binding, err = imageBindingFor(ctx, tx, cfg, id)
		if err != nil {
			return CredentialRepair{}, err
		}
		if binding.ID == 0 || binding.ControlRevision != *patch.ExpectedImageRevision {
			return CredentialRepair{}, ErrImageStale
		}
		current, err := currentImageLoginOperation(ctx, tx, binding)
		if err != nil {
			return CredentialRepair{}, err
		}
		if current.OperationID != patch.ExpectedImageOperationID {
			return CredentialRepair{}, ErrImageStale
		}
		if _, blocked := current.stopStatus(); blocked {
			return CredentialRepair{}, ErrImageConflict
		}
		if binding.Permanent || binding.TerminalBlocked || binding.DesiredState != "active" {
			return CredentialRepair{}, ErrImageConflict
		}
		source, err := imageSourceFor(ctx, tx, id)
		if err != nil {
			return CredentialRepair{}, err
		}
		if binding.EnrollmentSource != ImageSourceDirect && source.Plan != "free" {
			return CredentialRepair{}, ErrImageConflict
		}
		imageVersion = source.Version
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_recovery_tasks WHERE account_id=? AND state IN ('queued','validating','disabling_schedule','logging_in','login_succeeded','identity_verified','refreshing_credentials','applying_credentials','credentials_applied','enabling_schedule'))`, id).Scan(&active); err != nil {
		return CredentialRepair{}, err
	}
	if active {
		return CredentialRepair{}, ErrAccountBusy
	}
	var stored [4][]byte
	if err := tx.QueryRowContext(ctx, `SELECT password_cipher,totp_cipher,proxy_cipher,email_code_url_cipher FROM accounts WHERE id=?`, id).Scan(&stored[0], &stored[1], &stored[2], &stored[3]); err != nil {
		return CredentialRepair{}, err
	}
	var changed bool
	for i, raw := range []*string{patch.Password, patch.TOTPSecret, patch.Proxy, patch.EmailCodeURL} {
		if raw == nil {
			continue
		}
		old, err := s.open(stored[i])
		if err != nil {
			return CredentialRepair{}, err
		}
		if old == *raw {
			continue
		}
		stored[i], err = s.seal(*raw)
		if err != nil {
			return CredentialRepair{}, err
		}
		changed = true
	}
	now := time.Now()
	if changed {
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET login_credentials_revision=login_credentials_revision+1,password_cipher=COALESCE(?,X''),totp_cipher=?,proxy_cipher=?,email_code_url_cipher=?,updated_at=? WHERE id=?`, stored[0], stored[1], stored[2], stored[3], now.Unix(), id); err != nil {
			return CredentialRepair{}, err
		}
		if err := invalidateImageCredentialsTx(ctx, tx, id); err != nil {
			return CredentialRepair{}, err
		}
	}
	state := "queued"
	var imageTaskID any
	if target == "none" {
		state = "canceled"
	}
	if target == "image" {
		if len(stored[0]) == 0 {
			return CredentialRepair{}, ErrImageConflict
		}
		taskID, _, err := enqueueImageTaskTx(ctx, tx, binding, imageIntent{Desired: "active", Reason: "reauthorize", Version: imageVersion})
		if err != nil {
			return CredentialRepair{}, err
		}
		imageTaskID, state = taskID, "image_queued"
	}
	var due any
	if target == "sub2" {
		due = now.UnixMilli()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO account_credential_repairs(account_id,source_version,state,next_retry_at,updated_at,continuation_target,image_task_id) VALUES(?,COALESCE((SELECT MAX(id) FROM login_attempts WHERE account_id=? AND status='success'),0),?,?,?,?,?) ON CONFLICT(account_id) DO UPDATE SET revision=account_credential_repairs.revision+1,source_version=excluded.source_version,attempt_id=0,recovery_task_id=0,continuation_target=excluded.continuation_target,image_task_id=excluded.image_task_id,state=excluded.state,retry_count=0,next_retry_at=excluded.next_retry_at,last_error='',manual_action='',updated_at=excluded.updated_at`, id, id, state, due, now.UnixMilli(), target, imageTaskID); err != nil {
		return CredentialRepair{}, err
	}
	if err := tx.Commit(); err != nil {
		return CredentialRepair{}, err
	}
	return s.GetCredentialRepair(ctx, id)
}

func (s *Store) GetCredentialRepair(ctx context.Context, accountID int64) (CredentialRepair, error) {
	return scanCredentialRepair(s.db.QueryRowContext(ctx, credentialRepairSelect+` WHERE account_id=?`, accountID))
}

func (s *Store) ListCredentialRepairs(ctx context.Context) (map[int64]CredentialRepair, error) {
	rows, err := s.db.QueryContext(ctx, credentialRepairSelect)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := make(map[int64]CredentialRepair)
	for rows.Next() {
		repair, err := scanCredentialRepair(rows)
		if err != nil {
			return nil, err
		}
		all[repair.AccountID] = repair
	}
	return all, rows.Err()
}

func (s *Store) ClaimCredentialRepair(ctx context.Context, now time.Time) (*CredentialRepair, error) {
	tx, err := s.beginQueueTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	repair, err := scanCredentialRepair(tx.QueryRowContext(ctx, credentialRepairSelect+` WHERE continuation_target='sub2' AND state IN ('queued','retry_wait') AND next_retry_at<=? ORDER BY next_retry_at,account_id LIMIT 1`, now.UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE account_credential_repairs SET state='checking',updated_at=? WHERE account_id=? AND revision=? AND continuation_target='sub2'`, now.UnixMilli(), repair.AccountID, repair.Revision); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	repair.State, repair.UpdatedAt = "checking", now
	return &repair, nil
}

func (s *Store) SetCredentialRepairAttempt(ctx context.Context, repair CredentialRepair, attemptID int64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE account_credential_repairs SET attempt_id=?,updated_at=? WHERE account_id=? AND revision=? AND continuation_target='sub2' AND state='checking' AND EXISTS(SELECT 1 FROM login_attempts WHERE id=? AND account_id=?)`, attemptID, time.Now().UnixMilli(), repair.AccountID, repair.Revision, attemptID, repair.AccountID)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		return ErrAccountBusy
	}
	return nil
}

func (s *Store) FinishCredentialRepair(ctx context.Context, repair CredentialRepair, state, message string, next *time.Time) error {
	switch state {
	case "completed", "canceled", "retry_wait", "requires_action":
	default:
		return errors.New("invalid credential repair state")
	}
	var due any
	if state == "retry_wait" {
		if next == nil {
			return errors.New("repair retry requires a deadline")
		}
		due = next.UnixMilli()
	}
	manual := ""
	if state == "requires_action" {
		manual = message
	}
	_, err := s.db.ExecContext(ctx, `UPDATE account_credential_repairs SET state=?,next_retry_at=?,last_error=?,manual_action=?,retry_count=retry_count+?,updated_at=? WHERE account_id=? AND revision=? AND continuation_target='sub2' AND state='checking'`, state, due, message, manual, boolInt(state == "retry_wait"), time.Now().UnixMilli(), repair.AccountID, repair.Revision)
	return err
}

// RetryAccountRecoveryForCredentialRepair binds one saved edit to its recovery
// handoff. The next real login consumes it; a restart cannot requeue the edit
// independently of the recovery task and its retry deadline.
func (s *Store) RetryAccountRecoveryForCredentialRepair(ctx context.Context, repair CredentialRepair, taskID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := scanCredentialRepair(tx.QueryRowContext(ctx, credentialRepairSelect+` WHERE account_id=?`, repair.AccountID))
	if err != nil {
		return err
	}
	if current.Revision != repair.Revision || current.State != "checking" || current.ContinuationTarget != "sub2" {
		return ErrAccountBusy
	}
	task, err := retryAccountRecoveryTaskTx(ctx, tx, taskID, true)
	if err != nil {
		return err
	}
	if task.AccountID != repair.AccountID {
		return ErrAccountNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE account_credential_repairs SET state='recovery_queued',recovery_task_id=?,attempt_id=0,next_retry_at=NULL,manual_action='',last_error='新资料已保存，等待恢复任务继续登录',updated_at=? WHERE account_id=? AND revision=?`, task.ID, time.Now().UnixMilli(), repair.AccountID, repair.Revision); err != nil {
		return err
	}
	return tx.Commit()
}

// CredentialRepairAuthorizesRecovery permits only the exact handoff task to
// try saved edits once. Beginning any new login consumes this authorization.
func (s *Store) CredentialRepairAuthorizesRecovery(ctx context.Context, accountID, taskID int64) (bool, error) {
	var allowed bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_credential_repairs r JOIN account_recovery_tasks t ON t.id=r.recovery_task_id AND t.account_id=r.account_id WHERE r.continuation_target='sub2' AND r.account_id=? AND t.id=? AND r.state='recovery_queued' AND r.attempt_id=0 AND r.source_version=t.source_credential_attempt_id AND r.source_version=COALESCE((SELECT MAX(id) FROM login_attempts WHERE account_id=r.account_id AND status='success'),0) AND t.result_credential_attempt_id=0 AND t.retry_action='relogin' AND t.state NOT IN ('completed','canceled') AND t.manual_action='')`, accountID, taskID).Scan(&allowed)
	return allowed, err
}

func consumeCredentialRepairRecoveryTx(ctx context.Context, tx *sql.Tx, accountID, attemptID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE account_credential_repairs SET state='completed',attempt_id=?,next_retry_at=NULL,last_error='新资料已用于本次登录，后续进度请查看恢复任务',manual_action='',updated_at=? WHERE account_id=? AND continuation_target='sub2' AND state='recovery_queued'`, attemptID, time.Now().UnixMilli(), accountID)
	return err
}

func finishCredentialRepairRecoveryTx(ctx context.Context, tx *sql.Tx, taskID int64, state, message string) error {
	manual := ""
	if state == "requires_action" {
		manual = message
	}
	_, err := tx.ExecContext(ctx, `UPDATE account_credential_repairs SET state=?,next_retry_at=NULL,last_error=?,manual_action=?,updated_at=? WHERE recovery_task_id=? AND continuation_target='sub2' AND state='recovery_queued'`, state, message, manual, time.Now().UnixMilli(), taskID)
	return err
}

func stopImageRepairTx(ctx context.Context, tx *sql.Tx, taskID, now int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE account_credential_repairs SET state='canceled',manual_action='',
 next_retry_at=NULL,last_error='本次生图任务已自动结束',updated_at=?
 WHERE image_task_id=? AND continuation_target='image' AND state IN ('image_queued','image_waiting_receipt','requires_action')
 AND account_id=(SELECT b.auth_account_id FROM image_tasks t JOIN image_bindings b ON b.id=t.binding_id WHERE t.id=image_task_id)`, now, taskID)
	return err
}

// ReconcileImageCredentialRepairs projects only the exact task chosen by a saved
// edit. It never claims Sub2 work or turns a later edit into another login.
func (s *Store) ReconcileImageCredentialRepairs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `WITH projection AS (
 SELECT r.account_id,r.revision,r.image_task_id,r.state AS old_state,
 CASE
  WHEN json_extract(t.result_json,'$.outcome')='installed' THEN 'completed'
  WHEN t.phase='login' AND t.sent=0 AND t.state='review_required' AND
   CASE WHEN json_valid(t.login_progress_json) THEN json_type(t.login_progress_json,'$.stopped')='true'
   AND json_extract(t.login_progress_json,'$.source_version')=t.source_auth_version
   AND json_extract(t.login_progress_json,'$.input_revision')=t.input_credential_revision END THEN 'stopped'
  WHEN t.phase='login' AND t.state='review_required' AND t.enrollment_source='auth_free'
   AND t.last_reason='account_unavailable' AND b.managed_revision=t.managed_revision
   AND (b.review_streak=0 OR EXISTS (SELECT 1 FROM image_tasks review
    WHERE review.binding_id=t.binding_id AND review.managed_revision=t.managed_revision
    AND review.phase='review' AND review.state IN ('queued','running','retry_wait')
    AND json_extract(review.result_json,'$.login_task_id')=t.id
    AND json_extract(review.result_json,'$.login_operation_id')=t.operation_id)) THEN r.state
  WHEN t.phase='login' AND t.state='review_required' AND b.managed_revision>t.managed_revision THEN 'canceled'
  WHEN t.state IN ('review_required','failed') THEN 'requires_action'
  WHEN t.state IN ('canceled','superseded_pending','superseded') THEN 'canceled'
  WHEN t.phase<>'login' THEN 'image_waiting_receipt'
  ELSE 'image_queued' END AS new_state
 FROM account_credential_repairs r JOIN image_tasks t ON t.id=r.image_task_id
 JOIN image_bindings b ON b.id=t.binding_id AND b.auth_account_id=r.account_id
 WHERE r.continuation_target='image' AND r.state IN ('image_queued','image_waiting_receipt')
), changes AS (
 SELECT * FROM projection WHERE new_state<>old_state ORDER BY account_id LIMIT 100
)
 UPDATE account_credential_repairs AS r SET state=CASE WHEN c.new_state='stopped' THEN 'canceled' ELSE c.new_state END,next_retry_at=NULL,updated_at=?,
 manual_action=CASE WHEN c.new_state='requires_action' THEN '生图登录需要处理，请查看生图供应' ELSE '' END,
 last_error=CASE c.new_state
  WHEN 'completed' THEN '新资料已通过生图端验收'
  WHEN 'requires_action' THEN '生图登录需要处理，请查看生图供应'
  WHEN 'stopped' THEN '本次生图任务已自动结束'
  WHEN 'canceled' THEN '本次资料续跑已被后续操作替代'
  ELSE '' END
 FROM changes c WHERE r.account_id=c.account_id AND r.revision=c.revision AND r.image_task_id=c.image_task_id
 AND r.continuation_target='image' AND r.state=c.old_state`, time.Now().UnixMilli())
	return err
}
