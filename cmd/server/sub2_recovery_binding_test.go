package main

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestRecoveryBindingRejectsReplacementBeforeFirstWrite(t *testing.T) {
	for _, change := range []string{"remote_operation", "local_and_remote_operation"} {
		t.Run(change, func(t *testing.T) {
			f := newRecoveryFixture(t, true)
			ctx := context.Background()
			switch change {
			case "local_and_remote_operation":
				if _, err := f.db.Exec("UPDATE sub2_imports SET operation_id='replacement'"); err != nil {
					t.Fatal(err)
				}
				f.detailOperation = "replacement"
			case "remote_operation":
				b, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.service.checkedTaskDetail(ctx, f.task, f.account, b); err != nil {
					t.Fatal(err)
				}
				f.detailOperation = "replacement"

			}
			task, err := f.store.GetAccountRecoveryTaskByID(ctx, f.task.ID)
			if err != nil {
				t.Fatal(err)
			}
			f.service.process(task)
			result := f.state(t)
			if !result.RequiresAction || len(f.events) != 0 || f.loginCalls != 0 {
				t.Fatalf("wrong owner proceeded: state=%s code=%s events=%v", result.State, result.ErrorCode, f.events)
			}

		})
	}
}

func TestRecoveryBindingLinkedMarkerProof(t *testing.T) {
	none, op := "", "external-operation"
	for _, tc := range []struct {
		name     string
		proof    *string
		observed any
		want     bool
	}{
		{"legacy", nil, nil, true}, {"none", &none, nil, true}, {"stable", &op, map[string]any{"source_account_id": float64(7), "operation_id": op}, true},
		{"appeared", &none, map[string]any{"source_account_id": float64(7), "operation_id": op}, false},
		{"disappeared", &op, nil, false}, {"incomplete", &op, map[string]any{"source_account_id": float64(7)}, false},
		{"foreign", &op, map[string]any{"source_account_id": float64(8), "operation_id": op}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detail := recoveryVerifyDetailFixture()
			extra := map[string]any{}
			if tc.observed != nil {
				extra["kkai_auth_import"] = tc.observed
			}
			detail["extra"] = extra
			binding := store.Sub2Import{ID: 2, AccountID: 7, Sub2AccountID: 42, OperationID: "linked-local", State: "imported", LinkedRemoteOperation: tc.proof}
			err := verifyBoundRecoveryIdentity(detail, store.Account{ID: 7, Email: "recover@example.test"}, binding)
			if (err == nil) != tc.want {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func TestRecoveryBindingRecheckInheritsOriginalOperation(t *testing.T) {
	f := newRecoveryFixture(t, true)
	src, err := f.store.GetAccountRecoveryRecheckParent(context.Background(), f.task.ID)
	if err != nil || src.BindingSnapshot == nil || f.task.BindingSnapshot == nil || src.BindingSnapshot.OperationID != f.task.BindingSnapshot.OperationID || src.BindingSnapshot.BindingID != f.task.BindingSnapshot.BindingID {
		t.Fatalf("recheck parent/child snapshot mismatch: %v", err)
	}
}

func TestRecoveryBindingNoCompensationAfterRebind(t *testing.T) {
	f := newRecoveryFixture(t, true)
	base := f.service.sub2.client.Transport
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		response, err := base.RoundTrip(r)
		if r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/901/schedulable" {
			f.mu.Lock()
			if f.schedule {
				f.detailOperation = "replaced-after-enable"
			}
			f.mu.Unlock()
		}
		return response, err
	})
	f.service.process(f.task)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.schedule || f.events[len(f.events)-1] != "enable" {
		t.Fatalf("compensated against new owner: %v", f.events)
	}
	if !f.state(t).RequiresAction {
		t.Fatal("identity change was not classified")
	}
}

func TestRecoveryBindingNoReplayAfterUnconfirmedApply(t *testing.T) {
	f := newRecoveryFixture(t, true)
	f.applyFailsOnce = true
	f.service.autoRecovery.Store(true)
	f.service.process(f.task)
	if !f.state(t).Resumable || f.applyCalls != 1 {
		t.Fatal("failure lost persisted apply attempt")
	}
	recoveryRetryDue(t, f)
	f.service.retryDueRecoveries()
	result := f.state(t)
	if !result.RequiresAction || result.ErrorCode != "checkpoint_unconfirmed" || f.applyCalls != 1 {
		t.Fatalf("ambiguous apply: state=%s code=%s writes=%d", result.State, result.ErrorCode, f.applyCalls)
	}
}

func TestRecoveryBindingAtomicHandoffRejectsChangedTarget(t *testing.T) {
	f := newMonitorFixture(t)
	ctx := context.Background()
	seen, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec("UPDATE sub2_imports SET operation_id='different' WHERE id=?", seen.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.store.CreateBoundAccountRecoveryTask(ctx, seen, 0, true, false, 0)
	if !errors.Is(err, store.ErrRecoveryBindingChanged) {
		t.Fatalf("stale create accepted: %v", err)
	}
}

func TestRecoveryBindingLegacyFrozenDeliveryAndUpgrade(t *testing.T) {
	f, service, delivery := newBoundDeliveryFixture(t)
	ctx := context.Background()
	service.runOnce()
	delivery, err := f.store.GetAccountDelivery(ctx, delivery.ID)
	if err != nil || delivery.RecoveryTaskID == 0 {
		t.Fatalf("delivery handoff: id=%d err=%v", delivery.RecoveryTaskID, err)
	}
	var path string
	if err := f.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"ALTER TABLE account_recovery_tasks DROP COLUMN binding_snapshot", "ALTER TABLE account_recovery_tasks DROP COLUMN apply_dispatched_version", "ALTER TABLE sub2_imports DROP COLUMN linked_remote_operation"} {
		if _, err := f.db.Exec(change); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		upgraded, err := store.Open(path, filepath.Join(filepath.Dir(path), "secret.key"))
		if err != nil {
			t.Fatal(err)
		}
		task, err := upgraded.GetAccountRecoveryTaskByID(ctx, delivery.RecoveryTaskID)
		if err != nil || (i == 0 && task.BindingSnapshot != nil) {
			t.Fatalf("upgrade snapshot: err=%v", err)
		}
		b, err := upgraded.GetSub2Import(ctx, "fixture", f.account.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err = upgraded.ValidateRecoveryBinding(ctx, task, b); err != nil {
			t.Fatalf("independent original delivery proof lost: %v", err)
		}
		if err := upgraded.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.Exec("UPDATE sub2_imports SET operation_id='same-id-new-import'"); err != nil {
		t.Fatal(err)
	}
	task, err := f.store.GetAccountRecoveryTaskByID(ctx, delivery.RecoveryTaskID)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(f.store.ValidateRecoveryBinding(ctx, task, b), store.ErrRecoveryBindingChanged) {
		t.Fatal("new binding adopted after snapshot was frozen")
	}
}

func TestRecoveryBindingNewImportParentAndChild(t *testing.T) {
	f, service, d := newBoundDeliveryFixture(t)
	// A first import has the just-delivered identity, unlike the existing-bound
	// fixture which deliberately retains the old workspace until recovery.
	f.detailWorkspace = "new-delivery-workspace"
	ctx := context.Background()
	if _, err := f.db.Exec("UPDATE account_deliveries SET allow_create=1,original_binding_id=0,original_remote_id=0,original_binding_version=0,bound_handoff_state='' WHERE id=?", d.ID); err != nil {
		t.Fatal(err)
	}
	d, err := f.store.GetAccountDelivery(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	service.process(ctx, d)
	d, err = f.store.GetAccountDelivery(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	parent, err := f.store.GetAccountRecoveryTaskByID(ctx, d.RecoveryTaskID)
	if err != nil || parent.BindingSnapshot == nil {
		t.Fatalf("new import did not freeze binding: delivery=%+v err=%v", d, err)
	}
	if _, err := f.store.UpdateAccountRecoveryTask(ctx, parent.ID, store.RecoveryCompleted, ""); err != nil {
		t.Fatal(err)
	}
	// Other fixture rechecks precede this one. Mark this parent's own due round checking.
	if _, err := f.db.Exec("UPDATE account_recovery_rechecks SET state='checking' WHERE task_id=?", parent.ID); err != nil {
		t.Fatal(err)
	}
	child, err := f.store.QueueAccountRecoveryFromRecheck(ctx, parent.ID)
	if err != nil || child.BindingSnapshot == nil || child.BindingSnapshot.BindingID != parent.BindingSnapshot.BindingID || child.BindingSnapshot.OperationID != parent.BindingSnapshot.OperationID {
		t.Fatalf("first-import parent/child target: %v", err)
	}
	if _, err := f.db.Exec("UPDATE sub2_imports SET operation_id='replacement'"); err != nil {
		t.Fatal(err)
	}
	f.detailOperation = "replacement"
	f.service.process(child)
	if f.loginCalls != 0 || f.applyCalls != 0 || len(f.events) != 0 {
		t.Fatalf("replacement processed: %v", f.events)
	}
}

func TestRecoveryBindingLegacyFailureResumesAutomatically(t *testing.T) {
	f := newRecoveryFixture(t, true)
	ctx := context.Background()
	if _, err := f.db.Exec(`UPDATE account_recovery_tasks SET binding_snapshot=NULL,state='failed',failure_stage='validating',error_code='binding_evidence_missing',retry_action='manual',manual_action='historical evidence missing',next_retry_at=NULL,retry_count=1 WHERE id=?`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	f.detailOperation = "current-operation"
	f.service.autoRecovery.Store(true)
	f.service.retryDueRecoveries()
	task := f.state(t)
	if task.RequiresAction || task.RetryAction != "relogin" || task.NextRetryAt == nil || task.BindingSnapshot == nil {
		t.Fatalf("legacy task still blocked: %+v", task)
	}
	recoveryRetryDue(t, f)
	f.service.retryDueRecoveries()
	task, err := f.store.GetAccountRecoveryTaskByID(ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != store.RecoveryQueued {
		t.Fatalf("not requeued: state=%s code=%s", task.State, task.ErrorCode)
	}
	f.service.process(task)
	if task = f.state(t); task.State != store.RecoveryCompleted {
		t.Fatalf("current binding recovery failed: state=%s code=%s", task.State, task.ErrorCode)
	}
}

func TestRecoveryBindingLinkedDeliveryUsesObservedOperation(t *testing.T) {
	f, service, d := newBoundDeliveryFixture(t)
	ctx := context.Background()
	if _, err := f.db.Exec("UPDATE sub2_imports SET operation_id='linked-local',linked_remote_operation='operation' WHERE account_id=?", f.account.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec("UPDATE account_deliveries SET import_operation_id='linked-local' WHERE id=?", d.ID); err != nil {
		t.Fatal(err)
	}
	d, err := f.store.GetAccountDelivery(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	service.process(ctx, d)
	d, err = f.store.GetAccountDelivery(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.RecoveryTaskID == 0 {
		t.Fatalf("linked handoff failed: state=%s error=%s", d.State, d.LastError)
	}
	task, err := f.store.GetAccountRecoveryTaskByID(ctx, d.RecoveryTaskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.BindingSnapshot == nil || task.BindingSnapshot.RemoteOperation == nil || *task.BindingSnapshot.RemoteOperation != "operation" {
		t.Fatalf("remote observation missing: %+v", task.BindingSnapshot)
	}
}
