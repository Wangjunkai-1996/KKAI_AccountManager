package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// This endpoint reads only the local ledger. Viewing it must not refresh a
// remote account or change the cut-off of an archived usage snapshot.
func (s *sub2ImportService) handlePlusCosts(w http.ResponseWriter, r *http.Request) {
	if s == nil || s.store == nil {
		checkAPIError(w, 503, "history_unavailable", "成本记录暂不可用")
		return
	}
	if !validQuery(r) {
		checkAPIError(w, 400, "invalid_request", "不支持查询参数")
		return
	}
	switch r.Method {
	case http.MethodGet:
		rows, err := s.store.ListPlusCosts(r.Context(), s.destinationKey)
		if err != nil {
			checkAPIError(w, 500, "read_failed", "无法读取 Plus 成本记录")
			return
		}
		s.markStalePlusCosts(rows, time.Now())
		respondJSON(w, map[string]any{"success": true, "records": rows})
	case http.MethodPost:
		s.updatePlusCosts(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		checkAPIError(w, 405, "method_not_allowed", "仅支持 GET 和 POST")
	}
}

// Preserve the last amount for inspection, but stop presenting it as current
// after a failed read, a window change, or several missed background updates.
func (s *sub2ImportService) markStalePlusCosts(rows []store.PlusCost, now time.Time) {
	cutoff := max(plusDay(now).Unix(), now.Add(-30*time.Minute).Unix())
	s.costMu.Lock()
	defer s.costMu.Unlock()
	for i := range rows {
		r := &rows[i]
		if r.Settled || r.Pending || r.Review {
			continue
		}
		entry, cached := s.costCache[r.RemoteID]
		last := entry.stats
		// An ordinary cost read can succeed while the ledger rejects the
		// newer standard amount (e.g. a same-day drop or ambiguous history).
		unverified := cached && (last.Stale || last.Unknown || last.readAt.IsZero() || last.readAt.Unix() > r.CheckedAt)
		r.Review = r.CheckedAt < cutoff || unverified || !s.configured()
	}
}

func (s *sub2ImportService) updatePlusCosts(w http.ResponseWriter, r *http.Request) {
	body, ok := confirmationBody(w, r, "action", "batch_id", "price_fen", "ids", "id", "reason", "purchased", "refund_fen")
	if !ok {
		return
	}
	invalid := func() {
		checkAPIError(w, 400, "invalid_request", "请核对成本记录的操作、批次、金额和结束原因")
	}
	var action string
	if len(body) != 3 || json.Unmarshal(body["action"], &action) != nil {
		invalid()
		return
	}
	ctx := r.Context()
	var err error
	switch action {
	case "price", "group":
		var batch store.PlusBatchInput
		if json.Unmarshal(body["price_fen"], &batch.PriceFen) != nil || batch.PriceFen == nil {
			invalid()
			return
		}
		if action == "price" {
			if json.Unmarshal(body["batch_id"], &batch.BatchID) != nil {
				invalid()
				return
			}
			err = s.store.SetPlusPrice(ctx, batch.BatchID, *batch.PriceFen)
		} else {
			var ids []int64
			if json.Unmarshal(body["ids"], &ids) != nil || len(ids) == 0 || len(ids) > 500 {
				invalid()
				return
			}
			seen := make(map[int64]bool, len(ids))
			for _, id := range ids {
				if id <= 0 || seen[id] {
					invalid()
					return
				}
				seen[id] = true
			}
			key, keyErr := newOperationID()
			if keyErr != nil {
				checkAPIError(w, 500, "batch_failed", "无法创建批次")
				return
			}
			batch.BatchID = "backfill-" + key
			err = s.store.GroupPlusCosts(ctx, ids, batch.BatchID, *batch.PriceFen)
		}
	case "resolve", "end", "refund":
		var id int64
		if json.Unmarshal(body["id"], &id) != nil || id <= 0 {
			invalid()
			return
		}
		if action == "refund" {
			var fen *int64
			if json.Unmarshal(body["refund_fen"], &fen) != nil || fen == nil {
				invalid()
				return
			}
			err = s.store.SetPlusRefund(ctx, id, *fen)
			break
		}
		if action == "resolve" {
			var purchased *bool
			if json.Unmarshal(body["purchased"], &purchased) != nil || purchased == nil {
				invalid()
				return
			}
			err = s.store.ResolvePlusPurchase(ctx, id, *purchased)
			break
		}
		var reason string
		if json.Unmarshal(body["reason"], &reason) != nil {
			invalid()
			return
		}
		var ended store.PlusCost
		ended, err = s.store.EndPlusCost(ctx, id, reason)
		if err == nil && s.configured() {
			// Ending tracking is local and durable even if the final read fails.
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			if row, e := s.store.GetPlusCost(final, s.destinationKey, ended.AccountID); e == nil && row.ID == id {
				s.syncPlusCost(final, row, true)
			}
		}
	default:
		invalid()
		return
	}
	switch {
	case err == nil:
		respondJSON(w, map[string]bool{"success": true})
	case errors.Is(err, store.ErrInvalidPlusCost):
		invalid()
	case errors.Is(err, store.ErrPlusPriceBelowRefund):
		checkAPIError(w, 409, "price_below_refund", err.Error())
	case action == "refund" && errors.Is(err, store.ErrAccountBusy):
		checkAPIError(w, 409, "refund_conflict", "请刷新核对成本记录。仅已结束且已确认购入的付费账号可登记退款，退款金额不能超过购入价。")
	case errors.Is(err, store.ErrAccountNotFound):
		checkAPIError(w, 404, "not_found", "找不到该成本记录或批次")
	case errors.Is(err, store.ErrAccountBusy):
		checkAPIError(w, 409, "conflict", "成本记录已变化，请刷新后重试")
	default:
		checkAPIError(w, 500, "write_failed", "无法保存成本记录，请刷新后核对")
	}
}
