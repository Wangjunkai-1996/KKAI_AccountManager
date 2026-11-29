package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// A pause observation carries no write-back or scheduling-resume authority.
// The intent is persisted before a remote call, so a crash cannot blindly replay
// an ambiguous mutation against an operator's newer remote state.
type WorkspacePause struct {
	EventID       int64
	AccountID     int64
	SourceVersion int64
	Binding       Sub2Import
}

func (s *Store) PendingWorkspacePauses(ctx context.Context, destination string) ([]WorkspacePause, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.id,e.account_id,e.source_credential_version,e.binding_id,e.destination_key,e.remote_id,e.operation_id,e.binding_version
 FROM account_lifecycle_events e JOIN accounts a ON a.id=e.account_id
 WHERE e.source='workspace_issue' AND e.parent_event_id IS NULL AND e.source_recovery_task_id IS NULL
 AND e.destination_key=? AND e.binding_id IS NOT NULL AND e.remote_id IS NOT NULL AND e.operation_id IS NOT NULL
 AND a.status NOT IN ('deleted','deactivated','deleted_or_deactivated','discarded') AND a.sub2_policy NOT IN ('official_unavailable','discarded')
 AND NOT EXISTS(SELECT 1 FROM account_lifecycle_events p WHERE p.dedupe_key='workspace:pause:'||e.id)
 ORDER BY e.id LIMIT 20`, destination)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []WorkspacePause
	for rows.Next() {
		var p WorkspacePause
		if err = rows.Scan(&p.EventID, &p.AccountID, &p.SourceVersion, &p.Binding.ID, &p.Binding.DestinationKey, &p.Binding.Sub2AccountID, &p.Binding.OperationID, &p.Binding.CredentialVersion); err != nil {
			return nil, err
		}
		p.Binding.AccountID = p.AccountID
		pending = append(pending, p)
	}
	return pending, rows.Err()
}

func (s *Store) BeginWorkspacePause(ctx context.Context, p WorkspacePause) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var valid bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_lifecycle_events e JOIN accounts a ON a.id=e.account_id
 JOIN sub2_imports b ON b.id=e.binding_id AND b.account_id=a.id AND b.destination_key=e.destination_key AND b.sub2_account_id=e.remote_id AND b.operation_id=e.operation_id AND b.credential_version=e.binding_version
 WHERE e.id=? AND e.source='workspace_issue' AND e.parent_event_id IS NULL AND e.source_recovery_task_id IS NULL AND e.account_id=?
 AND e.source_credential_version=? AND e.source_credential_version=(SELECT COALESCE(MAX(id),0) FROM login_attempts WHERE account_id=a.id AND status='success')
 AND b.id=? AND b.destination_key=? AND b.operation_id=? AND b.credential_version=? AND b.sub2_account_id=? AND b.state='imported' AND b.create_acknowledged=1
 AND a.status NOT IN ('deleted','deactivated','deleted_or_deactivated','discarded') AND a.sub2_policy NOT IN ('official_unavailable','discarded'))`, p.EventID, p.AccountID, p.SourceVersion, p.Binding.ID, p.Binding.DestinationKey, p.Binding.OperationID, p.Binding.CredentialVersion, p.Binding.Sub2AccountID).Scan(&valid)
	if err != nil {
		return false, err
	}
	status, code := "pending", "pause_unconfirmed"
	if !valid {
		status, code = "requires_action", "version_changed"
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO account_lifecycle_events(account_id,email,source,status,code,dedupe_key,observed_at,parent_event_id,source_credential_version)
 SELECT e.account_id,e.email,'workspace_pause',?,?,?,?,e.id,e.source_credential_version FROM account_lifecycle_events e WHERE e.id=?
 ON CONFLICT(dedupe_key) DO NOTHING`, status, code, fmt.Sprintf("workspace:pause:%d", p.EventID), time.Now().Unix(), p.EventID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return valid && n == 1, tx.Commit()
}

func (s *Store) FinishWorkspacePause(ctx context.Context, eventID int64, code string) error {
	switch code {
	case "paused", "already_paused", "identity_changed", "version_changed", "pause_unconfirmed":
	default:
		return errors.New("invalid workspace pause result")
	}
	status := "requires_action"
	if code == "paused" || code == "already_paused" {
		status = "completed"
	}
	_, err := s.db.ExecContext(ctx, `UPDATE account_lifecycle_events SET status=?,code=? WHERE source='workspace_pause' AND parent_event_id=? AND status='pending'`, status, code, eventID)
	return err
}

// WorkspacePauseCurrent is a read-only fence used immediately before a remote
// mutation. The account lease prevents another AUTH login changing its version.
func (s *Store) WorkspacePauseCurrent(ctx context.Context, p WorkspacePause) (bool, error) {
	account, err := s.GetAccountByID(ctx, p.AccountID)
	if errors.Is(err, ErrAccountNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if account.IsTerminalUnavailable() || account.CredentialVersion != p.SourceVersion {
		return false, nil
	}
	binding, err := s.GetSub2Import(ctx, p.Binding.DestinationKey, p.AccountID)
	if errors.Is(err, ErrSub2ImportNotFound) || errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return binding.State == "imported" && binding.ID == p.Binding.ID && binding.Sub2AccountID == p.Binding.Sub2AccountID && binding.OperationID == p.Binding.OperationID && binding.CredentialVersion == p.Binding.CredentialVersion, nil
}
