package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type DeliveryOptions struct {
	BoundGroupID    int64   `json:"bound_group_id,omitempty"` // Explicit original-account group intent for this delivery only.
	FingerprintMode string  `json:"fingerprint_mode"`
	GroupIDs        []int64 `json:"group_ids"`
	EgressRouteIDs  []int64 `json:"egress_route_ids,omitempty"`
	Priority        int     `json:"priority"`
	Concurrency     int     `json:"concurrency"`
	Merchant        string  `json:"merchant,omitempty"`
	Deadline        string  `json:"deadline,omitempty"`
}

func DefaultDeliveryOptions() DeliveryOptions {
	return DeliveryOptions{FingerprintMode: "device", GroupIDs: []int64{}, Priority: 1, Concurrency: 3}
}
func (o *DeliveryOptions) Validate() error {
	if o.BoundGroupID < 0 {
		return errors.New("原账号分组 ID 无效")
	}
	if o.FingerprintMode == "" {
		o.FingerprintMode = "device"
	}
	switch o.FingerprintMode {
	case "off", "device", "session", "full":
	default:
		return errors.New("指纹收敛模式无效")
	}
	o.Merchant = strings.TrimSpace(o.Merchant)
	o.Deadline = strings.TrimSpace(o.Deadline)
	if utf8.RuneCountInString(o.Merchant) > 32 || strings.ContainsFunc(o.Merchant, unicode.IsControl) {
		return errors.New("号商最多 32 个字符，不能包含控制字符")
	}
	if utf8.RuneCountInString(o.Deadline) > 64 || strings.ContainsFunc(o.Deadline, unicode.IsControl) {
		return errors.New("截止时间最多 64 个字符，不能包含控制字符")
	}
	if o.Priority < 0 || int64(o.Priority) > 2147483647 || o.Concurrency < 1 || o.Concurrency > 10000 || len(o.GroupIDs) > 100 {
		return errors.New("优先级应为非负整数，并发应为 1–10000，分组最多 100 个")
	}
	if len(o.EgressRouteIDs) > 32 {
		return errors.New("出口最多选择 32 个")
	}
	var routes []int64
	seenRoutes := map[int64]bool{}
	for _, id := range o.EgressRouteIDs {
		if id <= 0 {
			return errors.New("出口 ID 必须为正整数")
		}
		if !seenRoutes[id] {
			seenRoutes[id] = true
			routes = append(routes, id)
		}
	}
	o.EgressRouteIDs = routes
	seen := map[int64]bool{}
	ids := make([]int64, 0, len(o.GroupIDs))
	for _, id := range o.GroupIDs {
		if id <= 0 {
			return errors.New("分组 ID 必须为正整数")
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	o.GroupIDs = ids
	return nil
}

// ValidateForImport applies the fields required to create a new Sub2 account.
// Defaults remain permissive so old persisted delivery snapshots can still be
// read and retried without changing their durable state.
func (o *DeliveryOptions) ValidateForImport() error {
	if o.BoundGroupID != 0 {
		return errors.New("原账号分组选择不能用于创建新账号")
	}
	if err := o.Validate(); err != nil {
		return err
	}
	if o.Merchant == "" {
		return errors.New("号商不能为空")
	}
	if o.Deadline == "" {
		return errors.New("截止时间不能为空")
	}
	return nil
}
func (s *Store) migrateDeliveryOptions() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS sub2_delivery_defaults(destination_key TEXT PRIMARY KEY,options_json TEXT NOT NULL)`)
	if err != nil {
		return err
	}
	rows, err := s.db.Query(`PRAGMA table_info(account_deliveries)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, nn, pk int
		var name, kind string
		var def any
		if err = rows.Scan(&cid, &name, &kind, &nn, &def, &pk); err != nil {
			rows.Close()
			return err
		}
		found = found || name == "options_json"
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if !found {
		_, err = s.db.Exec(`ALTER TABLE account_deliveries ADD COLUMN options_json TEXT NOT NULL DEFAULT '{"group_ids":[],"priority":1,"concurrency":3}'`)
	}
	return err
}
func (s *Store) GetDeliveryDefaults(ctx context.Context, destination string) (DeliveryOptions, error) {
	var raw string
	o := DefaultDeliveryOptions()
	err := s.db.QueryRowContext(ctx, `SELECT options_json FROM sub2_delivery_defaults WHERE destination_key=?`, destination).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	if err = json.Unmarshal([]byte(raw), &o); err != nil {
		return o, err
	}
	err = o.Validate()
	return o, err
}
func (s *Store) SaveDeliveryDefaults(ctx context.Context, destination string, o DeliveryOptions) error {
	if err := o.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(o)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO sub2_delivery_defaults(destination_key,options_json) VALUES(?,?) ON CONFLICT(destination_key) DO UPDATE SET options_json=excluded.options_json`, destination, string(raw))
	return err
}

// A successful read-only confirmation resolves only the wait for this import.
// All other manual decisions and newer receipts keep their current disposition.
func (s *Store) WakeReconciledDelivery(ctx context.Context, d AccountDelivery, b Sub2Import) error {
	if d.ID == 0 || d.AccountID != b.AccountID || d.DestinationKey != b.DestinationKey || d.ImportOperationID == "" ||
		d.ImportOperationID != b.OperationID || b.State != "imported" || !b.CreateAcknowledged || b.Sub2AccountID <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE account_deliveries SET state='queued',error_code='',next_retry_at=NULL,manual_action='',last_error='',updated_at=?1
 WHERE id=?2 AND account_id=?3 AND destination_key=?4 AND credential_version=?5 AND intent_revision=?6 AND import_operation_id=?7
 AND recovery_task_id=0 AND state IN ('retry_wait','requires_action') AND error_code='import_unconfirmed' AND updated_at=?8
 AND id=(SELECT MAX(id) FROM account_deliveries WHERE account_id=?3 AND destination_key=?4)
 AND credential_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=?3 AND status='success')
 AND EXISTS(SELECT 1 FROM sub2_imports WHERE id=?9 AND account_id=?3 AND destination_key=?4 AND operation_id=?7
 AND credential_version=?10 AND sub2_account_id=?11 AND state='imported' AND create_acknowledged=1)`,
		time.Now().UnixMilli(), d.ID, d.AccountID, d.DestinationKey, d.CredentialVersion, d.IntentRevision, d.ImportOperationID,
		d.UpdatedAt.UnixMilli(), b.ID, b.CredentialVersion, b.Sub2AccountID)
	return err
}

