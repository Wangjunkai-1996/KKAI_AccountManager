package main

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestOldestDueDeliveryWait(t *testing.T) {
	now := time.Unix(10_000, 0)
	early := now.Add(-time.Hour)
	retry := now.Add(-5 * time.Second)
	future := now.Add(time.Hour)
	tasks := map[int64]store.AccountDelivery{
		1: {State: "canceled", CreatedAt: early},
		2: {State: "queued", CreatedAt: now.Add(-time.Second)},
		3: {State: "retry_wait", CreatedAt: early, NextRetryAt: &retry},
		4: {State: "retry_wait", CreatedAt: early, NextRetryAt: &future},
		5: {State: "queued", CreatedAt: early, BlockedReason: "paused"},
		6: {State: "checking", CreatedAt: early, RecoveryTaskID: 3},
		7: {State: "requires_action", CreatedAt: early, ManualAction: "repair"},
	}
	if got := oldestDueDeliveryWait(tasks, true, now); got == nil || *got != 5000 {
		t.Fatalf("oldest wait = %v, want 5000ms for due retry", got)
	}
	if got := oldestDueDeliveryWait(nil, true, now); got == nil || *got != 0 {
		t.Fatal("empty queue should report zero")
	}
	if oldestDueDeliveryWait(tasks, false, now) != nil {
		t.Fatal("unconfigured destination exposed a queue measurement")
	}
}
