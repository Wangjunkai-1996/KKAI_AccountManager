package store

import "context"

// Claim the existing bound handoff once. A timeout or crash after this point
// must not replay a refresh token that the slot may already have rotated.
func (s *Store) StartVM2Delivery(ctx context.Context, d AccountDelivery) error {
	result, err := s.db.ExecContext(ctx, `UPDATE account_deliveries SET bound_handoff_state='apply_started'
 WHERE id=? AND account_id=? AND destination_key=? AND credential_version=? AND intent_revision=?
 AND original_binding_id=? AND original_remote_id=? AND import_operation_id=?
 AND state='checking' AND bound_handoff_state='ready' AND recovery_task_id=0
 AND original_binding_id>0 AND allow_create=0 AND reconcile_only=0
 AND NOT EXISTS(SELECT 1 FROM account_deliveries newer WHERE newer.account_id=account_deliveries.account_id
 AND newer.destination_key=account_deliveries.destination_key AND newer.id>account_deliveries.id)`,
		d.ID, d.AccountID, d.DestinationKey, d.CredentialVersion, d.IntentRevision, d.OriginalBindingID, d.OriginalRemoteID, d.ImportOperationID)
	return expectDeliveryUpdate(result, err)
}
