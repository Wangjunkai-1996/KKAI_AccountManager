package store

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// DeliveryExpectation identifies the visible delivery and the latest successful
// credential at the time a user requested a first import.
type DeliveryExpectation struct {
	ID                int64
	CredentialVersion int64
	IntentRevision    int64
}

// SameIntent verifies that a previously observed task still names the same authorized operation.
func (d AccountDelivery) SameIntent(other AccountDelivery) bool {
	return d.ID == other.ID && d.AccountID == other.AccountID && d.DestinationKey == other.DestinationKey &&
		d.CredentialVersion == other.CredentialVersion && d.IntentRevision == other.IntentRevision &&
		d.ImportOperationID == other.ImportOperationID && d.AllowCreate == other.AllowCreate && d.ReconcileOnly == other.ReconcileOnly &&
		d.OriginalBindingID == other.OriginalBindingID && d.OriginalRemoteID == other.OriginalRemoteID && d.OriginalBindingVersion == other.OriginalBindingVersion
}

func sameDeliveryOptions(a, b DeliveryOptions) bool {
	return a.FingerprintMode == b.FingerprintMode && a.Merchant == b.Merchant && a.Deadline == b.Deadline &&
		a.Priority == b.Priority && a.Concurrency == b.Concurrency && slices.Equal(a.GroupIDs, b.GroupIDs) &&
		slices.Equal(a.EgressRouteIDs, b.EgressRouteIDs)
}

func latestAccountDelivery(ctx context.Context, q sub2Queryer, accountID int64, destination string) (AccountDelivery, error) {
	return scanAccountDelivery(q.QueryRowContext(ctx, accountDeliverySelect+` WHERE account_id=? AND destination_key=? ORDER BY id DESC LIMIT 1`, accountID, destination))
}

func (s *Store) ClaimAccountDelivery(ctx context.Context, task AccountDelivery) error {
	now := time.Now().UnixMilli()
	result, err := s.db.ExecContext(ctx, `UPDATE account_deliveries SET
	 first_claimed_at=CASE WHEN first_claimed_at=0 THEN ?1 ELSE first_claimed_at END
	 WHERE id=?2 AND account_id=?3 AND destination_key=?4 AND credential_version=?5 AND intent_revision=?6 AND import_operation_id=?7
	 AND allow_create=?8 AND reconcile_only=?9 AND original_binding_id=?10 AND original_remote_id=?11 AND original_binding_version=?12
	 AND id=(SELECT MAX(id) FROM account_deliveries WHERE account_id=?3 AND destination_key=?4)
	 AND recovery_task_id=0 AND state IN ('queued','checking','importing','retry_wait') AND manual_action=''
	 AND (next_retry_at IS NULL OR next_retry_at<=?1)`, now, task.ID, task.AccountID, task.DestinationKey,
		task.CredentialVersion, task.IntentRevision, task.ImportOperationID, task.AllowCreate, task.ReconcileOnly, task.OriginalBindingID, task.OriginalRemoteID, task.OriginalBindingVersion)
	return expectDeliveryUpdate(result, err)
}

func expectDeliveryUpdate(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrAccountDeliverySettled
	}
	return err
}

// GetLatestAccountDelivery reads the receipt for one account in one destination.
func (s *Store) GetLatestAccountDelivery(ctx context.Context, accountID int64, destination string) (AccountDelivery, error) {
	return latestAccountDelivery(ctx, s.db, accountID, destination)
}

// Delivery history is authority even when a binding was deleted, or a recovery
// committed before its delivery backlink. Never infer first use from no binding.
func deliveryHasRemoteHistory(ctx context.Context, q sub2Queryer, accountID int64, destination string) (bool, error) {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM account_deliveries WHERE account_id=?1 AND destination_key=?2
   AND (state='completed' OR recovery_task_id>0 OR original_binding_id>0 OR original_remote_id>0
   OR (import_operation_id<>'' AND NOT (length(import_operation_id)=41 AND substr(import_operation_id,1,9)='delivery-' AND substr(import_operation_id,10) NOT GLOB '*[^0-9a-fA-F]*')
     AND NOT EXISTS(SELECT 1 FROM sub2_imports i WHERE i.account_id=?1 AND i.destination_key=?2 AND i.operation_id=account_deliveries.import_operation_id))))
 OR EXISTS(SELECT 1 FROM account_recovery_tasks WHERE account_id=?1 AND destination_key=?2)`, accountID, destination).Scan(&found)
	return found, err
}

func sameDeliveryIdentity(ctx context.Context, q sub2Queryer, accountID, oldVersion, newVersion int64) (bool, error) {
	var same bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM login_attempts old JOIN login_attempts cur ON cur.account_id=old.account_id
 WHERE old.id=?1 AND cur.id=?2 AND old.account_id=?3 AND old.status='success' AND cur.status='success'
 AND COALESCE(old.chatgpt_account_id,'')<>'' AND old.chatgpt_account_id=cur.chatgpt_account_id
 AND COALESCE(old.organization_id,'')=COALESCE(cur.organization_id,''))`, oldVersion, newVersion, accountID).Scan(&same)
	return same, err
}

