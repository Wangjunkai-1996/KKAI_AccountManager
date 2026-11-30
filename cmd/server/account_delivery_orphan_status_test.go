package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestAccountDeliveryReceiptFindsCommittedRecoveryAfterNewLogin(t *testing.T) {
	f, service, old := newBoundDeliveryFixture(t)
	ctx := context.Background()
	recovery, _, err := f.store.CreateAccountDeliveryRecoveryTask(ctx, old.ID, old.AccountID, old.OriginalRemoteID, old.CredentialVersion, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.UpdateAccountRecoveryTask(ctx, recovery.ID, store.RecoveryCompleted, ""); err != nil {
		t.Fatal(err)
	}
	// A new login can be saved before the old worker writes back recovery_task_id.
	attempt, err := f.store.StartAttempt(ctx, f.account.Email)
	if err != nil {
		t.Fatal(err)
	}
	next, err := f.store.FinishAttemptAndQueueDelivery(ctx, attempt.ID, &store.Result{AccessToken: "next-at", RefreshToken: "next-rt", PlanType: "plus", ChatGPTAccountID: "new-delivery-workspace"}, old.DestinationKey, old.Options)
	attempt.Release()
	if err != nil || next.ID <= old.ID {
		t.Fatalf("new login delivery=%d old=%d err=%v", next.ID, old.ID, err)
	}
	read := func(id int64) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/account-deliveries/%d", id), nil)
		service.handleAction(w, req)
		return w
	}
	for _, expected := range []struct {
		task       store.AccountDelivery
		recoveryID int64
		state      string
	}{
		{old, recovery.ID, "completed"},
		{next, 0, next.State},
	} {
		w := read(expected.task.ID)
		var body struct{ Delivery deliveryReceipt }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("delivery %d: status=%d body=%s", expected.task.ID, w.Code, w.Body)
		}
		got := body.Delivery
		if got.ID != expected.task.ID || got.CredentialVersion != expected.task.CredentialVersion || got.RecoveryTaskID != expected.recoveryID || got.State != expected.state {
			t.Fatalf("delivery %d: receipt=%+v", expected.task.ID, got)
		}
	}
	persisted, err := f.store.GetAccountDelivery(ctx, old.ID)
	if err != nil || persisted.RecoveryTaskID != 0 {
		t.Fatalf("receipt lookup wrote the old delivery: %+v err=%v", persisted, err)
	}
	if _, err := f.db.Exec("UPDATE account_recovery_tasks SET destination_key='other' WHERE id=?", recovery.ID); err != nil {
		t.Fatal(err)
	}
	if w := read(old.ID); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("mismatched recovery destination: status=%d body=%s", w.Code, w.Body)
	}
	if len(f.methods) != 0 {
		t.Fatalf("receipt lookup contacted Sub2: %v", f.methods)
	}
}
