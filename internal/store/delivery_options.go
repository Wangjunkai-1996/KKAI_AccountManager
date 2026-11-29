package store

import (
	"context"
	"crypto/rand"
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
func (s *Store) WakeAccountDelivery(ctx context.Context, accountID int64, destinations ...string) error {
	destination := deliveryDestination(destinations)
	_, err := s.db.ExecContext(ctx, `UPDATE account_deliveries SET state='queued',next_retry_at=NULL,manual_action='',last_error='' WHERE account_id=? AND id=(SELECT MAX(id) FROM account_deliveries WHERE account_id=? AND (?='' OR destination_key=?)) AND recovery_task_id=0 AND state IN ('retry_wait','requires_action')`, accountID, accountID, destination, destination)
	return err
}

func (s *Store) HasEarlierCompletedDelivery(ctx context.Context, accountID, deliveryID int64) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_deliveries d JOIN account_recovery_tasks t ON t.id=d.recovery_task_id WHERE d.account_id=? AND d.id<? AND d.destination_key=(SELECT destination_key FROM account_deliveries WHERE id=?) AND t.state='completed')`, accountID, deliveryID, deliveryID).Scan(&found)
	return found, err
}

// QueueAccountDelivery accepts manual import of an already saved OAuth result.
// Callers retain the per-account lease until the durable intent is recorded.
func (s *Store) QueueAccountDelivery(ctx context.Context, accountID int64, destination string, options DeliveryOptions) (AccountDelivery, error) {
	if err := options.Validate(); err != nil {
		return AccountDelivery{}, err
	}
	account, err := s.GetAccountByID(ctx, accountID)
	if err != nil {
		return AccountDelivery{}, err
	}
	if err := account.Sub2EligibilityError(); err != nil {
		return AccountDelivery{}, err
	}
	if !IsSub2PaidPlan(account.PlanType) {
		return AccountDelivery{}, ErrSub2PlanIneligible
	}
	version, err := s.GetAccountCredentialVersion(ctx, accountID)
	if err != nil {
		return AccountDelivery{}, err
	}
	if version <= 0 {
		return AccountDelivery{}, errors.New("账号尚无成功登录凭据")
	}
	plan, err := s.ObservedCredentialPlan(ctx, accountID, version)
	if err != nil {
		return AccountDelivery{}, err
	}
	if !IsSub2PaidPlan(plan) {
		return AccountDelivery{}, ErrSub2PlanIneligible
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
	if lookupErr == nil {
		// An explicit first import can replace an update-only repair intent that
		// never acquired a remote binding. A new operation fences old workers.
		if !bound && existing.OriginalBindingID == 0 && existing.RecoveryTaskID == 0 && !existing.AllowCreate && (existing.State == "canceled" || existing.State == "requires_action") {
			nonce := make([]byte, 16)
			if _, err := rand.Read(nonce); err != nil {
				return AccountDelivery{}, err
			}
			operation := "delivery-" + hex.EncodeToString(nonce)
			if _, err := tx.ExecContext(ctx, `UPDATE account_deliveries SET state='queued',allow_create=1,import_operation_id=?,options_json=?,last_error='',manual_action='',next_retry_at=NULL,retry_count=0,updated_at=? WHERE id=?`, operation, string(raw), now, existing.ID); err != nil {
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
		if existing.State == "requires_action" {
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
			if _, err := tx.ExecContext(ctx, `UPDATE account_deliveries SET options_json=?,state='queued',last_error='',next_retry_at=NULL,manual_action='',retry_count=0,updated_at=? WHERE id=? AND state='requires_action' AND recovery_task_id=0`, string(raw), now, existing.ID); err != nil {
				return AccountDelivery{}, err
			}
			if err := tx.Commit(); err != nil {
				return AccountDelivery{}, err
			}
			return s.GetAccountDelivery(ctx, existing.ID)
		}
		return existing, nil
	}
	if !errors.Is(lookupErr, ErrAccountDeliveryNotFound) {
		return AccountDelivery{}, lookupErr
	}
	// Keep the unique-key race idempotent: another request may have inserted
	// the same intent after our lookup but before this insert.
	if _, err = tx.ExecContext(ctx, `INSERT INTO account_deliveries(account_id,credential_version,destination_key,state,created_at,updated_at,options_json,allow_create) VALUES(?,?,?,'queued',?,?,?,?) ON CONFLICT(destination_key,account_id,credential_version) DO NOTHING`, accountID, version, destination, now, now, string(raw), boolInt(!bound)); err != nil {
		return AccountDelivery{}, err
	}
	if err := tx.Commit(); err != nil {
		return AccountDelivery{}, err
	}
	return scanAccountDelivery(s.db.QueryRowContext(ctx, accountDeliverySelect+` WHERE destination_key=? AND account_id=? AND credential_version=?`, destination, accountID, version))
}
