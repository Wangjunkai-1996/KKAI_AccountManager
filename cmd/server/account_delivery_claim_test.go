package main

import (
	"context"
	"testing"
)

func TestAccountDeliveryClaimDiagnostic(t *testing.T) {
	for _, reason := range []string{"account_busy", "binding_not_found", "storage_read_failed", "stale_revision"} {
		t.Run(reason, func(t *testing.T) {
			f, service, task := newBoundDeliveryFixture(t)
			ctx := context.Background()
			switch reason {
			case "account_busy":
				lease, err := f.store.AcquireAccountRecovery(ctx, task.AccountID)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
			case "binding_not_found":
				if _, err := f.db.Exec("DELETE FROM sub2_imports WHERE id=?", task.OriginalBindingID); err != nil {
					t.Fatal(err)
				}
			case "storage_read_failed":
				if _, err := f.db.Exec("ALTER TABLE sub2_imports RENAME COLUMN linked_remote_operation TO omitted_fixture_column"); err != nil {
					t.Fatal(err)
				}
			case "stale_revision":
				if _, err := f.db.Exec("UPDATE account_deliveries SET intent_revision=intent_revision+1 WHERE id=?", task.ID); err != nil {
					t.Fatal(err)
				}
			}
			service.process(ctx, task)
			current, err := f.store.GetAccountDelivery(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(f.methods) != 0 || current.RecoveryTaskID != 0 {
				t.Fatalf("claim issued remote calls %v or handed off to %d", f.methods, current.RecoveryTaskID)
			}
			if reason == "stale_revision" {
				if current.FirstClaimedAt != nil || current.ErrorCode != "" || current.State != "queued" {
					t.Fatalf("stale claim modified the current revision: %+v", current)
				}
				return
			}
			if current.ErrorCode != reason || current.FirstClaimedAt == nil {
				t.Fatalf("claim reason=%q first_claimed_at=%v", current.ErrorCode, current.FirstClaimedAt)
			}
			if reason == "account_busy" && (current.LastError != "" || current.AccountBusyCount != 1 || current.State != "queued") {
				t.Fatalf("account wait became a failure: %+v", current)
			}
			if got := f.service.paused.Load(); got != (reason == "storage_read_failed") {
				t.Fatalf("storage circuit paused=%t for %s", got, reason)
			}
		})
	}
}
