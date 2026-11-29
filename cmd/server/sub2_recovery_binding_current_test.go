package main

import (
	"context"
	"errors"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestRecoveryBindingCurrentOperationSurvivesRecheck(t *testing.T) {
	for _, tc := range []struct{ name, local, remote string }{
		{"native import", "old-import", "current-import"},
		{"legacy link with marker", "linked-legacy", "external-import"},
		{"legacy link without marker", "linked-legacy", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRecoveryFixture(t, true)
			if _, err := f.db.Exec("UPDATE account_recovery_tasks SET binding_snapshot=NULL,result_credential_attempt_id=source_credential_attempt_id WHERE id=?", f.task.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec("UPDATE sub2_imports SET operation_id=?,linked_remote_operation=NULL WHERE account_id=?", tc.local, f.account.ID); err != nil {
				t.Fatal(err)
			}
			parent := f.state(t)
			binding, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			extra := map[string]any{}
			marker := map[string]any{"source_account_id": float64(f.account.ID), "operation_id": tc.remote}
			if tc.remote != "" {
				extra["kkai_auth_import"] = marker
			}
			detail := map[string]any{
				"id": float64(binding.Sub2AccountID), "platform": "openai", "type": "oauth",
				"credentials": map[string]any{"email": f.account.Email}, "extra": extra,
			}
			if err := f.service.verifyTaskBinding(ctx, parent, f.account, binding, detail); err != nil {
				t.Fatalf("verify first observation: %v", err)
			}
			frozen := f.state(t).BindingSnapshot
			if frozen == nil || frozen.OperationID != tc.local || frozen.RemoteOperation == nil || *frozen.RemoteOperation != tc.remote {
				t.Fatalf("unexpected frozen parent binding: %+v", frozen)
			}
			marker["operation_id"] = "replacement"
			extra["kkai_auth_import"] = marker
			if err := f.service.verifyTaskBinding(ctx, parent, f.account, binding, detail); !errors.Is(err, store.ErrRecoveryBindingChanged) {
				t.Fatalf("changed remote operation accepted: %v", err)
			}
			if _, err := f.store.UpdateAccountRecoveryTask(ctx, parent.ID, store.RecoveryCompleted, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec("UPDATE account_recovery_rechecks SET state='checking' WHERE task_id=?", parent.ID); err != nil {
				t.Fatal(err)
			}
			child, err := f.store.QueueAccountRecoveryFromRecheck(ctx, parent.ID)
			if err != nil {
				t.Fatal(err)
			}
			if child.BindingSnapshot == nil || child.BindingSnapshot.RemoteOperation == nil || *child.BindingSnapshot.RemoteOperation != tc.remote {
				t.Fatalf("recheck lost the frozen remote operation: %+v", child.BindingSnapshot)
			}
			if err := f.service.verifyTaskBinding(ctx, child, f.account, binding, detail); !errors.Is(err, store.ErrRecoveryBindingChanged) {
				t.Fatalf("recheck accepted replacement: %v", err)
			}
		})
	}
}

func TestRecoveryBindingCurrentApplyChecksPersistedTarget(t *testing.T) {
	for _, change := range []string{"same row replaced", "ambiguous remote owner"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			f := newRecoveryFixture(t, true)
			if _, err := f.db.Exec("UPDATE account_recovery_tasks SET binding_snapshot=NULL,result_credential_attempt_id=source_credential_attempt_id,state='applying_credentials' WHERE id=?", f.task.ID); err != nil {
				t.Fatal(err)
			}
			stale := f.state(t)
			if stale.BindingSnapshot != nil {
				t.Fatal("expected legacy task before adoption")
			}
			binding, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.store.ValidateRecoveryBinding(ctx, stale, binding, "current-operation"); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "same row replaced":
				if _, err := f.db.Exec("UPDATE sub2_imports SET operation_id='replacement' WHERE id=?", binding.ID); err != nil {
					t.Fatal(err)
				}
				binding, err = f.store.GetSub2Import(ctx, "fixture", f.account.ID)
			case "ambiguous remote owner":
				other, err := f.store.UpsertCredentials(ctx, store.Credentials{Email: "other@example.test", Password: "fixture"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.store.LinkSub2Account(ctx, "fixture", other.ID, binding.Sub2AccountID, "linked-second-owner"); err != nil {
					t.Fatal(err)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			started, err := f.store.StartRecoveryApply(ctx, stale, binding)
			if started || !errors.Is(err, store.ErrRecoveryBindingChanged) {
				t.Fatalf("apply started=%v, err=%v", started, err)
			}
			if version := f.state(t).ApplyDispatchedVersion; version != 0 {
				t.Fatalf("rejected apply recorded credential version %d", version)
			}
		})
	}
}

func TestRecoveryBindingCurrentLegacyDestination(t *testing.T) {
	for _, tc := range []struct{ name, alternate string }{{"unique", ""}, {"ambiguous", "other-destination"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRecoveryFixture(t, true)
			if _, err := f.db.Exec("UPDATE account_recovery_tasks SET destination_key='',binding_snapshot=NULL WHERE id=?", f.task.ID); err != nil {
				t.Fatal(err)
			}
			binding, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.alternate != "" {
				if _, err := f.store.LinkSub2Account(ctx, tc.alternate, f.account.ID, binding.Sub2AccountID, "linked-other-destination"); err != nil {
					t.Fatal(err)
				}
			}
			err = f.store.ValidateRecoveryBinding(ctx, f.state(t), binding, "current-operation")
			adopted := f.state(t)
			if tc.alternate != "" {
				if !errors.Is(err, store.ErrRecoveryBindingChanged) || adopted.DestinationKey != "" || adopted.BindingSnapshot != nil {
					t.Fatalf("ambiguous target adopted: destination=%q, err=%v", adopted.DestinationKey, err)
				}
			} else if err != nil || adopted.DestinationKey != binding.DestinationKey || adopted.BindingSnapshot == nil || adopted.BindingSnapshot.BindingID != binding.ID {
				t.Fatalf("unique target not adopted: destination=%q, err=%v", adopted.DestinationKey, err)
			}
		})
	}
}
