package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

var ErrRecoveryBindingUnconfirmed = errors.New("original recovery binding cannot be proven")
var ErrRecoveryBindingChanged = errors.New("original recovery binding changed")

// Other coordinates (account, destination and remote ID) already live on the task.
type RecoveryBindingSnapshot struct {
	BindingID             int64   `json:"binding_id"`
	OperationID           string  `json:"operation_id"`
	BindingVersion        int64   `json:"binding_version"`
	LinkedRemoteOperation *string `json:"linked_remote_operation,omitempty"`
	RemoteOperation       *string `json:"remote_operation,omitempty"`
}

func recoveryBindingSnapshot(b Sub2Import) RecoveryBindingSnapshot {
	return RecoveryBindingSnapshot{BindingID: b.ID, OperationID: b.OperationID, BindingVersion: b.CredentialVersion, LinkedRemoteOperation: b.LinkedRemoteOperation}
}

func (snap RecoveryBindingSnapshot) matches(b Sub2Import) bool {
	if snap.BindingID != b.ID || snap.OperationID != b.OperationID || snap.BindingVersion != b.CredentialVersion {
		return false
	}
	return snap.LinkedRemoteOperation == nil && b.LinkedRemoteOperation == nil ||
		snap.LinkedRemoteOperation != nil && b.LinkedRemoteOperation != nil && *snap.LinkedRemoteOperation == *b.LinkedRemoteOperation
}

func freezeRecoveryBinding(ctx context.Context, tx *sql.Tx, account, remote int64, destination string, expected *Sub2Import) (*string, error) {
	b, err := scanSub2Import(tx.QueryRowContext(ctx, sub2ImportSelect+" WHERE i.destination_key=? AND i.account_id=? AND i.sub2_account_id=? AND i.state='imported' AND i.create_acknowledged=1", destination, account, remote))
	if expected == nil && errors.Is(err, ErrSub2ImportNotFound) {
		return nil, nil
	} // Legacy store callers may create local-only history.
	if errors.Is(err, ErrSub2ImportNotFound) {
		return nil, ErrRecoveryBindingChanged
	}
	if err != nil {
		return nil, err
	}
	if expected != nil {
		if expected.DestinationKey != destination || expected.AccountID != account || expected.Sub2AccountID != remote || !recoveryBindingSnapshot(*expected).matches(b) {
			return nil, ErrRecoveryBindingChanged
		}
	}
	snap := recoveryBindingSnapshot(b)
	if expected != nil {
		snap.RemoteOperation = expected.ObservedRemoteOperation
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return nil, err
	}
	v := string(raw)
	return &v, nil
}

type recoveryBindingReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// A legacy task adopts the current binding once. Subsequent checks compare
// the persisted snapshot; historical parent/delivery evidence is unnecessary.
func proveRecoveryBinding(ctx context.Context, db recoveryBindingReader, t AccountRecoveryTask, b Sub2Import) error {
	if t.AccountID != b.AccountID || t.Sub2AccountID != b.Sub2AccountID || t.DestinationKey != b.DestinationKey || b.State != "imported" || !b.CreateAcknowledged {
		return ErrRecoveryBindingChanged
	}
	if t.BindingSnapshot != nil && !t.BindingSnapshot.matches(b) {
		return ErrRecoveryBindingChanged
	}
	return nil
}

