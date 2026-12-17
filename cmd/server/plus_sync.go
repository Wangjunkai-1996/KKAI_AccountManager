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

// The account API supplies whole calendar days. Never charge an ambiguous
// first day to a reused ID, or silently slide an ended account's window.
func plusStandardUsage(row store.PlusCost, stats recentAccountCost, closing bool) (float64, bool) {
	if stats.Unknown || stats.Stale || stats.TotalStandardCost == nil || stats.readAt.IsZero() ||
		row.StartedAt <= 0 || stats.readAt.Unix() < max(row.StartedAt, row.EndedAt) {
		return 0, false
	}
	start := time.Unix(row.StartedAt, 0)
	end := stats.readAt
	if row.EndedAt > 0 {
		end = time.Unix(row.EndedAt, 0)
	}
	today := plusDay(stats.readAt)
	first := today.AddDate(0, 0, 1-recentAccountCostDays)
	last := plusDay(end)
	sameDay := last.Equal(today)
	if end.Before(start) || !sameDay && start.Before(first) {
		return 0, false // The oldest required day has already rolled out.
	}
	// After an immediate close, a later read cannot distinguish charges made
	// after cutoff. An unchanged reading from that same day is still usable.
	immediate := row.EndedAt == 0 || closing && sameDay && stats.readAt.Unix()-end.Unix() <= 30
	matchesEarlier := func(amount float64) bool {
		return row.USD != nil && row.CheckedAt >= last.Unix() && row.CheckedAt <= end.Unix() && *row.USD == amount
	}
	// Only the rolling window can legitimately lose previously recorded usage.
	credible := func(amount float64) (float64, bool) {
		if row.USD != nil && amount < *row.USD && (row.CheckedAt >= today.Unix() || !start.Before(first)) {
			return 0, false
		}
		return amount, true
	}
	total := *stats.TotalStandardCost
	if total == 0 || sameDay && (row.Exclusive || !start.After(first)) && (immediate || matchesEarlier(total)) {
		return credible(total)
	}

	var sum, owned float64
	var ambiguousEnd bool
	seen := make(map[string]bool)
	for _, item := range stats.history {
		day, err := time.ParseInLocation(time.DateOnly, item.Date, plusZone)
		if err != nil || day.Before(first) || day.After(today) || seen[item.Date] || item.Cost == nil || *item.Cost < 0 {
			return 0, false
		}
		seen[item.Date] = true
		sum += *item.Cost
		if day.Before(plusDay(start)) || day.After(last) || *item.Cost == 0 {
			continue
		}
		if day.Before(start) && !row.Exclusive {
			return 0, false
		}
		if !immediate && day.Equal(last) {
			ambiguousEnd = true
		}
		owned += *item.Cost
	}
	if math.Abs(sum-total) > total*1e-12 || ambiguousEnd && !matchesEarlier(owned) {
		return 0, false
	}
	return credible(owned)
}

func (s *sub2ImportService) savePlusCost(ctx context.Context, row store.PlusCost, stats recentAccountCost, closing bool) {
	if row.Pending || row.Settled || row.RemoteID <= 0 || row.Destination != s.destinationKey || row.CheckedAt >= stats.readAt.Unix() && row.EndedAt == 0 {
		return
	}
	if amount, ok := plusStandardUsage(row, stats, closing); ok {
		if err := s.store.SavePlusUsage(ctx, row, amount, stats.readAt.Unix()); err != nil && ctx.Err() == nil {
			log.Printf("plus costs: storage_write=%s", storageErrorCode(err))
		}
	}
}

func (s *sub2ImportService) syncPlusCost(ctx context.Context, row store.PlusCost, closing bool) {
	if !s.configured() || ctx.Err() != nil || row.Pending || row.Settled || row.RemoteID <= 0 || row.Destination != s.destinationKey {
		return
	}
	timeout := 6 * time.Second
	if row.EndedAt > 0 {
		timeout = 1500 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stats := s.readAccountCost(ctx, row.RemoteID, row.EndedAt > 0)
	s.savePlusCost(ctx, row, stats, closing)
}

func (s *sub2ImportService) checkPlusCostBeforeCleanup(ctx context.Context, task store.Sub2Import) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 3*time.Second {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	row, err := s.store.GetPlusCost(ctx, task.DestinationKey, task.AccountID)
	if err == nil && row.EndedAt > 0 && row.RemoteID == task.Sub2AccountID {
		s.syncPlusCost(ctx, row, true)
	}
}

// One low-rate reader shares the history cache and importer shutdown.
func (s *sub2ImportService) startPlusSync() {
	if !s.configured() || !s.plusEnabled.CompareAndSwap(false, true) {
		return
	}
	s.initLifecycle()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for s.ctx.Err() == nil {
			rows, err := s.store.ListPlusCosts(s.ctx, s.destinationKey)
			if err != nil && s.ctx.Err() == nil {
				log.Printf("plus costs: storage_read=%s", storageErrorCode(err))
			}
			today := plusDay(time.Now())
			first := today.AddDate(0, 0, 1-recentAccountCostDays)
			for _, row := range rows {
				if row.Pending || row.Settled || row.RemoteID <= 0 || row.EndedAt > 0 && row.EndedAt < today.Unix() && row.StartedAt < first.Unix() {
					continue
				}
				// Earlier work may have outlived this binding or a manual close.
				current, err := s.store.GetPlusCost(s.ctx, s.destinationKey, row.AccountID)
				if err != nil || current.ID != row.ID || current.RemoteID != row.RemoteID {
					continue
				}
				s.syncPlusCost(s.ctx, current, false)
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