const deliveryCompletedSQL = `(d.state='completed' OR EXISTS(SELECT 1 FROM account_recovery_tasks t WHERE t.delivery_id=d.id AND t.delivery_id>0 AND t.account_id=d.account_id
 AND t.purpose='delivery' AND t.destination_key=d.destination_key AND t.state='completed' AND d.recovery_task_id IN (0,t.id)))`

func (s *Store) HasEarlierCompletedDelivery(ctx context.Context, accountID, deliveryID int64) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_deliveries d
 WHERE d.account_id=?1 AND d.id<?2 AND d.destination_key=(SELECT destination_key FROM account_deliveries WHERE id=?2 AND account_id=?1)
 AND `+deliveryCompletedSQL+`)`, accountID, deliveryID).Scan(&found)
	return found, err
}

// A bound update can supersede the first delivery before it confirms groups.
// Only the original request for this operation matters, never later defaults.
func (s *Store) InitialGroupsPending(ctx context.Context, update AccountDelivery) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `WITH prior AS (
 SELECT id,account_id,destination_key,allow_create,options_json,state,recovery_task_id FROM account_deliveries
 WHERE account_id=? AND destination_key=? AND import_operation_id=? AND import_operation_id<>'' AND id<?)
 SELECT EXISTS(SELECT 1 FROM prior WHERE allow_create=1 AND
  CASE WHEN json_valid(options_json) THEN json_array_length(options_json,'$.group_ids')>0 ELSE 1 END)
 AND NOT EXISTS(SELECT 1 FROM prior d WHERE `+deliveryCompletedSQL+`)`,
		update.AccountID, update.DestinationKey, update.ImportOperationID, update.ID).Scan(&pending)
	return pending, err
}

// QueueAccountDelivery accepts manual import of an already saved OAuth result.
// Callers retain the per-account lease until the durable intent is recorded.
func (s *Store) QueueAccountDelivery(ctx context.Context, accountID int64, destination string, options DeliveryOptions, expected ...DeliveryExpectation) (AccountDelivery, error) {
	return s.queueAccountDelivery(ctx, accountID, destination, options, false, expected...)
}

// Older API clients can submit a new delivery or read its receipt. Changing an
// existing receipt's creation authority requires the receipt the user observed.
func (s *Store) QueueAccountDeliveryFromReceipt(ctx context.Context, accountID int64, destination string, options DeliveryOptions, expected ...DeliveryExpectation) (AccountDelivery, error) {
	return s.queueAccountDelivery(ctx, accountID, destination, options, true, expected...)
}

func (s *Store) queueAccountDelivery(ctx context.Context, accountID int64, destination string, options DeliveryOptions, requireUpgradeReceipt bool, expected ...DeliveryExpectation) (AccountDelivery, error) {
	if err := options.Validate(); err != nil {
		return AccountDelivery{}, err
	}
	raw, err := json.Marshal(options)
	if err != nil {
		return AccountDelivery{}, err
	}
	now := time.Now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AccountDelivery{}, err
	}
	defer tx.Rollback()
	account, err := scanAccount(tx.QueryRowContext(ctx, accountSelect+` WHERE id=?`, accountID))
	if err != nil {
		return AccountDelivery{}, err
	}
	if err := account.Sub2EligibilityError(); err != nil {
		return AccountDelivery{}, err
	}
	version := account.CredentialVersion
	if version <= 0 {
		return AccountDelivery{}, ErrOAuthCredentialsMissing
	}
	plan, err := observedCredentialPlan(ctx, tx, accountID, version)
	if err != nil {
		return AccountDelivery{}, err
	}
	if !IsSub2PaidPlan(account.PlanType) || !IsSub2PaidPlan(plan) {
		return AccountDelivery{}, ErrSub2PlanIneligible
	}
	historical, err := deliveryHasRemoteHistory(ctx, tx, accountID, destination)
	if err != nil {
		return AccountDelivery{}, err
	}

	missing, err := sub2AccountMissing(ctx, tx, destination, accountID)
	if err != nil {
		return AccountDelivery{}, err
	}
	if missing {
		return AccountDelivery{}, ErrSub2AccountMissing
	}
	var bound bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sub2_imports WHERE destination_key=? AND account_id=?)`, destination, accountID).Scan(&bound); err != nil {
		return AccountDelivery{}, err
	}
	existing, lookupErr := scanAccountDelivery(tx.QueryRowContext(ctx, accountDeliverySelect+` WHERE destination_key=? AND account_id=? AND credential_version=?`, destination, accountID, version))
	if lookupErr != nil && !errors.Is(lookupErr, ErrAccountDeliveryNotFound) {
		return AccountDelivery{}, lookupErr
	}
	if len(expected) > 0 {
		latest, err := latestAccountDelivery(ctx, tx, accountID, destination)
		if err != nil && !errors.Is(err, ErrAccountDeliveryNotFound) {
			return AccountDelivery{}, err
		}
		if len(expected) != 1 || expected[0].CredentialVersion != version {
			return AccountDelivery{}, ErrAccountDeliverySettled
		}
		ticket := expected[0]
		if latest.ID != ticket.ID || latest.IntentRevision != ticket.IntentRevision {
			// A duplicate can receive its existing receipt; it cannot requeue
			// a changed intent or submit different parameters on a stale page.
			if existing.ID != latest.ID || existing.ID == 0 || (!existing.AllowCreate && !existing.ReconcileOnly && existing.OriginalBindingID == 0) ||
				!sameDeliveryOptions(existing.Options, options) || existing.State == "canceled" || existing.State == "requires_action" {
				return AccountDelivery{}, ErrAccountDeliverySettled
			}
			if ticket.ID == existing.ID && ticket.IntentRevision >= 0 && existing.IntentRevision-ticket.IntentRevision == 1 {
				return existing, nil
			}
			if existing.IntentRevision == 0 && ticket.ID < existing.ID {
				prior, err := scanAccountDelivery(tx.QueryRowContext(ctx, accountDeliverySelect+` WHERE account_id=? AND destination_key=? AND id<? ORDER BY id DESC LIMIT 1`, accountID, destination, existing.ID))
				if err != nil && !errors.Is(err, ErrAccountDeliveryNotFound) {
					return AccountDelivery{}, err
				}
				if prior.ID == ticket.ID && prior.IntentRevision == ticket.IntentRevision {
					return existing, nil
				}
			}
			return AccountDelivery{}, ErrAccountDeliverySettled
		}
		if existing.ID != 0 && existing.State != "requires_action" && existing.State != "canceled" && !sameDeliveryOptions(existing.Options, options) {
			return AccountDelivery{}, ErrAccountDeliverySettled
		}
	}
	if !bound {
		same, err := deliveryFirstIdentityMatches(ctx, tx, accountID, version, destination)
		if err != nil {
			return AccountDelivery{}, err
		}
		if !same {
			return existing, ErrAccountDeliveryRequiresAction
		}
	}
	if lookupErr == nil {
		// An explicit first-import request can repair an update-only unsent
		// intent (including the old local nonce). Never manufacture a remote op.
		if !bound && !historical && existing.OriginalBindingID == 0 && existing.RecoveryTaskID == 0 &&
			(existing.ImportOperationID == "" || isLegacyDeliveryNonce(existing.ImportOperationID)) &&
			(!existing.AllowCreate || isLegacyDeliveryNonce(existing.ImportOperationID)) &&
			(existing.ErrorCode == "" || existing.ErrorCode == FirstImportAuthorizationRequiredCode || existing.ErrorCode == "binding_not_found" || existing.ErrorCode == "delivery_options_changed") {
			if requireUpgradeReceipt && len(expected) == 0 {
				return existing, ErrAccountDeliverySettled
			}
			if _, err := tx.ExecContext(ctx, `UPDATE account_deliveries SET allow_create=1,reconcile_only=0,import_credential_version=0,
			 import_operation_id='',intent_revision=intent_revision+1,options_json=?,state='queued',error_code='',last_error='',manual_action='',
			 next_retry_at=NULL,retry_count=0,account_busy_count=0,first_claimed_at=0,checking_started_at=0,queued_at=?,updated_at=? WHERE id=?`, string(raw), now, now, existing.ID); err != nil {
				return AccountDelivery{}, err
			}
			if err := tx.Commit(); err != nil {
				return AccountDelivery{}, err
			}
			return s.GetAccountDelivery(ctx, existing.ID)
		}
		if existing.State == "canceled" {
			return existing, ErrAccountDeliverySettled
		}
		if existing.RecoveryTaskID > 0 {
			// The delivery row stays verifying after handoff; its recovery task
			// carries the current action/cancellation state shown in the UI.
			var state, action, manual string
			if err := tx.QueryRowContext(ctx, `SELECT state,retry_action,manual_action FROM account_recovery_tasks WHERE id=?`, existing.RecoveryTaskID).Scan(&state, &action, &manual); err != nil {
				return existing, err
			}
			if state == RecoveryCanceled {
				return existing, ErrAccountDeliverySettled
			}
			if existing.State == "requires_action" || action == "manual" || manual != "" {
				return existing, ErrAccountDeliveryRequiresAction
			}
			return existing, nil
		}
		if !bound && historical && existing.State != "completed" {
			return existing, ErrFirstImportAuthorizationRequired
		}
		if existing.State == "requires_action" {
			if existing.ErrorCode == "identity_changed" || existing.ReconcileOnly {
				return existing, ErrAccountDeliveryRequiresAction
			}
			// A requires_action delivery can be corrected in place only while no
			// import intent exists. Once an import row exists, its payload and
			// idempotency key may already have been sent to Sub2; replacing the
			// delivery options could make a retry claim a different remote intent.
			var importCount int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sub2_imports WHERE destination_key=? AND account_id=?`, destination, accountID).Scan(&importCount); err != nil {
				return AccountDelivery{}, err
			}
			if importCount > 0 {
				return existing, ErrAccountDeliveryRequiresAction
			}
			if _, err := tx.ExecContext(ctx, `UPDATE account_deliveries SET error_code='',intent_revision=intent_revision+1,account_busy_count=0,first_claimed_at=0,checking_started_at=0,options_json=?,state='queued',last_error='',next_retry_at=NULL,manual_action='',retry_count=0,queued_at=?,updated_at=? WHERE id=? AND state='requires_action' AND recovery_task_id=0`, string(raw), now, now, existing.ID); err != nil {
				return AccountDelivery{}, err
			}
			if err := tx.Commit(); err != nil {
				return AccountDelivery{}, err
			}
			return s.GetAccountDelivery(ctx, existing.ID)
		}
		return existing, nil
	}
	if !bound && historical {
		return AccountDelivery{}, ErrFirstImportAuthorizationRequired
	}
	intent := AccountDelivery{AllowCreate: !bound, State: "queued"}
	if bound {
		b, err := scanSub2Import(tx.QueryRowContext(ctx, sub2ImportSelect+" WHERE i.account_id=? AND i.destination_key=?", accountID, destination))
		if err != nil {
			return AccountDelivery{}, err
		}
		switch b.State {
		case "imported":
			workspace, err := inspectionTaskWorkspace(ctx, tx, b)
			if err != nil && !errors.Is(err, ErrRecoveryBindingChanged) {
				return AccountDelivery{}, err
			}
			if err != nil || b.OperationID == "" || !b.CreateAcknowledged || b.Sub2AccountID <= 0 ||
				workspace != "" && workspace != account.ChatGPTAccountID {
				intent.State, intent.ErrorCode, intent.LastError = "requires_action", "identity_changed", "原 Sub2 绑定或工作区无法核实，请核对原关联"
			} else {
				intent.OriginalBindingID, intent.OriginalRemoteID, intent.OriginalBindingVersion = b.ID, b.Sub2AccountID, b.CredentialVersion
			}
			intent.ImportOperationID = b.OperationID
		case "sending", "unknown", "confirming", "queued":
			intent, err = deliveryContinuationForRequest(ctx, tx, accountID, version, destination, options, true, true)
			if err != nil {
				return AccountDelivery{}, err
			}
		default:
			intent.State, intent.ErrorCode, intent.LastError = "requires_action", "original_import_requires_review", "原 Sub2 导入需要核对，请先处理原操作"
			intent.ImportOperationID = b.OperationID
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO account_deliveries(account_id,credential_version,destination_key,state,created_at,updated_at,options_json,allow_create,
	 import_operation_id,original_binding_id,original_remote_id,original_binding_version,bound_handoff_state,reconcile_only,import_credential_version,error_code,last_error,manual_action)
	 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,CASE WHEN ?>0 THEN 'ready' ELSE '' END,?,?,?,?,?) ON CONFLICT(destination_key,account_id,credential_version) DO NOTHING`,
		accountID, version, destination, intent.State, now, now, string(raw), intent.AllowCreate, intent.ImportOperationID, intent.OriginalBindingID,
		intent.OriginalRemoteID, intent.OriginalBindingVersion, intent.OriginalBindingID, intent.ReconcileOnly, intent.ImportCredentialVersion, intent.ErrorCode, intent.LastError, intent.LastError); err != nil {
		return AccountDelivery{}, err
	}
	if err := tx.Commit(); err != nil {
		return AccountDelivery{}, err
	}
	return scanAccountDelivery(s.db.QueryRowContext(ctx, accountDeliverySelect+` WHERE destination_key=? AND account_id=? AND credential_version=?`, destination, accountID, version))
}

