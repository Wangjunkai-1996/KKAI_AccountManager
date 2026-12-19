package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type PlusBatchInput struct {
	BatchID  string `json:"batch_id"`
	PriceFen *int64 `json:"price_fen"`
	Supplier string `json:"-"` // Validated delivery merchant for this purchase.
}

type PlusCost struct {
	ID          int64    `json:"id"`
	AccountID   int64    `json:"account_id"`
	Email       string   `json:"email"`
	Supplier    string   `json:"supplier"`
	BatchID     string   `json:"batch_id"`
	PriceFen    *int64   `json:"price_fen"`
	RefundFen   int64    `json:"refund_fen"`
	RefundedAt  int64    `json:"refunded_at"`
	StartedAt   int64    `json:"started_at"`
	EndedAt     int64    `json:"ended_at"`
	Reason      string   `json:"reason"`
	USD         *float64 `json:"usd"`
	CheckedAt   int64    `json:"checked_at"`
	Settled     bool     `json:"settled"`
	Pending     bool     `json:"pending"`
	Review      bool     `json:"review"`
	Destination string   `json:"-"`
	RemoteID    int64    `json:"-"`
	Exclusive   bool     `json:"-"`
}

var (
	plusBatchPattern        = regexp.MustCompile("^[a-zA-Z0-9_-]{1,64}$")
	ErrInvalidPlusCost      = errors.New("无效的 Plus 账务参数")
	ErrPlusPriceBelowRefund = errors.New("整批单价不能低于本批已登记的最高退款金额")
)

func IsValidPlusBatch(input *PlusBatchInput) bool {
	return input == nil || plusBatchPattern.MatchString(input.BatchID) &&
		(input.PriceFen == nil || (*input.PriceFen >= 0 && *input.PriceFen <= 99999999))
}

func (s *Store) SetPlusPrice(ctx context.Context, batchID string, priceFen int64) error {
	if !IsValidPlusBatch(&PlusBatchInput{BatchID: batchID, PriceFen: &priceFen}) {
		return ErrInvalidPlusCost
	}
	result, err := s.db.ExecContext(ctx, `UPDATE plus_batches SET price_fen=? WHERE id=?
		AND EXISTS(SELECT 1 FROM plus_costs WHERE batch_id=plus_batches.id)
		AND NOT EXISTS(SELECT 1 FROM plus_costs WHERE batch_id=plus_batches.id AND refund_fen>?)`, priceFen, batchID, priceFen)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		var exists bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plus_costs WHERE batch_id=?)`, batchID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrPlusPriceBelowRefund
		}
		return ErrAccountNotFound
	}
	return nil
}

// Set the total received for this purchase. Retrying the same amount leaves
// the timestamp unchanged. Zero clears the refund.
func (s *Store) SetPlusRefund(ctx context.Context, id, fen int64) error {
	if id <= 0 || fen < 0 || fen > 99999999 {
		return ErrInvalidPlusCost
	}
	result, err := s.db.ExecContext(ctx, `UPDATE plus_costs SET refund_fen=?,
		refunded_at=CASE WHEN ?=0 THEN 0 WHEN refund_fen=? THEN refunded_at ELSE unixepoch() END
		WHERE id=? AND ended_at>0 AND pending=0 AND excluded=0
		AND EXISTS(SELECT 1 FROM plus_batches WHERE id=plus_costs.batch_id AND price_fen>0 AND price_fen>=?)`,
		fen, fen, fen, id, fen)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrAccountBusy
	}
	return nil
}

func (s *Store) GroupPlusCosts(ctx context.Context, ids []int64, batchID string, priceFen int64) error {
	if len(ids) == 0 || len(ids) > 500 || !IsValidPlusBatch(&PlusBatchInput{BatchID: batchID, PriceFen: &priceFen}) {
		return ErrInvalidPlusCost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO plus_batches(id,submitted_fen,price_fen) VALUES(?,?,?) ON CONFLICT(id) DO NOTHING`, batchID, priceFen, priceFen)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrAccountBusy
	}
	for _, id := range ids {
		var price *int64
		var pending bool
		if err := tx.QueryRowContext(ctx, `SELECT b.price_fen,c.pending FROM plus_costs c JOIN plus_batches b ON b.id=c.batch_id WHERE c.id=?`, id).Scan(&price, &pending); errors.Is(err, sql.ErrNoRows) {
			return ErrAccountNotFound
		} else if err != nil {
			return err
		}
		if price != nil || pending {
			return ErrAccountBusy
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plus_costs SET batch_id=? WHERE id=?`, batchID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) EndPlusCost(ctx context.Context, id int64, reason string) (PlusCost, error) {
	var row PlusCost
	reason = strings.TrimSpace(reason)
	if id <= 0 || reason == "" || utf8.RuneCountInString(reason) > 60 || strings.IndexFunc(reason, unicode.IsControl) >= 0 {
		return row, ErrInvalidPlusCost
	}
	err := s.db.QueryRowContext(ctx, `UPDATE plus_costs SET ended_at=?,reason=? WHERE id=? AND ended_at=0
	  AND (pending=0 OR NOT EXISTS(SELECT 1 FROM login_attempts WHERE account_id=plus_costs.account_id AND status='running'))
	  RETURNING id,account_id`, time.Now().Unix(), "手动结束 · "+reason, id).Scan(&row.ID, &row.AccountID)
	if errors.Is(err, sql.ErrNoRows) {
		var found bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plus_costs WHERE id=?)`, id).Scan(&found); err != nil {
			return row, err
		}
		if !found {
			return row, ErrAccountNotFound
		}
		return row, ErrAccountBusy
	}
	return row, err
}

