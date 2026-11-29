package main

import (
	"context"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
	"testing"
)

func TestWorkspaceAvailabilityPauseOnlyOriginalBinding(t *testing.T) {
	for _, scenario := range []string{"pause", "manual_pause", "changed_identity", "changed_version"} {
		t.Run(scenario, func(t *testing.T) {
			f := newRecoveryFixture(t, scenario != "manual_pause")
			ctx := context.Background()
			binding, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := f.store.StartAttempt(ctx, f.account.Email)
			if err != nil {
				t.Fatal(err)
			}
			if err = f.store.FinishAttempt(ctx, attempt.ID, false, nil, &store.Failure{Stage: "oauth", Code: "payment_required", Message: "workspace unavailable"}); err != nil {
				t.Fatal(err)
			}
			attempt.Release()

			if scenario == "changed_identity" {
				f.detailEmail = "someone-else@example.test"
			}
			if scenario == "changed_version" {
				if _, err = f.db.Exec(`UPDATE sub2_imports SET operation_id='new-operation' WHERE id=?`, binding.ID); err != nil {
					t.Fatal(err)
				}
			}
			s := newPlanConfirmationService(f.store, f.service)
			defer s.Stop()
			if err = s.pauseWorkspaceBindings(); err != nil {
				t.Fatal(err)
			}
			calls := len(f.methods)
			if err = s.pauseWorkspaceBindings(); err != nil {
				t.Fatal(err)
			}
			if len(f.methods) != calls {
				t.Fatal("pause intent replayed remote requests")
			}
			var code string
			if err = f.db.QueryRow(`SELECT code FROM account_lifecycle_events WHERE source='workspace_pause'`).Scan(&code); err != nil {
				t.Fatal(err)
			}
			expected := map[string]string{"pause": "paused", "manual_pause": "already_paused", "changed_identity": "identity_changed", "changed_version": "version_changed"}[scenario]
			if code != expected {
				t.Fatalf("code=%s want=%s", code, expected)
			}
			if f.loginCalls != 0 || f.applyCalls != 0 || f.refreshCalls != 0 {
				t.Fatal("pause consumer obtained unrelated authority")
			}
			if scenario == "pause" && f.schedule {
				t.Fatal("workspace remained scheduled")
			}
			if scenario == "manual_pause" && len(f.events) != 0 {
				t.Fatal("operator pause was mutated")
			}
		})
	}
}

func TestWorkspaceAvailabilityBlocksQueuedPaidWork(t *testing.T) {
	f := newRecoveryFixture(t, true)
	ctx := context.Background()
	attempt, err := f.store.StartAttempt(ctx, f.account.Email)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.FinishAttempt(ctx, attempt.ID, false, nil, &store.Failure{Stage: "oauth", Code: "subscription_expired"}); err != nil {
		t.Fatal(err)
	}
	attempt.Release()
	f.service.process(f.task)
	if f.loginCalls != 0 || f.applyCalls != 0 || len(f.methods) != 0 {
		t.Fatalf("queued paid work ignored new workspace evidence: %v", f.methods)
	}
}