func isLegacyDeliveryNonce(operation string) bool {
	nonce, ok := strings.CutPrefix(operation, "delivery-")
	if !ok || len(nonce) != 32 {
		return false
	}
	_, err := hex.DecodeString(nonce)
	return err == nil
}

func (s *Store) WakeAccountDeliveryForIntent(ctx context.Context, task AccountDelivery) error {
	if task.ErrorCode == FirstImportAuthorizationRequiredCode || isLegacyDeliveryNonce(task.ImportOperationID) {
		return ErrFirstImportAuthorizationRequired
	}
	result, err := s.db.ExecContext(ctx, `UPDATE account_deliveries SET state='queued',error_code='',next_retry_at=NULL,manual_action='',last_error='',updated_at=?1
	  WHERE id=?2 AND account_id=?3 AND destination_key=?4 AND credential_version=?5 AND intent_revision=?6 AND import_operation_id=?7
	  AND id=(SELECT MAX(id) FROM account_deliveries WHERE account_id=?3 AND destination_key=?4)
	  AND credential_version=(SELECT MAX(id) FROM login_attempts WHERE account_id=?3 AND status='success')
	  AND recovery_task_id=0 AND state IN ('retry_wait','requires_action') AND error_code<>?8`,
		time.Now().UnixMilli(), task.ID, task.AccountID, task.DestinationKey, task.CredentialVersion, task.IntentRevision, task.ImportOperationID, FirstImportAuthorizationRequiredCode)
	return expectDeliveryUpdate(result, err)
}