// An ended purchase may never have produced a plan observation. The operator
// can resolve its cost, but cannot assert usage or modify the account plan.
func (s *Store) ResolvePlusPurchase(ctx context.Context, id int64, purchased bool) error {
	result, err := s.db.ExecContext(ctx, `UPDATE plus_costs SET pending=?,excluded=?,
		reason=reason || CASE WHEN ? THEN '（人工确认购入）' ELSE '（人工排除）' END
		WHERE id=? AND pending=1 AND ended_at>0 AND excluded=0`, !purchased, !purchased, purchased, id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrAccountBusy
	}
	return nil
}

// A live binding must match the original operation and have a single owner.
// Ended rows retain their snapshots even after local/remote cleanup.
const plusCostSelect = `SELECT c.id,c.account_id,c.email,c.supplier,c.batch_id,b.price_fen,c.refund_fen,c.refunded_at,c.started_at,c.ended_at,c.reason,
	c.usd,c.checked_at,c.settled,c.pending,COALESCE(i.sub2_account_id,0),
	COALESCE(i.operation_id NOT LIKE 'linked-%' AND i.created_at>=c.started_at
	AND NOT EXISTS(SELECT 1 FROM plus_costs prior WHERE prior.id<c.id AND prior.destination=i.destination_key AND prior.remote_id=i.sub2_account_id),0)
	FROM plus_costs c JOIN plus_batches b ON b.id=c.batch_id
	LEFT JOIN sub2_imports i ON i.destination_key=? AND i.destination_key=c.destination AND i.account_id=c.account_id
	 AND i.operation_id=c.operation AND i.sub2_account_id=c.remote_id AND i.create_acknowledged=1
	 AND i.state IN ('imported','cleanup_pending') AND NOT c.blocked AND NOT c.pending AND NOT c.settled
	 AND NOT EXISTS(SELECT 1 FROM sub2_imports other WHERE other.destination_key=i.destination_key AND other.sub2_account_id=i.sub2_account_id AND other.account_id<>i.account_id)
	WHERE c.excluded=0 AND (c.pending=0 OR b.price_fen IS NOT NULL OR
	 EXISTS(SELECT 1 FROM plus_costs sibling WHERE sibling.batch_id=c.batch_id AND sibling.pending=0))`