func deliveryContinuation(ctx context.Context, q sub2Queryer, accountID, version int64, destination string, options DeliveryOptions, requested bool) (AccountDelivery, error) {
	return deliveryContinuationForRequest(ctx, q, accountID, version, destination, options, requested, false)
}

func deliveryContinuationForRequest(ctx context.Context, q sub2Queryer, accountID, version int64, destination string, options DeliveryOptions, requested, manual bool) (AccountDelivery, error) {
	next := AccountDelivery{State: "queued"}
	prior, err := latestAccountDelivery(ctx, q, accountID, destination)
	if err != nil && !errors.Is(err, ErrAccountDeliveryNotFound) {
		return next, err
	}
	binding, bindingErr := scanSub2Import(q.QueryRowContext(ctx, sub2ImportSelect+` WHERE i.account_id=? AND i.destination_key=?`, accountID, destination))
	if bindingErr != nil && !errors.Is(bindingErr, ErrSub2ImportNotFound) {
		return next, bindingErr
	}
	history, err := deliveryHasRemoteHistory(ctx, q, accountID, destination)
	if err != nil {
		return next, err
	}
	if !requested {
		return next, nil
	}
	if prior.ID == 0 && binding.ID == 0 && !history {
		next.AllowCreate = true
		return next, nil
	}
	// Existing bindings are captured separately at the start of login. A newly
	// appeared binding without that snapshot must not grant write authority.
	next.State, next.ErrorCode, next.LastError = "requires_action", FirstImportAuthorizationRequiredCode, ErrFirstImportAuthorizationRequired.Error()
	if prior.ErrorCode == "identity_changed" {
		next.ErrorCode, next.LastError = prior.ErrorCode, prior.LastError
		return next, nil
	}
	// A local-only login may already have retired the previous credential's
	// delivery. Explicit manual delivery can resume its exact import operation.
	canResumeCanceled := manual && prior.State == "canceled" && prior.ErrorCode == "version_changed" &&
		prior.SupersededBy == 0 && prior.ImportOperationID != "" && prior.ImportOperationID == binding.OperationID
	// An operator may ask for another read of the exact operation after the
	// automatic confirmation window expires. Its original deadline still applies.
	recheckUnknown := manual && prior.State == "requires_action" && prior.ErrorCode == "import_unconfirmed" &&
		prior.ImportOperationID != "" && prior.ImportOperationID == binding.OperationID &&
		(binding.State == "unknown" || binding.State == "sending" || binding.State == "confirming")
	if history || prior.ID == 0 || (!prior.AllowCreate && !prior.ReconcileOnly) || prior.RecoveryTaskID != 0 || prior.ManualAction != "" && !recheckUnknown ||
		(prior.State != "queued" && prior.State != "checking" && prior.State != "importing" && prior.State != "retry_wait" && !canResumeCanceled && !recheckUnknown) {
		return next, nil
	}
	same, err := sameDeliveryIdentity(ctx, q, accountID, prior.CredentialVersion, version)
	if err != nil {
		return next, err
	}
	if !same {
		next.ErrorCode, next.LastError = "identity_changed", "登录身份或工作区已变化，请核对原交付"
		return next, nil
	}
	oldOptions := prior.Options
	if err := oldOptions.Validate(); err != nil {
		return next, err
	}
	if !sameDeliveryOptions(oldOptions, options) {
		next.ErrorCode, next.LastError = "delivery_options_changed", "首次交付参数已变化，请核对原交付"
		return next, nil
	}
	if binding.ID == 0 {
		if prior.ImportOperationID == "" && !prior.ReconcileOnly {
			next = AccountDelivery{State: "queued", AllowCreate: true}
		}
		return next, nil
	}
	if prior.ImportOperationID != "" && prior.ImportOperationID != binding.OperationID ||
		prior.ImportOperationID == "" && binding.CredentialVersion != prior.CredentialVersion {
		return next, nil
	}
	next.ImportOperationID, next.ImportCredentialVersion = binding.OperationID, binding.CredentialVersion
	switch binding.State {
	case "queued":
		if !prior.ReconcileOnly && !binding.CreateAcknowledged && binding.Sub2AccountID == 0 {
			next.State, next.ErrorCode, next.LastError, next.AllowCreate = "queued", "", "", true
		}
	case "sending", "confirming", "unknown", "imported":
		next.State, next.ErrorCode, next.LastError, next.ReconcileOnly = "queued", "", "", true
	}
	return next, nil
}

