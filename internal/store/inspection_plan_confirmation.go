package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Use the existing local OAuth confirmation queue. The key freezes the finding
// and source version, so polling or a restart cannot reset the retry budget.
func (s *Store) CreateInspectionPlanConfirmation(ctx context.Context, f InspectionFinding) (PlanConfirmationBatch, error) {
	key := fmt.Sprintf("inspection-%d-%d", f.ID, f.SourceVersion)
	batch, _, err := s.createPlanConfirmationSource(ctx, key, []int64{f.AccountID}, 0, &f)
	return batch, err
}

func (s *Store) InspectionPlanConfirmationItem(ctx context.Context, f InspectionFinding) (*PlanConfirmationItem, error) {
	var item PlanConfirmationItem
	var next sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(o.id,i.id), COALESCE(o.state,i.state),
 CASE WHEN o.id IS NULL THEN i.reason_code ELSE o.reason_code END,
 CASE WHEN o.id IS NULL THEN i.next_retry_at ELSE o.next_retry_at END
 FROM plan_confirmation_batches b JOIN plan_confirmation_items i ON i.batch_id=b.id
 LEFT JOIN plan_confirmation_items o ON o.id=i.owner_item_id
 WHERE b.request_key=? AND i.account_id=?`, fmt.Sprintf("inspection-%d-%d", f.ID, f.SourceVersion), f.AccountID).Scan(&item.ID, &item.State, &item.ReasonCode, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if next.Valid {
		at := time.UnixMilli(next.Int64).UTC()
		item.NextRetryAt = &at
	}
	return &item, nil
}

const inspectionPlanSource = `SELECT 1 FROM sub2_inspection_findings f
 JOIN sub2_imports binding ON binding.id=f.binding_id AND binding.account_id=f.account_id
 AND binding.destination_key=f.destination AND binding.sub2_account_id=f.remote_id
 AND binding.operation_id=f.operation AND binding.credential_version=f.binding_version
 AND binding.linked_remote_operation IS f.linked_marker AND binding.state='imported' AND binding.create_acknowledged=1
 WHERE b.request_key=printf('inspection-%d-%d',f.id,f.source_version) AND f.account_id=i.account_id
 AND f.source_version=i.source_version AND f.current=1 AND f.category='plus'
 AND f.source_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=f.account_id AND status='success')`

const inspectionPlanIdentityCurrent = `EXISTS(` + inspectionPlanSource + `)`
const inspectionPlanCurrent = `EXISTS(` + inspectionPlanSource + `
 AND NOT EXISTS(SELECT 1 FROM recovery_settings WHERE id=1 AND enabled=0)
 AND EXISTS(SELECT 1 FROM sub2_inspection_scope scope WHERE scope.destination=f.destination AND scope.mode='auto')
 AND NOT ` + inspectionUnresolvedWrite + `)`

func validateInspectionPlanSource(ctx context.Context, tx *sql.Tx, f InspectionFinding) error {
	if f.Binding == nil || f.Category != "plus" || f.SourceVersion <= 0 {
		return ErrInspectionStale
	}
	var allowed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sub2_inspection_findings current
 JOIN sub2_imports binding ON binding.id=current.binding_id AND binding.state='imported'
 AND binding.operation_id=current.operation AND binding.destination_key=current.destination
 AND binding.sub2_account_id=current.remote_id AND binding.account_id=current.account_id
 AND binding.credential_version=current.binding_version AND binding.linked_remote_operation IS current.linked_marker
 WHERE current.id=? AND current.generation=? AND current.claim_version=? AND current.task_state='running'
 AND current.current=1 AND current.category='plus' AND current.source_version=? AND current.account_id=?
 AND current.binding_id=? AND current.operation=? AND current.target_workspace=?
 AND current.source_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=current.account_id AND status='success')
 AND NOT EXISTS(SELECT 1 FROM recovery_settings WHERE id=1 AND enabled=0)
 AND EXISTS(SELECT 1 FROM sub2_inspection_scope scope WHERE scope.destination=current.destination AND scope.mode='auto')
 AND NOT EXISTS(SELECT 1 FROM sub2_inspection_findings prior WHERE prior.destination=current.destination
 AND prior.remote_id=current.remote_id AND prior.operation_state IN ('dispatched','unknown')))`,
		f.ID, f.Generation, f.ClaimVersion, f.SourceVersion, f.AccountID, f.Binding.ID, f.Binding.OperationID, f.TargetWorkspace).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrInspectionStale
	}
	return nil
}

func inspectionPlanCredentialsReason(ctx context.Context, tx *sql.Tx, id int64) (string, error) {
	var hasCredentials bool
	err := tx.QueryRowContext(ctx, `SELECT length(password_cipher)>0 FROM accounts WHERE id=?`, id).Scan(&hasCredentials)
	if !hasCredentials {
		return "credentials_missing", err
	}
	return "", err
}
