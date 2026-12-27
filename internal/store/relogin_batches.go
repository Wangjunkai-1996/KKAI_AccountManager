package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"strings"
	"time"
)

var ErrReloginReceiptMismatch = errors.New("登录回执属于其他交付目标")

var ErrBatchConflict = errors.New("批次已存在、账号正在其他批次中，或批次状态已变化")

func ValidReloginBatchKey(key string) bool {
	if !strings.HasPrefix(key, "login-") {
		return false
	}
	id, err := uuid.Parse(strings.TrimPrefix(key, "login-"))
	return err == nil && id.Version() == 4 && id.Variant() == uuid.RFC4122 && len(key) == 42
}

type ReloginBatch struct {
	ID         int64              `json:"id"`
	RequestKey string             `json:"request_key"`
	ParentID   int64              `json:"parent_id"`
	State      string             `json:"state"`
	RouteID    int64              `json:"route_id"`
	GroupID    int64              `json:"group_id"`
	Message    string             `json:"message"`
	CreatedAt  int64              `json:"created_at"`
	UpdatedAt  int64              `json:"updated_at"`
	Items      []ReloginBatchItem `json:"items,omitempty"`
	Counts     map[string]int     `json:"counts"`
}

type BatchEvent struct {
	At      int64  `json:"at"`
	Stage   string `json:"stage"`
	Message string `json:"message"`
}

type ReloginBatchItem struct {
	WaitingFor             int64                     `json:"waiting_for,omitempty"`
	RelatedBatchID         int64                     `json:"related_batch_id,omitempty"`
	ReviewAfter            int64                     `json:"review_after,omitempty"`
	ReviewedAt             int64                     `json:"reviewed_at,omitempty"`
	LoginRevision          int64                     `json:"login_revision"`
	DestinationFingerprint string                    `json:"destination_fingerprint"`
	ID                     int64                     `json:"id"`
	BatchID                int64                     `json:"batch_id"`
	AccountID              int64                     `json:"account_id"`
	Email                  string                    `json:"email"`
	Name                   string                    `json:"name"`
	State                  string                    `json:"state"`
	Stage                  string                    `json:"stage"`
	Message                string                    `json:"message"`
	Code                   string                    `json:"code,omitempty"`
	Binding                HistoryBindingExpectation `json:"binding"`
	AttemptID              int64                     `json:"attempt_id"`
	DeliveryID             int64                     `json:"delivery_id"`
	RouteID                int64                     `json:"route_id"`
	BoundRouteID           int64                     `json:"bound_route_id"`
	ExpectedIP             string                    `json:"expected_ip"`
	ObservedIP             string                    `json:"observed_ip"`
	GroupIDs               []int64                   `json:"group_ids"`
	UpdatedAt              int64                     `json:"updated_at"`
	Events                 []BatchEvent              `json:"events"`
}

func (i *ReloginBatchItem) Event(stage, message string) {
	i.Stage, i.Message, i.UpdatedAt = stage, message, time.Now().UnixMilli()
	if n := len(i.Events); n > 0 && i.Events[n-1].Stage == stage && i.Events[n-1].Message == message {
		return
	}
	i.Events = append(i.Events, BatchEvent{i.UpdatedAt, stage, message})
	// ponytail: bounded per-item timeline; no separate event service for serial batches.
	if len(i.Events) > 100 {
		i.Events = append(i.Events[:1], i.Events[len(i.Events)-99:]...)
	}
}