// Refresh only the unsent operation selected by the latest authorization. The
// legacy worker uses this too, so it cannot bypass a newer update-only intent.
func (s *Store) RefreshSub2ImportForOperation(ctx context.Context, binding Sub2Import, version int64, payload []byte) error {
	if len(payload) == 0 || strings.TrimSpace(binding.OperationID) == "" {
		return ErrAccountRecoveryStale
	}
	ciphertext, err := s.seal(string(payload))
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `UPDATE sub2_imports SET payload_cipher=?1,credential_version=?2,state='queued',last_error='',updated_at=?3
 WHERE id=?4 AND account_id=?5 AND destination_key=?6 AND operation_id=?7 AND credential_version=?8
 AND state=?9 AND state IN ('queued','failed') AND create_acknowledged=0 AND COALESCE(sub2_account_id,0)=0
 AND ?2=(SELECT MAX(id) FROM login_attempts WHERE account_id=?5 AND status='success')
 AND EXISTS(SELECT 1 FROM account_deliveries d WHERE d.id=(SELECT MAX(id) FROM account_deliveries WHERE account_id=?5 AND destination_key=?6)
   AND d.credential_version=?2 AND d.allow_create=1 AND d.reconcile_only=0 AND d.import_operation_id=?7
   AND d.import_credential_version=?8 AND d.state IN ('queued','checking','importing','retry_wait') AND d.manual_action='')`+sub2ImportNotDiscarded,
		ciphertext, version, time.Now().Unix(), binding.ID, binding.AccountID, binding.DestinationKey, binding.OperationID, binding.CredentialVersion, binding.State)
	if err = expectDeliveryUpdate(result, err); errors.Is(err, ErrAccountDeliverySettled) {
		return ErrAccountRecoveryStale
	}
	return err
}

// The caller has read and verified the exact remote detail and marker. Freeze
// that original binding before allowing the newest credentials to be applied.
func (s *Store) PromoteReconciledDelivery(ctx context.Context, task AccountDelivery, binding Sub2Import) (AccountDelivery, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE account_deliveries SET reconcile_only=0,allow_create=0,
 original_binding_id=?1,original_remote_id=?2,original_binding_version=?3,bound_handoff_state='ready'
 WHERE id=?4 AND account_id=?5 AND destination_key=?6 AND credential_version=?7 AND intent_revision=?8 AND import_operation_id=?9
 AND reconcile_only=1 AND import_credential_version=?3 AND recovery_task_id=0 AND state IN ('checking','importing')
 AND id=(SELECT MAX(id) FROM account_deliveries WHERE account_id=?5 AND destination_key=?6)
 AND credential_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=?5 AND status='success')
 AND EXISTS(SELECT 1 FROM sub2_imports i WHERE i.id=?1 AND i.account_id=?5 AND i.destination_key=?6 AND i.operation_id=?9
 AND i.credential_version=?3 AND i.sub2_account_id=?2 AND i.create_acknowledged=1 AND i.state='imported')`,
		binding.ID, binding.Sub2AccountID, binding.CredentialVersion, task.ID, task.AccountID, task.DestinationKey, task.CredentialVersion, task.IntentRevision, task.ImportOperationID)
	if err := expectDeliveryUpdate(result, err); err != nil {
		return AccountDelivery{}, err
	}
	return s.GetAccountDelivery(ctx, task.ID)
}

// Even explicit first-import correction must not erase a prior workspace
// conflict by first creating an update-only or newer login receipt.
func deliveryFirstIdentityMatches(ctx context.Context, q sub2Queryer, accountID, version int64, destination string) (bool, error) {
	var original int64
	err := q.QueryRowContext(ctx, `SELECT credential_version FROM account_deliveries WHERE account_id=? AND destination_key=? AND allow_create=1 ORDER BY id DESC LIMIT 1`, accountID, destination).Scan(&original)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if original == version {
		return true, nil
	}
	return sameDeliveryIdentity(ctx, q, accountID, original, version)
}