func scanPlusCost(record scanner, destination string) (PlusCost, error) {
	var row PlusCost
	err := record.Scan(&row.ID, &row.AccountID, &row.Email, &row.Supplier, &row.BatchID, &row.PriceFen, &row.RefundFen, &row.RefundedAt,
		&row.StartedAt, &row.EndedAt, &row.Reason, &row.USD, &row.CheckedAt, &row.Settled, &row.Pending, &row.RemoteID, &row.Exclusive)
	if errors.Is(err, sql.ErrNoRows) {
		return row, ErrAccountNotFound
	}
	row.Destination = destination
	row.Review = !row.Settled && !row.Pending && (row.RemoteID == 0 || row.EndedAt != 0)
	return row, err
}

func (s *Store) ListPlusCosts(ctx context.Context, destination string) ([]PlusCost, error) {
	rows, err := s.db.QueryContext(ctx, plusCostSelect+` ORDER BY c.id DESC`, destination)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlusCost{}
	for rows.Next() {
		row, err := scanPlusCost(rows, destination)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) GetPlusCost(ctx context.Context, destination string, accountID int64) (PlusCost, error) {
	return scanPlusCost(s.db.QueryRowContext(ctx, plusCostSelect+` AND c.account_id=? ORDER BY c.id DESC LIMIT 1`, destination, accountID), destination)
}

// An ended, unsettled row is durable work. Its pinned binding identifies past
// usage even when the live import is gone or that AUTH account is imported again.
type PlusSettlement struct {
	ID, RemoteID, StartedAt, EndedAt int64
	Destination, Operation           string
	USD                              *float64
	CheckedAt                        int64
}

const plusCanSettle = `c.pending=0 AND c.excluded=0 AND c.settled=0
	AND c.ended_at>=c.started_at AND c.started_at>0 AND c.remote_id>0 AND c.operation<>''
	AND NOT EXISTS(SELECT 1 FROM sub2_imports i WHERE i.destination_key=c.destination
	 AND i.sub2_account_id=c.remote_id AND i.account_id<>c.account_id)
	AND NOT EXISTS(SELECT 1 FROM plus_costs other WHERE other.destination=c.destination AND other.remote_id=c.remote_id
	 AND other.id<>c.id AND other.excluded=0 AND (other.account_id<>c.account_id OR
	 (other.started_at<c.ended_at AND (other.ended_at=0 OR other.ended_at>c.started_at))))`

func (s *Store) ListPlusSettlements(ctx context.Context, destination string, oldestEnd, newestEnd int64) ([]PlusSettlement, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.id,c.remote_id,c.started_at,c.ended_at,c.destination,c.operation,c.usd,c.checked_at
	FROM plus_costs c WHERE c.destination=? AND c.ended_at BETWEEN ? AND ? AND `+plusCanSettle+` ORDER BY c.ended_at,c.id`,
		destination, oldestEnd, newestEnd)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlusSettlement
	for rows.Next() {
		var row PlusSettlement
		if err := rows.Scan(&row.ID, &row.RemoteID, &row.StartedAt, &row.EndedAt, &row.Destination, &row.Operation, &row.USD, &row.CheckedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) SettlePlusUsage(ctx context.Context, row PlusSettlement, usd float64, checkedAt int64) error {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 || checkedAt < max(row.EndedAt, row.CheckedAt) {
		return ErrInvalidPlusCost
	}
	_, err := s.db.ExecContext(ctx, `UPDATE plus_costs AS c SET usd=?,checked_at=?,settled=1
	WHERE c.id=? AND c.destination=? AND c.remote_id=? AND c.operation=? AND c.started_at=? AND c.ended_at=?
	AND c.checked_at=? AND `+plusCanSettle, usd, checkedAt, row.ID, row.Destination, row.RemoteID, row.Operation,
		row.StartedAt, row.EndedAt, row.CheckedAt)
	return err
}

// A request begun before a cutoff or another successful read cannot overwrite
// the newer snapshot. No network call occurs inside a store transaction.
func (s *Store) SavePlusUsage(ctx context.Context, row PlusCost, usd float64, checkedAt int64) error {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 || checkedAt <= 0 {
		return ErrInvalidPlusCost
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := scanPlusCost(tx.QueryRowContext(ctx, plusCostSelect+` AND c.id=?`, row.Destination, row.ID), row.Destination)
	if err != nil {
		return err
	}
	if current.AccountID != row.AccountID || current.RemoteID <= 0 || current.RemoteID != row.RemoteID ||
		current.EndedAt != row.EndedAt || current.StartedAt != row.StartedAt || current.CheckedAt != row.CheckedAt ||
		current.Exclusive != row.Exclusive || checkedAt < max(current.StartedAt, current.EndedAt, current.CheckedAt) ||
		(checkedAt == current.CheckedAt && current.EndedAt == 0) {
		return ErrAccountBusy
	}
	if _, err = tx.ExecContext(ctx, `UPDATE plus_costs SET usd=?,checked_at=?,settled=ended_at>0 WHERE id=?`, usd, checkedAt, row.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// Pin the first remote identity. An operation change or lost remote cannot
// silently replace old usage with a new account's whole 90-day window.
const plusBindingUpdate = `
	UPDATE plus_costs SET fresh=0 WHERE account_id=NEW.account_id AND ended_at=0;
	UPDATE plus_costs SET blocked=1 WHERE account_id=NEW.account_id AND settled=0 AND remote_id>0
	  AND (NEW.destination_key=destination AND (NEW.operation_id<>operation OR NEW.state='remote_missing' OR COALESCE(NEW.sub2_account_id,0)<>remote_id)
	    OR NEW.destination_key<>destination AND NEW.state='imported' AND NEW.create_acknowledged=1 AND ended_at=0);
	UPDATE plus_costs SET destination=NEW.destination_key,remote_id=NEW.sub2_account_id,operation=NEW.operation_id
	 WHERE account_id=NEW.account_id AND ended_at=0 AND remote_id=0 AND NEW.sub2_account_id>0
	 AND NEW.state IN ('imported','cleanup_pending','remote_missing') AND NEW.create_acknowledged=1;`

func (s *Store) migratePlusCosts() error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// No FK to accounts or sub2_imports: their normal deletion must leave the ledger intact.
	_, err = tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS plus_batches(
	id TEXT PRIMARY KEY NOT NULL,submitted_fen INTEGER,price_fen INTEGER CHECK(price_fen BETWEEN 0 AND 99999999)
);
CREATE TABLE IF NOT EXISTS plus_price_changes(
	batch_id TEXT NOT NULL REFERENCES plus_batches(id),old_fen INTEGER,new_fen INTEGER NOT NULL,changed_at INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS plus_price_changed AFTER UPDATE OF price_fen ON plus_batches
 WHEN OLD.price_fen IS NOT NEW.price_fen BEGIN
 INSERT INTO plus_price_changes VALUES(NEW.id,OLD.price_fen,NEW.price_fen,unixepoch()); END;
CREATE TABLE IF NOT EXISTS plus_costs(
	id INTEGER PRIMARY KEY AUTOINCREMENT,account_id INTEGER NOT NULL,email TEXT NOT NULL,
	batch_id TEXT NOT NULL REFERENCES plus_batches(id),started_at INTEGER NOT NULL,ended_at INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL DEFAULT '',pending INTEGER NOT NULL DEFAULT 0,excluded INTEGER NOT NULL DEFAULT 0,can_restart INTEGER NOT NULL DEFAULT 0,
	destination TEXT NOT NULL DEFAULT '',remote_id INTEGER NOT NULL DEFAULT 0,operation TEXT NOT NULL DEFAULT '',
	fresh INTEGER NOT NULL DEFAULT 0,blocked INTEGER NOT NULL DEFAULT 0,
	usd REAL CHECK(usd>=0),checked_at INTEGER NOT NULL DEFAULT 0,settled INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS plus_one_open ON plus_costs(account_id) WHERE ended_at=0;
CREATE INDEX IF NOT EXISTS plus_account ON plus_costs(account_id,id);
CREATE INDEX IF NOT EXISTS plus_batch ON plus_costs(batch_id);
CREATE INDEX IF NOT EXISTS plus_remote ON plus_costs(destination,remote_id);
CREATE TRIGGER IF NOT EXISTS plus_unused AFTER UPDATE OF ended_at,pending ON plus_costs
 WHEN (OLD.ended_at=0 OR OLD.pending=1) AND NEW.ended_at>0 AND NEW.pending=0 AND NEW.fresh=1 AND NEW.remote_id=0 AND NEW.usd IS NULL
 AND NOT EXISTS(SELECT 1 FROM sub2_imports WHERE account_id=NEW.account_id)
 AND NOT EXISTS(SELECT 1 FROM account_deliveries WHERE account_id=NEW.account_id)
 AND NOT EXISTS(SELECT 1 FROM account_recovery_tasks WHERE account_id=NEW.account_id)
 BEGIN UPDATE plus_costs SET usd=0,checked_at=NEW.ended_at,settled=1 WHERE id=NEW.id; END;
CREATE TRIGGER IF NOT EXISTS plus_bind_insert AFTER INSERT ON sub2_imports BEGIN `+plusBindingUpdate+` END;
CREATE TRIGGER IF NOT EXISTS plus_bind_update AFTER UPDATE OF state,operation_id,sub2_account_id,create_acknowledged ON sub2_imports BEGIN `+plusBindingUpdate+` END;
CREATE TRIGGER IF NOT EXISTS plus_bind_delete BEFORE DELETE ON sub2_imports BEGIN
	UPDATE plus_costs SET blocked=1 WHERE account_id=OLD.account_id AND destination=OLD.destination_key
	  AND remote_id>0 AND operation=OLD.operation_id AND settled=0;
END;
CREATE TRIGGER IF NOT EXISTS plus_initial_binding AFTER INSERT ON plus_costs BEGIN
	UPDATE plus_costs SET (destination,remote_id,operation)=(SELECT destination_key,sub2_account_id,operation_id
	 FROM sub2_imports WHERE account_id=NEW.account_id AND create_acknowledged=1 AND sub2_account_id>0 ORDER BY id LIMIT 1),
	 blocked=(SELECT count(*)>1 FROM sub2_imports WHERE account_id=NEW.account_id AND create_acknowledged=1 AND sub2_account_id>0)
	 WHERE id=NEW.id AND EXISTS(SELECT 1 FROM sub2_imports WHERE account_id=NEW.account_id AND create_acknowledged=1 AND sub2_account_id>0);
END;`)
	if err != nil {
		return err
	}
	for _, column := range []struct{ name, ddl string }{
		{"supplier", "ALTER TABLE plus_costs ADD COLUMN supplier TEXT NOT NULL DEFAULT ''"},
		{"refund_fen", "ALTER TABLE plus_costs ADD COLUMN refund_fen INTEGER NOT NULL DEFAULT 0 CHECK(refund_fen BETWEEN 0 AND 99999999)"},
		{"refunded_at", "ALTER TABLE plus_costs ADD COLUMN refunded_at INTEGER NOT NULL DEFAULT 0"},
	} {
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('plus_costs') WHERE name=?)`, column.name).Scan(&present); err != nil {
			return err
		}
		if !present {
			if _, err := tx.ExecContext(ctx, column.ddl); err != nil {
				return err
			}
		}
	}
	if err = backfillPlusTx(ctx, tx); err != nil {
		return err
	}
	if err = migratePlusSuppliers(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// A batch can include several suppliers. Snapshot the original delivery for
// each purchase, before its local account or delivery history is removed.
func migratePlusSuppliers(ctx context.Context, tx *sql.Tx) error {
	// Ignore old periods, conflicting names, incomplete or malformed receipts.
	const snapshot = `UPDATE plus_costs SET supplier=COALESCE((
	 SELECT min(name) FROM (
	  SELECT CASE WHEN json_valid(d.options_json) THEN CASE WHEN json_type(d.options_json,'$.merchant')='text'
	    THEN trim(json_extract(d.options_json,'$.merchant')) END END AS name
	  FROM account_deliveries d WHERE d.account_id=plus_costs.account_id AND d.destination_key=plus_costs.destination
	   AND d.import_operation_id=plus_costs.operation AND d.created_at>=plus_costs.started_at*1000
	   AND (plus_costs.ended_at=0 OR d.created_at<(plus_costs.ended_at+1)*1000)
	 ) HAVING count(DISTINCT name)=1 AND length(min(name)) BETWEEN 1 AND 32
	),'') WHERE supplier='' AND operation<>'' AND excluded=0 AND blocked=0`
	_, err := tx.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS plus_supplier_binding AFTER UPDATE OF operation ON plus_costs
	 WHEN NEW.supplier='' AND NEW.operation<>'' BEGIN `+snapshot+` AND id=NEW.id; END;
	 `+snapshot)
	return err
}