func (s *Store) migrateReloginBatches() error {
	_, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS relogin_batches (
 id INTEGER PRIMARY KEY AUTOINCREMENT,request_key TEXT NOT NULL UNIQUE,request_hash BLOB NOT NULL,
 parent_id INTEGER NOT NULL DEFAULT 0,state TEXT NOT NULL,route_id INTEGER NOT NULL,group_id INTEGER NOT NULL,
 message TEXT NOT NULL DEFAULT '',created_at INTEGER NOT NULL,updated_at INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS relogin_batch_items (
 id INTEGER PRIMARY KEY AUTOINCREMENT,batch_id INTEGER NOT NULL REFERENCES relogin_batches(id),
 account_id INTEGER NOT NULL,state TEXT NOT NULL,data TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS relogin_batch_items_batch ON relogin_batch_items(batch_id,id);
 CREATE UNIQUE INDEX IF NOT EXISTS relogin_batch_active_account ON relogin_batch_items(account_id)
 WHERE state IN ('queued','running','delivering','review');
 CREATE UNIQUE INDEX IF NOT EXISTS relogin_batch_waiting_account ON relogin_batch_items(account_id) WHERE state='waiting';`)
	return err
}

func (s *Store) FindReloginBatch(ctx context.Context, key string, payload []byte) (ReloginBatch, bool, error) {
	var id int64
	var old []byte
	hash := sha256.Sum256(payload)
	err := s.db.QueryRowContext(ctx, `SELECT id,request_hash FROM relogin_batches WHERE request_key=?`, key).Scan(&id, &old)
	if errors.Is(err, sql.ErrNoRows) {
		return ReloginBatch{}, false, nil
	}
	if err != nil {
		return ReloginBatch{}, false, err
	}
	if !bytes.Equal(hash[:], old) {
		return ReloginBatch{}, false, ErrBatchConflict
	}
	b, err := s.GetReloginBatch(ctx, id)
	return b, true, err
}

func (s *Store) CreateReloginBatch(ctx context.Context, b ReloginBatch, payload []byte) (ReloginBatch, error) {
	if prior, found, err := s.FindReloginBatch(ctx, b.RequestKey, payload); err != nil || found {
		return prior, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return b, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	hash := sha256.Sum256(payload)
	row, err := tx.ExecContext(ctx, `INSERT INTO relogin_batches(request_key,request_hash,parent_id,state,route_id,group_id,created_at,updated_at) VALUES(?,?,?,'running',?,?,?,?) ON CONFLICT(request_key) DO NOTHING`, b.RequestKey, hash[:], b.ParentID, b.RouteID, b.GroupID, now, now)
	if err != nil {
		return b, err
	}
	if n, e := row.RowsAffected(); e != nil {
		return b, e
	} else if n == 0 {
		tx.Rollback()
		prior, _, e := s.FindReloginBatch(ctx, b.RequestKey, payload)
		return prior, e
	}
	b.ID, err = row.LastInsertId()
	if err != nil {
		return b, err
	}
	for _, i := range b.Items {
		i.BatchID = b.ID
		if i.State == "queued" {
			var owner, ownerBatch int64
			var ownerState string
			e := tx.QueryRowContext(ctx, `SELECT id,batch_id,state FROM relogin_batch_items
 WHERE account_id=? AND state IN ('queued','running','delivering','review','waiting')
 ORDER BY CASE WHEN state='waiting' THEN 0 ELSE 1 END,id LIMIT 1`, i.AccountID).Scan(&owner, &ownerBatch, &ownerState)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return b, e
			}
			if e == nil {
				i.WaitingFor, i.RelatedBatchID = owner, ownerBatch
				i.State = "waiting"
				if ownerState == "waiting" {
					i.State = "blocked"
					i.Code = "already_waiting"
				}
			}
		}
		i.Event("queued", "等待后台处理")
		if i.State == "waiting" {
			i.Event("waiting", fmt.Sprintf("等待批次 #%d 的原任务自动核对，结束后继续", i.RelatedBatchID))
		} else if i.Code == "already_waiting" {
			i.Event("blocked", fmt.Sprintf("批次 #%d 已有相同账号等待执行，本批不重复排队", i.RelatedBatchID))
		} else if i.State == "blocked" {
			i.Event("blocked", "没有已确认的原 Sub2 绑定，未执行")
		}
		data, e := json.Marshal(i)
		if e != nil {
			return b, e
		}
		r, e := tx.ExecContext(ctx, `INSERT INTO relogin_batch_items(batch_id,account_id,state,data) VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, b.ID, i.AccountID, i.State, string(data))
		if e != nil {
			return b, e
		}
		if n, e := r.RowsAffected(); e != nil {
			return b, e
		} else if n == 0 {
			return b, ErrBatchConflict
		}
	}
	if err = tx.Commit(); err != nil {
		return b, err
	}
	return s.GetReloginBatch(ctx, b.ID)
}