// ValidateRecoveryBinding freezes the currently verified target in the same
// transaction that rechecks task identity, lifecycle and credential version.
func (s *Store) ValidateRecoveryBinding(ctx context.Context, task AccountRecoveryTask, seen Sub2Import, observedOperation ...string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	b, err := scanSub2Import(tx.QueryRowContext(ctx, sub2ImportSelect+" WHERE i.id=?", seen.ID))
	if errors.Is(err, ErrSub2ImportNotFound) {
		return ErrRecoveryBindingChanged
	}
	if err != nil {
		return err
	}
	if !recoveryBindingSnapshot(seen).matches(b) || b.Sub2AccountID != seen.Sub2AccountID || b.DestinationKey != seen.DestinationKey || b.AccountID != seen.AccountID {
		return ErrRecoveryBindingChanged
	}
	current, err := scanAccountRecoveryTask(tx.QueryRowContext(ctx, accountRecoverySelect+" WHERE t.id=?", task.ID))
	if err != nil {
		return err
	}
	if current.AccountID != task.AccountID || (task.DestinationKey != "" && current.DestinationKey != task.DestinationKey) || current.Sub2AccountID != task.Sub2AccountID || current.State == RecoveryCanceled || (current.State == RecoveryCompleted && task.State != RecoveryCompleted) || current.SourceCredentialAttemptID != task.SourceCredentialAttemptID || current.ResultCredentialAttemptID != task.ResultCredentialAttemptID {
		return ErrRecoveryBindingChanged
	}
	if current.DestinationKey == "" {
		var destinations int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(DISTINCT destination_key) FROM sub2_imports WHERE account_id=? AND sub2_account_id=? AND state='imported'", current.AccountID, current.Sub2AccountID).Scan(&destinations); err != nil {
			return err
		}
		if destinations != 1 {
			return ErrRecoveryBindingChanged
		}
		if _, err = tx.ExecContext(ctx, "UPDATE account_recovery_tasks SET destination_key=? WHERE id=? AND destination_key=''", b.DestinationKey, current.ID); err != nil {
			return err
		}
		current.DestinationKey = b.DestinationKey
	}
	var latest int64
	if err = tx.QueryRowContext(ctx, "SELECT MAX(id) FROM account_recovery_tasks WHERE account_id=? AND destination_key=?", task.AccountID, current.DestinationKey).Scan(&latest); err != nil {
		return err
	}
	if latest != task.ID {
		return ErrRecoveryBindingChanged
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sub2_imports WHERE destination_key=? AND sub2_account_id=? AND state='imported'", b.DestinationKey, b.Sub2AccountID).Scan(&count); err != nil {
		return err
	}
	if count != 1 {
		return ErrRecoveryBindingChanged
	}
	if err = proveRecoveryBinding(ctx, tx, current, b); err != nil {
		return err
	}
	if err = ensureSub2EligibleTx(ctx, tx, task.AccountID); err != nil {
		return err
	}
	if err = validateRecoveryVersionTx(ctx, tx, task.ID, task.AccountID); err != nil {
		return err
	}
	changed := current.BindingSnapshot == nil
	if changed {
		snap := recoveryBindingSnapshot(b)
		current.BindingSnapshot = &snap
	}
	if len(observedOperation) > 0 {
		if current.BindingSnapshot.RemoteOperation == nil {
			current.BindingSnapshot.RemoteOperation = &observedOperation[0]
			changed = true
		} else if *current.BindingSnapshot.RemoteOperation != observedOperation[0] {
			return ErrRecoveryBindingChanged
		}
	}
	if changed {
		raw, err := json.Marshal(current.BindingSnapshot)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE account_recovery_tasks SET binding_snapshot=? WHERE id=?", string(raw), task.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// StartRecoveryApply consumes the first write for this task and credential.
// Losing the acknowledgement can then only lead to a read-only reconciliation.
func (s *Store) StartRecoveryApply(ctx context.Context, task AccountRecoveryTask, seen Sub2Import) (bool, error) {
	if task.ResultCredentialAttemptID <= 0 {
		return false, ErrAccountRecoveryVersionChanged
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	current, err := scanSub2Import(tx.QueryRowContext(ctx, sub2ImportSelect+" WHERE i.id=?", seen.ID))
	if errors.Is(err, ErrSub2ImportNotFound) {
		return false, ErrRecoveryBindingChanged
	}
	if err != nil {
		return false, err
	}
	persisted, err := scanAccountRecoveryTask(tx.QueryRowContext(ctx, accountRecoverySelect+" WHERE t.id=?", task.ID))
	if err != nil {
		return false, err
	}
	if persisted.AccountID != task.AccountID || persisted.SourceCredentialAttemptID != task.SourceCredentialAttemptID || persisted.ResultCredentialAttemptID != task.ResultCredentialAttemptID || !recoveryBindingSnapshot(seen).matches(current) || persisted.BindingSnapshot == nil {
		return false, ErrRecoveryBindingChanged
	}
	if err := ensureSub2EligibleTx(ctx, tx, task.AccountID); err != nil {
		return false, err
	}
	if err := validateRecoveryVersionTx(ctx, tx, task.ID, task.AccountID); err != nil {
		return false, err
	}
	if err := proveRecoveryBinding(ctx, tx, persisted, current); err != nil {
		return false, err
	}
	var count int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sub2_imports WHERE destination_key=? AND sub2_account_id=? AND state='imported'", current.DestinationKey, current.Sub2AccountID).Scan(&count); err != nil {
		return false, err
	}
	if count != 1 {
		return false, ErrRecoveryBindingChanged
	}
	res, err := tx.ExecContext(ctx, `UPDATE account_recovery_tasks SET apply_dispatched_version=? WHERE id=? AND state='applying_credentials' AND result_credential_attempt_id=? AND COALESCE(apply_dispatched_version,0)<>? AND result_credential_attempt_id=(SELECT MAX(id) FROM login_attempts WHERE account_id=account_recovery_tasks.account_id AND status='success')`, task.ResultCredentialAttemptID, task.ID, task.ResultCredentialAttemptID, task.ResultCredentialAttemptID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	return true, tx.Commit()
}

// PinDeliveryImportOperation records the selected local import before its
// first remote dispatch. Later polls must reconcile that exact operation.
func (s *Store) PinDeliveryImportOperation(ctx context.Context, d AccountDelivery, b Sub2Import) error {
	updated, err := s.db.ExecContext(ctx, `UPDATE account_deliveries SET import_operation_id=? WHERE id=? AND account_id=? AND destination_key=? AND credential_version=? AND allow_create=1 AND original_binding_id=0 AND state='checking' AND recovery_task_id=0 AND import_operation_id='' AND EXISTS (
       SELECT 1 FROM sub2_imports i WHERE i.id=? AND i.destination_key=account_deliveries.destination_key AND i.account_id=account_deliveries.account_id AND i.operation_id=? AND i.credential_version=account_deliveries.credential_version AND i.state IN ('imported','queued','failed','sending','unknown')
    )`, b.OperationID, d.ID, d.AccountID, d.DestinationKey, d.CredentialVersion, b.ID, b.OperationID)
	if err != nil {
		return err
	}
	n, err := updated.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrRecoveryBindingChanged
	}
	return nil
}