// Price the initial inventory once, including retired accounts whose recorded
// plan is still Plus. Earlier Plus logins only help date the current period.
func backfillPlusTx(ctx context.Context, tx *sql.Tx) error {
	const batch = "legacy-initial"
	result, err := tx.ExecContext(ctx, `INSERT INTO plus_batches(id,submitted_fen,price_fen) VALUES(?,500,500) ON CONFLICT(id) DO NOTHING`, batch)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	const otherPlan = `lower(trim(n.plan_type)) IN ('free',` + freeListPaidPlans + `) AND lower(trim(n.plan_type))<>'plus'`
	rows, err := tx.QueryContext(ctx, `SELECT a.id,COALESCE((SELECT MIN(p.finished_at) FROM login_attempts p
	 WHERE p.account_id=a.id AND p.status='success' AND lower(trim(p.plan_type))='plus' AND p.finished_at>0
	 AND p.id>COALESCE((SELECT MAX(n.id) FROM login_attempts n WHERE n.account_id=a.id AND n.status='success'
	   AND `+otherPlan+`),0)),a.created_at),
	 a.status,a.sub2_policy,a.updated_at FROM accounts a
	 WHERE lower(trim(a.plan_type))='plus' AND NOT EXISTS(SELECT 1 FROM plus_costs WHERE account_id=a.id)`)
	if err != nil {
		return err
	}
	type legacy struct {
		Account
		start, updated int64
	}
	var history []legacy
	for rows.Next() {
		var h legacy
		if err := rows.Scan(&h.ID, &h.start, &h.Status, &h.Sub2Policy, &h.updated); err != nil {
			rows.Close()
			return err
		}
		history = append(history, h)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, h := range history {
		if _, err := tx.ExecContext(ctx, `INSERT INTO plus_costs(account_id,email,batch_id,started_at) SELECT id,email,?,? FROM accounts WHERE id=?`, batch, h.start, h.ID); err != nil {
			return err
		}
		if h.IsTerminalUnavailable() {
			if err := closeTerminalPlusTx(ctx, tx, h.ID, h.updated); err != nil {
				return err
			}
		}
	}
	return nil
}

// A repeated submission owns neither an additional purchase nor a price edit.
// submitted_fen stays immutable even when the batch price is corrected later.
func stagePlusBatchTx(ctx context.Context, tx *sql.Tx, accountID, attemptID, now int64, input *PlusBatchInput, fresh bool) error {
	if !IsValidPlusBatch(input) {
		return ErrInvalidPlusCost
	}
	if input == nil {
		input = &PlusBatchInput{BatchID: fmt.Sprintf("auto-%d", attemptID)}
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT NOT can_restart FROM plus_costs WHERE account_id=? ORDER BY id DESC LIMIT 1),0)`, accountID).Scan(&exists); err != nil || exists {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO plus_batches(id,submitted_fen,price_fen) VALUES(?,?,?)
	 ON CONFLICT(id) DO UPDATE SET id=excluded.id WHERE plus_batches.submitted_fen IS excluded.submitted_fen`, input.BatchID, input.PriceFen, input.PriceFen)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrAccountBusy
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO plus_costs(account_id,email,batch_id,started_at,pending,fresh,supplier) SELECT id,email,?,?,1,?,? FROM accounts WHERE id=?`, input.BatchID, now, fresh, input.Supplier, accountID)
	return err
}

func observePlusPlanTx(ctx context.Context, tx *sql.Tx, accountID, attemptID, now int64, plan string) error {
	plan = normalizePlanType(plan)
	switch {
	case plan == "plus":
		if err := stagePlusBatchTx(ctx, tx, accountID, attemptID, now, nil, false); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE plus_costs SET pending=0 WHERE account_id=? AND pending=1 AND ended_at=0`, accountID)
		return err
	case isFreePlan(plan) || isSub2PaidPlan(plan):
		if _, err := tx.ExecContext(ctx, `DELETE FROM plus_costs WHERE account_id=? AND pending=1 AND ended_at=0`, accountID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE plus_costs SET can_restart=1,
		reason=CASE WHEN ended_at=0 THEN '已不再是 Plus' ELSE reason END,ended_at=CASE WHEN ended_at=0 THEN ? ELSE ended_at END
		WHERE id=(SELECT MAX(id) FROM plus_costs WHERE account_id=?) AND can_restart=0`, now, accountID)
		return err
	}
	return nil
}

func plusTerminalReason(status, code string) string {
	switch status {
	case "deleted":
		return "官方删除"
	case "deactivated":
		return "官方停用"
	case "discarded":
		switch code {
		case "password_rejected", "invalid_password", "incorrect_password", "wrong_password":
			return "密码被拒，已退役"
		case "totp_rejected", "invalid_totp", "incorrect_totp", "invalid_mfa":
			return "二次验证被拒，已退役"
		case "email_verification_required", "email_verification_needed":
			return "需要邮箱验证，已退役"
		case "phone_number_required":
			return "要求添加手机号，已退役"
		case "phone_verification_required", "phone_verification_needed", "sms_verification_required":
			return "需要手机验证，已退役"
		case "verification_code_rejected", "incorrect_code", "invalid_code", "invalid_otp":
			return "验证码被拒，已退役"
		}
		return "登录被拒，已退役"
	}
	return "官方删除或停用"
}

func closeTerminalPlusTx(ctx context.Context, tx *sql.Tx, accountID, now int64) error {
	// A Sub2 404 also uses status=deleted. Only the account's committed
	// terminal decision and its own evidence can end this period.
	var status, code string
	var at int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(e.status,a.status),COALESCE(e.code,''),COALESCE(e.observed_at,?)
	FROM accounts a JOIN plus_costs c ON c.account_id=a.id AND c.ended_at=0
	LEFT JOIN account_lifecycle_events e ON e.account_id=a.id AND e.observed_at>=c.started_at
	 AND e.source IN ('official','login_discarded') AND e.status IN ('deleted','deactivated','deleted_or_deactivated','discarded')
	 AND NOT EXISTS(SELECT 1 FROM account_lifecycle_events fix WHERE fix.parent_event_id=e.id AND fix.source IN ('workspace_correction','mailbox_retry'))
	WHERE a.id=? ORDER BY e.observed_at,e.id LIMIT 1`, now, accountID).Scan(&status, &code, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE plus_costs SET ended_at=?,reason=? WHERE account_id=? AND ended_at=0`, at, plusTerminalReason(status, code), accountID)
	return err
}
