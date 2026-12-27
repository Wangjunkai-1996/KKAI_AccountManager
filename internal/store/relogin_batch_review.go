package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

func (s *Store) NextReloginReview(ctx context.Context) (ReloginBatchItem, bool, error) {
	var i ReloginBatchItem
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT id,batch_id,data FROM relogin_batch_items
 WHERE state='review' AND COALESCE(json_extract(data,'$.review_after'),0)<=?
 ORDER BY COALESCE(json_extract(data,'$.review_after'),0),id LIMIT 1`, time.Now().UnixMilli()).Scan(&i.ID, &i.BatchID, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return i, false, nil
	}
	if err != nil {
		return i, false, err
	}
	id, batch := i.ID, i.BatchID
	if err = json.Unmarshal([]byte(raw), &i); err != nil {
		return i, false, err
	}
	i.ID, i.BatchID, i.State = id, batch, "review"
	return i, true, nil
}

// Admission and promotion share the database transaction and the active-account
// unique index. A paused or canceled batch can never acquire an execution slot.
func (s *Store) AdvanceWaitingReloginItems(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT i.id,i.data,COALESCE(p.state,'missing')
 FROM relogin_batch_items i JOIN relogin_batches b ON b.id=i.batch_id
 LEFT JOIN relogin_batch_items p ON p.id=json_extract(i.data,'$.waiting_for') AND p.account_id=i.account_id
 WHERE i.state='waiting' AND b.state='running'
 AND COALESCE(p.state,'missing') NOT IN ('queued','running','delivering','review','waiting')
 AND NOT EXISTS(SELECT 1 FROM relogin_batch_items a WHERE a.account_id=i.account_id AND a.state IN ('queued','running','delivering','review'))
 ORDER BY i.id LIMIT 50`)
	if err != nil {
		return err
	}
	type candidate struct {
		id         int64
		raw, prior string
	}
	var list []candidate
	for rows.Next() {
		var v candidate
		if err = rows.Scan(&v.id, &v.raw, &v.prior); err != nil {
			rows.Close()
			return err
		}
		list = append(list, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, v := range list {
		var i ReloginBatchItem
		if err = json.Unmarshal([]byte(v.raw), &i); err != nil {
			return err
		}
		i.State = "queued"
		message := "原任务已结案，自动继续本批次"
		if v.prior == "success" {
			i.State = "blocked"
			i.Code = "prior_succeeded"
			message = "原任务已恢复成功，本批未重复登录"
		} else if v.prior == "missing" {
			i.State = "blocked"
			i.Code = "prior_missing"
			message = "原任务记录缺失，本项未执行"
		}
		i.Event(i.State, message)
		raw, e := json.Marshal(i)
		if e != nil {
			return e
		}
		if _, err = tx.ExecContext(ctx, "UPDATE relogin_batch_items SET state=?,data=? WHERE id=? AND state='waiting'", i.State, string(raw), v.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
