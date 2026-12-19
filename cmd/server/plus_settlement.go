package main

import (
	"context"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Give async usage writers time to commit before closing a frozen interval.
const plusSettlementDelay = 2 * time.Minute

func (s *sub2ImportService) runPlusSettlement() {
	defer s.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for s.ctx.Err() == nil {
		s.settleEndedPlusCosts(s.ctx, time.Now())
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *sub2ImportService) settleEndedPlusCosts(ctx context.Context, now time.Time) {
	oldest := now.AddDate(0, 0, -recentAccountCostDays)
	rows, err := s.store.ListPlusSettlements(ctx, s.destinationKey, oldest.Unix(), now.Add(-plusSettlementDelay).Unix())
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("plus settlement: storage_read=%s", storageErrorCode(err))
		}
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		purchaseStart, end := time.Unix(row.StartedAt, 0), time.Unix(row.EndedAt, 0)
		start := plusDay(end).AddDate(0, 0, 1-recentAccountCostDays)
		if purchaseStart.After(start) {
			start = purchaseStart
		}
		if start.Before(oldest) {
			continue // The full frozen interval might no longer be retained.
		}

		read, cancel := context.WithTimeout(ctx, 20*time.Second)
		usd, ok := s.readPlusSettlement(read, row.RemoteID, start, end)
		cancel()
		if !ok || row.USD != nil && ((usd == 0 && *row.USD > 0) ||
			(start.Equal(purchaseStart) && usd+1e-9 < *row.USD)) {
			continue // Keep a credible earlier reading if the new source appears incomplete.
		}
		if err := s.store.SettlePlusUsage(ctx, row, usd, now.Unix()); err != nil && ctx.Err() == nil {
			log.Printf("plus settlement: storage_write=%s", storageErrorCode(err))
		}
	}
}

func plusUsageQuery(remoteID int64, start, end time.Time) url.Values {
	return url.Values{
		"account_id": {strconv.FormatInt(remoteID, 10)},
		"timezone":   {"Asia/Shanghai"},
		"start_date": {start.In(plusZone).Format(time.DateOnly)},
		"end_date":   {end.Add(-time.Nanosecond).In(plusZone).Format(time.DateOnly)},
	}
}

func validPlusUsageCost(cost *float64) bool {
	return cost != nil && *cost >= 0 && !math.IsInf(*cost, 0)
}

// Read whole days in one aggregate and page through at most two partial days.
// The usage endpoint is independent of whether the account is still active.
func (s *sub2ImportService) readPlusSettlement(ctx context.Context, remoteID int64, start, end time.Time) (float64, bool) {
	if !start.Before(end) {
		return 0, start.Equal(end)
	}
	firstFull, endFull := plusDay(start), plusDay(end)
	if !firstFull.Equal(start) {
		firstFull = firstFull.AddDate(0, 0, 1)
	}
	if !firstFull.Before(endFull) {
		return s.readPlusBoundaryUsage(ctx, remoteID, start, end)
	}

	q := plusUsageQuery(remoteID, firstFull, endFull)
	q.Set("nocache", "true")
	var stats struct {
		Requests *int64   `json:"total_requests"`
		Cost     *float64 `json:"total_cost"`
	}
	if s.apiJSON(ctx, http.MethodGet, "/admin/usage/stats", q, &stats) != nil ||
		stats.Requests == nil || *stats.Requests < 0 || !validPlusUsageCost(stats.Cost) ||
		(*stats.Requests == 0 && *stats.Cost != 0) {
		return 0, false
	}
	first, ok := s.readPlusBoundaryUsage(ctx, remoteID, start, firstFull)
	if !ok {
		return 0, false
	}
	last, ok := s.readPlusBoundaryUsage(ctx, remoteID, endFull, end)
	return *stats.Cost + first + last, ok
}

func (s *sub2ImportService) readPlusBoundaryUsage(ctx context.Context, remoteID int64, start, end time.Time) (float64, bool) {
	if start.Equal(end) {
		return 0, true
	}
	const pageSize = 100
	q := plusUsageQuery(remoteID, start, end)
	q.Set("page_size", strconv.Itoa(pageSize))
	q.Set("sort_by", "id")
	q.Set("sort_order", "asc")
	q.Set("exact_total", "true")
	var total, seen int
	var lastID int64
	var usd float64
	for page := 1; ; page++ {
		q.Set("page", strconv.Itoa(page))
		var data struct {
			Page     int  `json:"page"`
			PageSize int  `json:"page_size"`
			Total    *int `json:"total"`
			Items    []struct {
				ID        int64     `json:"id"`
				AccountID int64     `json:"account_id"`
				CreatedAt time.Time `json:"created_at"`
				Cost      *float64  `json:"total_cost"`
			} `json:"items"`
		}
		if s.apiJSON(ctx, http.MethodGet, "/admin/usage", q, &data) != nil || data.Page != page ||
			data.PageSize != pageSize || data.Total == nil || *data.Total < 0 {
			return 0, false
		}
		if page == 1 {
			total = *data.Total
		}
		if *data.Total != total || len(data.Items) != min(pageSize, total-seen) {
			return 0, false
		}
		for _, item := range data.Items {
			if item.ID <= lastID || item.AccountID != remoteID || !validPlusUsageCost(item.Cost) ||
				item.CreatedAt.Before(plusDay(start)) || !item.CreatedAt.Before(plusDay(end.Add(-time.Nanosecond)).AddDate(0, 0, 1)) {
				return 0, false
			}
			lastID = item.ID
			if !item.CreatedAt.Before(start) && item.CreatedAt.Before(end) {
				usd += *item.Cost
			}
		}
		seen += len(data.Items)
		if seen == total {
			return usd, true
		}
	}
}
