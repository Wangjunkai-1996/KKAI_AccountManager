package main

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// A zero-value gate works for HTTP handlers and supports shutdown while the
// single background scheduler waits for a manual operation to finish.
type deliveryGate struct {
	once sync.Once
	busy chan struct{}
}

func (g *deliveryGate) init() { g.once.Do(func() { g.busy = make(chan struct{}, 1) }) }
func (g *deliveryGate) TryLock() bool {
	g.init()
	select {
	case g.busy <- struct{}{}:
		return true
	default:
		return false
	}
}
func (g *deliveryGate) LockContext(ctx context.Context) bool {
	g.init()
	if ctx.Err() != nil {
		return false
	}
	select {
	case g.busy <- struct{}{}:
		if ctx.Err() == nil {
			return true
		}
		g.Unlock()
		return false
	case <-ctx.Done():
		return false
	}
}
func (g *deliveryGate) Unlock() { <-g.busy }

type deliveryScheduler struct {
	next       int
	after      [3]int64
	ceiling    [3]int64
	cooldown   [3]time.Time
	gateWaits  atomic.Int64
	gateWaitMS atomic.Int64
}

type deliverySchedulerMetrics struct {
	GateWaits  int64 `json:"gate_waits"`
	GateWaitMS int64 `json:"gate_wait_ms"`
}

func (s *sub2ImportService) deliveryMetrics() *deliverySchedulerMetrics {
	if s == nil {
		return nil
	}
	return &deliverySchedulerMetrics{GateWaits: s.scheduler.gateWaits.Load(), GateWaitMS: s.scheduler.gateWaitMS.Load()}
}

func (s *sub2ImportService) notifyDelivery() {
	if s == nil {
		return
	}
	s.initLifecycle()
	select {
	case s.deliveryWake <- struct{}{}:
	default:
	}
}

// Round robin across delivery, legacy import and cleanup. Each turn holds the
// shared gate for at most one remote operation, then hands it back to HTTP.
func (s *sub2ImportService) nextDeliveryWork(ctx context.Context) bool {
	if !s.configured() || ctx.Err() != nil {
		return false
	}
	started := time.Now()
	if !s.workerMu.TryLock() {
		s.scheduler.gateWaits.Add(1)
		if !s.workerMu.LockContext(ctx) {
			return false
		}
		s.scheduler.gateWaitMS.Add(time.Since(started).Milliseconds())
	}
	defer s.workerMu.Unlock()
	for n := 0; n < 3; n++ {
		kind := s.scheduler.next
		s.scheduler.next = (kind + 1) % 3
		if ctx.Err() != nil {
			return false
		}
		if kind != 2 && s.delivery != nil && s.delivery.recovery != nil && s.delivery.recovery.paused.Load() {
			continue
		}
		if time.Now().Before(s.scheduler.cooldown[kind]) {
			continue
		}
		progress, err := s.deliveryTurn(ctx, kind)
		if err != nil {
			log.Printf("delivery scheduler: class=%d storage_read=%s", kind, storageErrorCode(err))
			if s.delivery != nil && s.delivery.recovery != nil {
				s.delivery.recovery.stopRecoveryRead(0, err)
			}
			return false
		}
		if progress {
			return true
		}
		if kind != 2 && s.delivery != nil && s.delivery.recovery != nil && s.delivery.recovery.paused.Load() {
			return false
		}
	}
	return false
}

func (s *sub2ImportService) deliveryTurn(parent context.Context, kind int) (bool, error) {
	ctx, cancel := context.WithTimeout(parent, 90*time.Second)
	defer cancel()
	after := &s.scheduler.after[kind]
	ceiling := &s.scheduler.ceiling[kind]
	if *ceiling == 0 || *after >= *ceiling {
		*after = 0
		var err error
		*ceiling, err = s.store.DeliveryWorkHighWatermark(ctx, s.destinationKey, kind == 0)
		if err != nil {
			return false, err
		}
	}
	if kind == 0 {
		if s.delivery == nil || s.delivery.ctx.Err() != nil {
			return false, nil
		}
		tasks, err := s.store.ListDueAccountDeliveriesAfter(ctx, time.Now(), s.destinationKey, *after, *ceiling, 32)
		if err != nil {
			return false, err
		}
		if len(tasks) == 0 {
			*after = 0
			*ceiling = 0
			return false, nil
		}
		for _, task := range tasks {
			if ctx.Err() != nil || s.delivery.recovery == nil || s.delivery.recovery.paused.Load() {
				return false, nil
			}
			*after = task.ID
			if s.delivery.process(ctx, task) {
				return true, nil
			}
		}
		return false, nil
	}
	tasks, err := s.store.ListLegacyDeliveryWork(ctx, s.destinationKey, kind == 2, *after, *ceiling, 32)
	if err != nil {
		return false, err
	}
	if len(tasks) == 0 {
		*after = 0
		*ceiling = 0
		return false, nil
	}
	for _, task := range tasks {
		*after = task.ID
		lease, err := s.store.AcquireAccountRecovery(ctx, task.AccountID)
		if errors.Is(err, store.ErrAccountBusy) || errors.Is(err, store.ErrAccountNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if kind == 2 {
			if err = s.deleteDeletedAccountWithLease(ctx, lease, task.AccountID, task.CredentialVersion, task); err != nil {
				s.markSub2CleanupPending(ctx, task, err)
			}
		} else {
			err = s.processQueued(ctx, task)
		}
		lease.Release()
		// An unchanged legacy row or a failed request waits for the fallback
		// scan instead of spinning. The cursor still advances past that row.
		if err != nil {
			s.scheduler.cooldown[kind] = time.Now().Add(2 * time.Second)
		}
		return true, nil
	}
	return false, nil
}
