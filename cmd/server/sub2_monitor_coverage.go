package main

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type monitorScanCycle struct {
	Targets   int `json:"targets"`
	Attempted int `json:"attempted"`
	Fresh     int `json:"fresh"`
	Changed   int `json:"changed"`
}

// Only the scan owner changes the cursor. API readers receive a value copy.
type monitorScanCursor struct {
	pending []store.Sub2Import
	cycle   monitorScanCycle
}

func (s *sub2RecoveryService) readMonitorStatuses(ctx context.Context, report *monitorScanResult) (map[int64]sub2AccountStatus, error) {
	accounts, err := s.store.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	imports, err := s.store.ListSub2ImportStatuses(ctx)
	if err != nil {
		return nil, err
	}
	bindings := make(map[int64]store.Sub2Import)
	for _, b := range imports {
		if b.DestinationKey == s.sub2.destinationKey && !s.sub2.vm2.managed(b.AccountID) {
			bindings[b.AccountID] = b
		}
	}
	byID := make(map[int64]store.Account, len(accounts))
	var discover []store.Account
	for _, a := range accounts {
		if s.sub2.vm2.managed(a.ID) {
			continue
		}
		byID[a.ID] = a
		if a.Sub2EligibilityError() != nil || !store.IsSub2PaidPlan(a.PlanType) {
			continue
		}
		if _, bound := bindings[a.ID]; bound {
			continue
		}
		missing, err := s.store.Sub2AccountMissing(ctx, s.sub2.destinationKey, a.ID)
		if err != nil {
			return nil, err
		}
		if !missing {
			discover = append(discover, a)
		}
	}
	s.pruneTempCleanupRetries(byID, bindings)
	var observationErr error
	if len(discover) > 0 {
		// Discovery has its own budget, so an unavailable list cannot consume the
		// detail-read budget of accounts that are already bound.
		discoveryCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		candidates, listErr := s.sub2.listOAuthAccounts(discoveryCtx)
		if listErr != nil {
			observationErr = errMonitorDiscoveryIncomplete
		} else {
			for _, a := range discover {
				b, linkErr := s.sub2.linkExistingAccount(discoveryCtx, a, candidates)
				if linkErr != nil {
					observationErr = errMonitorDiscoveryIncomplete
				}
				if b.ID > 0 {
					bindings[a.ID] = b
				}
				if discoveryCtx.Err() != nil {
					observationErr = errMonitorDiscoveryIncomplete
					break
				}
			}
		}
		cancel()
	}
	cursor := &s.scanCursor
	if len(cursor.pending) == 0 {
		for id, b := range bindings {
			a, exists := byID[id]
			if exists && a.Sub2EligibilityError() == nil && store.IsSub2PaidPlan(a.PlanType) && b.State == "imported" && b.Sub2AccountID > 0 {
				cursor.pending = append(cursor.pending, b)
			}
		}
		sort.Slice(cursor.pending, func(i, j int) bool { return cursor.pending[i].ID < cursor.pending[j].ID })
		cursor.cycle = monitorScanCycle{Targets: len(cursor.pending)}
	}
	targets, fresh, unknown, changed := len(cursor.pending), 0, 0, 0
	statuses := make(map[int64]sub2AccountStatus, targets)
	readCtx, cancel := context.WithTimeout(withSub2StatusFresh(ctx), 10*time.Second)
	defer cancel()
	jobs := make(chan store.Sub2Import)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 8 && i < targets; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range jobs {
				a, exists := byID[b.AccountID]
				var status sub2AccountStatus
				if !exists || a.Sub2EligibilityError() != nil || !store.IsSub2PaidPlan(a.PlanType) {
					status.bindingChanged = true
				} else {
					status = s.sub2.readSub2AccountStatus(readCtx, b.Sub2AccountID, time.Now().UTC(), &b, a)
					status.Imported = !status.confirmedMissing && !status.bindingChanged
					if status.Imported {
						status.AssociationStatus = "imported"
						if strings.HasPrefix(b.OperationID, "linked-") {
							status.AssociationStatus = "linked"
						}
					}
					if tempCleanupStatusCandidate(status) {
						candidate := newTempCleanupCandidate(b, a)
						status.tempCandidate = &candidate
					}
				}
				mu.Lock()
				statuses[b.AccountID] = status
				switch {
				case status.bindingChanged:
					changed++
				case status.confirmedMissing || status.Exists && !status.Unknown && !status.Stale && status.Status != "" && status.Schedulable != nil:
					fresh++
				default:
					unknown++
				}
				if status.storageFailed {
					observationErr = errors.New("读取或保存 Sub2 绑定失败")
				}
				mu.Unlock()
			}
		}()
	}
send:
	for len(cursor.pending) > 0 && s.autoRecovery.Load() && !s.paused.Load() && readCtx.Err() == nil {
		select {
		case jobs <- cursor.pending[0]:
			cursor.pending[0] = store.Sub2Import{}
			cursor.pending = cursor.pending[1:]
		case <-readCtx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()
	unattempted := len(cursor.pending)
	cursor.cycle.Attempted += targets - unattempted
	cursor.cycle.Fresh += fresh
	cursor.cycle.Changed += changed
	cycle := cursor.cycle
	report.cycle = &cycle
	report.Targets, report.Fresh, report.Unknown = &targets, &fresh, &unknown
	report.Unattempted, report.Changed = &unattempted, &changed
	return statuses, observationErr
}
