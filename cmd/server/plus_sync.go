package main

import (
	"context"
	"log"
	"math"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

var plusZone = time.FixedZone("Asia/Shanghai", 8*60*60)

func plusDay(at time.Time) time.Time {
	y, m, d := at.In(plusZone).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, plusZone)
}

type plusUsageDay struct {
	Date string   `json:"date"`
	Cost *float64 `json:"cost"` // Standard USD, not the account-adjusted actual_cost.
}

// The account API supplies whole calendar days for the live snapshot only.
func plusStandardUsage(row store.PlusCost, stats recentAccountCost) (float64, bool) {
	if row.EndedAt != 0 || stats.Unknown || stats.Stale || stats.TotalStandardCost == nil || stats.readAt.IsZero() ||
		row.StartedAt <= 0 || stats.readAt.Unix() < row.StartedAt {
		return 0, false
	}
	start := time.Unix(row.StartedAt, 0)
	today := plusDay(stats.readAt)
	first := today.AddDate(0, 0, 1-recentAccountCostDays)
	// Only the rolling window can legitimately lose previously recorded usage.
	credible := func(amount float64) (float64, bool) {
		if row.USD != nil && amount < *row.USD && (row.CheckedAt >= today.Unix() || !start.Before(first)) {
			return 0, false
		}
		return amount, true
	}
	total := *stats.TotalStandardCost
	if total == 0 || row.Exclusive || !start.After(first) {
		return credible(total)
	}

	var sum, owned float64
	seen := make(map[string]bool)
	for _, item := range stats.history {
		day, err := time.ParseInLocation(time.DateOnly, item.Date, plusZone)
		if err != nil || day.Before(first) || day.After(today) || seen[item.Date] || item.Cost == nil || *item.Cost < 0 {
			return 0, false
		}
		seen[item.Date] = true
		sum += *item.Cost
		if day.Before(plusDay(start)) || *item.Cost == 0 {
			continue
		}
		if day.Before(start) {
			return 0, false
		}
		owned += *item.Cost
	}
	if math.Abs(sum-total) > total*1e-12 {
		return 0, false
	}
	return credible(owned)
}

func (s *sub2ImportService) savePlusCost(ctx context.Context, row store.PlusCost, stats recentAccountCost) {
	if row.EndedAt != 0 || row.Pending || row.Settled || row.RemoteID <= 0 || row.Destination != s.destinationKey || row.CheckedAt >= stats.readAt.Unix() {
		return
	}
	if amount, ok := plusStandardUsage(row, stats); ok {
		if err := s.store.SavePlusUsage(ctx, row, amount, stats.readAt.Unix()); err != nil && ctx.Err() == nil {
			log.Printf("plus costs: storage_write=%s", storageErrorCode(err))
		}
	}
}

func (s *sub2ImportService) syncPlusCost(ctx context.Context, row store.PlusCost) {
	if !s.configured() || ctx.Err() != nil || row.EndedAt != 0 || row.Pending || row.Settled || row.RemoteID <= 0 || row.Destination != s.destinationKey {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	s.savePlusCost(ctx, row, s.readAccountCost(ctx, row.RemoteID, false))
}

// One low-rate reader shares the history cache and importer shutdown.
func (s *sub2ImportService) startPlusSync() {
	if !s.configured() || !s.plusEnabled.CompareAndSwap(false, true) {
		return
	}
	s.initLifecycle()
	s.wg.Add(2)
	go s.runPlusSettlement()
	go func() {
		defer s.wg.Done()
		for s.ctx.Err() == nil {
			rows, err := s.store.ListPlusCosts(s.ctx, s.destinationKey)
			if err != nil && s.ctx.Err() == nil {
				log.Printf("plus costs: storage_read=%s", storageErrorCode(err))
			}
			for _, row := range rows {
				if row.EndedAt != 0 || row.Pending || row.Settled || row.RemoteID <= 0 {
					continue
				}
				// Earlier work may have outlived this binding or a manual close.
				current, err := s.store.GetPlusCost(s.ctx, s.destinationKey, row.AccountID)
				if err != nil || current.ID != row.ID || current.RemoteID != row.RemoteID {
					continue
				}
				s.syncPlusCost(s.ctx, current)
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(300 * time.Millisecond):
				}
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(10 * time.Minute):
			}
		}
	}()
}