func (s *Store) GetReloginBatch(ctx context.Context, id int64) (ReloginBatch, error) {
	var b ReloginBatch
	err := s.db.QueryRowContext(ctx, `SELECT id,request_key,parent_id,state,route_id,group_id,message,created_at,updated_at FROM relogin_batches WHERE id=?`, id).Scan(&b.ID, &b.RequestKey, &b.ParentID, &b.State, &b.RouteID, &b.GroupID, &b.Message, &b.CreatedAt, &b.UpdatedAt)
	if err != nil {
		return b, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,state,data FROM relogin_batch_items WHERE batch_id=? ORDER BY id`, id)
	if err != nil {
		return b, err
	}
	defer rows.Close()
	b.Items = []ReloginBatchItem{}
	b.Counts = map[string]int{}
	for rows.Next() {
		var i ReloginBatchItem
		var raw, state string
		var itemID int64
		if err = rows.Scan(&itemID, &state, &raw); err != nil {
			return b, err
		}
		if err = json.Unmarshal([]byte(raw), &i); err != nil {
			return b, err
		}
		i.ID, i.State = itemID, state
		b.Items = append(b.Items, i)
		b.Counts[state]++
	}
	return b, rows.Err()
}

func (s *Store) ListReloginBatches(ctx context.Context) ([]ReloginBatch, error) {
	rows, err := s.db.QueryContext(ctx, `WITH recent AS(SELECT * FROM relogin_batches ORDER BY id DESC LIMIT 100)
 SELECT b.id,b.request_key,b.parent_id,b.state,b.route_id,b.group_id,b.message,b.created_at,b.updated_at,COALESCE(i.state,''),COUNT(i.id)
 FROM recent b LEFT JOIN relogin_batch_items i ON i.batch_id=b.id GROUP BY b.id,i.state ORDER BY b.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReloginBatch{}
	for rows.Next() {
		var b ReloginBatch
		var state string
		var count int
		if err = rows.Scan(&b.ID, &b.RequestKey, &b.ParentID, &b.State, &b.RouteID, &b.GroupID, &b.Message, &b.CreatedAt, &b.UpdatedAt, &state, &count); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != b.ID {
			b.Counts = map[string]int{}
			out = append(out, b)
		}
		if state != "" {
			out[len(out)-1].Counts[state] = count
		}
	}
	return out, rows.Err()
}

// Only the worker writes item evidence; controls change batch intent separately.
func (s *Store) SaveReloginBatchItem(ctx context.Context, i ReloginBatchItem) error {
	data, err := json.Marshal(i)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE relogin_batch_items SET state=?,data=? WHERE id=?`, i.State, string(data), i.ID)
	return err
}

func (s *Store) ControlReloginBatch(ctx context.Context, id int64, action, message string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	if err = tx.QueryRowContext(ctx, `SELECT state FROM relogin_batches WHERE id=?`, id).Scan(&state); err != nil {
		return err
	}
	next := ""
	switch action {
	case "pause":
		if state == "running" || state == "pausing" || state == "paused" {
			next = "pausing"
		}
	case "resume":
		if state == "paused" {
			next = "running"
		}
	case "cancel":
		if state == "running" || state == "paused" || state == "pausing" || state == "canceling" {
			next = "canceling"
		}
	}
	if next == "" {
		return ErrBatchConflict
	}
	if next == "canceling" {
		if _, err = tx.ExecContext(ctx, `UPDATE relogin_batch_items SET state='canceled',data=json_insert(json_set(data,'$.stage','canceled','$.message','已取消，未开始处理'),'$.events[#]',json_object('at',unixepoch()*1000,'stage','canceled','message','已取消，未开始处理')) WHERE batch_id=? AND state IN ('queued','waiting')`, id); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE relogin_batches SET state=?,message=?,updated_at=? WHERE id=?`, next, message, time.Now().UnixMilli(), id); err != nil {
		return err
	}
	return tx.Commit()
}

// Reconcile active items before dispatch. A restart never replays a running login.
func (s *Store) NextReloginBatchItem(ctx context.Context) (ReloginBatchItem, bool, error) {
	var id, batchID int64
	var raw, state string
	err := s.db.QueryRowContext(ctx, `SELECT i.id,i.batch_id,i.state,i.data FROM relogin_batch_items i JOIN relogin_batches b ON b.id=i.batch_id
 WHERE i.state IN ('running','delivering') OR (i.state='queued' AND b.state='running')
 ORDER BY CASE WHEN i.state='queued' THEN 1 ELSE 0 END,i.id LIMIT 1`).Scan(&id, &batchID, &state, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ReloginBatchItem{}, false, nil
	}
	if err != nil {
		return ReloginBatchItem{}, false, err
	}
	var i ReloginBatchItem
	if err = json.Unmarshal([]byte(raw), &i); err != nil {
		return i, false, err
	}
	i.ID, i.BatchID, i.State = id, batchID, state
	if state == "queued" {
		r, e := s.db.ExecContext(ctx, `UPDATE relogin_batch_items SET state='running' WHERE id=? AND state='queued' AND EXISTS(SELECT 1 FROM relogin_batches WHERE id=? AND state='running')`, id, batchID)
		if e != nil {
			return i, false, e
		}
		n, e := r.RowsAffected()
		if e != nil || n != 1 {
			return i, false, e
		}
	}
	return i, true, nil
}

func (s *Store) SettleReloginBatches(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE relogin_batches SET state=CASE
 WHEN state='canceling' THEN 'canceled'
 WHEN EXISTS(SELECT 1 FROM relogin_batch_items i WHERE i.batch_id=relogin_batches.id AND i.state IN ('queued','waiting')) THEN 'paused'
 ELSE 'completed' END,updated_at=?
 WHERE state IN ('running','pausing','canceling') AND NOT EXISTS(SELECT 1 FROM relogin_batch_items i WHERE i.batch_id=relogin_batches.id AND i.state IN ('running','delivering'))
 AND (state<>'running' OR NOT EXISTS(SELECT 1 FROM relogin_batch_items i WHERE i.batch_id=relogin_batches.id AND i.state IN ('queued','waiting')))`, time.Now().UnixMilli())
	return err
}

func (s *Store) ReloginAttemptEvidence(ctx context.Context, i ReloginBatchItem) (string, string, int64, error) {
	if i.AttemptID == 0 {
		return "", "", 0, nil
	}
	var state, code string
	var deliveryID int64
	err := s.db.QueryRowContext(ctx, `SELECT status,COALESCE(error_code,'') FROM login_attempts WHERE id=? AND account_id=?`, i.AttemptID, i.AccountID).Scan(&state, &code)
	if err != nil {
		return "", "", 0, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT id FROM account_deliveries WHERE account_id=? AND credential_version=? AND destination_key=? ORDER BY id DESC LIMIT 1`, i.AccountID, i.AttemptID, i.Binding.Destination).Scan(&deliveryID)
	if errors.Is(err, sql.ErrNoRows) {
		var other bool
		err = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_deliveries WHERE account_id=? AND credential_version=?)`, i.AccountID, i.AttemptID).Scan(&other)
		if err == nil && other {
			err = ErrReloginReceiptMismatch
		}
	}
	return state, code, deliveryID, err
}

// Compatibility endpoint schedules readback without starting another login.
func (s *Store) ReconcileReloginBatch(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE relogin_batch_items SET data=json_set(data,'$.review_after',0) WHERE batch_id=? AND state='review'`, id)
	return err
}

func (s *Store) LoginCredentialsRevision(ctx context.Context, id int64) (int64, error) {
	var revision int64
	err := s.db.QueryRowContext(ctx, `SELECT login_credentials_revision FROM accounts WHERE id=?`, id).Scan(&revision)
	return revision, err
}
