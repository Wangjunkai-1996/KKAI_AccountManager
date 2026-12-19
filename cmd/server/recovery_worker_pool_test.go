package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestRecoveryWorkersKeepDeliveryMovingDuringLogin(t *testing.T) {
	f := newRecoveryFixture(t, true)
	ctx := context.Background()
	account, first, err := f.store.BeginAttempt(ctx, store.Credentials{Email: "delivery-worker@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	saved := &store.Result{AccessToken: "fixture-at", RefreshToken: "fixture-rt", ChatGPTAccountID: "delivery-workspace", PlanType: "plus"}
	if err := f.store.FinishAttempt(ctx, first.ID, true, saved, nil); err != nil {
		t.Fatal(err)
	}
	first.Release()
	binding, _, err := f.store.CreateOrGetSub2Import(ctx, "fixture", account.ID, "delivery-operation", "delivery-key", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.UpdateSub2Import(ctx, binding.ID, "imported", true, 902, ""); err != nil {
		t.Fatal(err)
	}
	attempt, err := f.store.StartAttempt(ctx, account.Email)
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	delivery, err := f.store.FinishAttemptAndQueueDelivery(ctx, attempt.ID, saved, "fixture", store.DeliveryOptions{
		Priority: 1, Concurrency: 3, Merchant: "fixture", Deadline: "2026-12-31",
	})
	if err != nil {
		t.Fatal(err)
	}
	attempt.Release()

	other := &recoveryFixture{
		account: account, schedule: true, detailEmail: account.Email, detailOperation: binding.OperationID,
		detailWorkspace: saved.ChatGPTAccountID, detailPlan: "plus", detailStatus: "active", credentialReady: true, probeOK: true,
	}
	f.service.sub2.client.Transport = recoveryConcurrencyTransport(func(request *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		if strings.HasPrefix(request.URL.Path, "/admin/accounts/902") {
			other.handleRemote(recorder, request, 902)
		} else {
			f.handle(recorder, request)
		}
		return recorder.Result(), nil
	})
	deliveryService := newAccountDeliveryService(f.store, f.service.sub2, f.service)
	t.Cleanup(deliveryService.Stop)
	deliveryService.runOnce()
	delivery, err = f.store.GetAccountDelivery(ctx, delivery.ID)
	if err != nil || delivery.State != "verifying" || delivery.RecoveryTaskID == 0 {
		t.Fatalf("delivery did not hand off: state=%s err=%v", delivery.State, err)
	}
	lease, err := f.store.AcquireAccountRecovery(ctx, account.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	loginStarted := make(chan struct{})
	finishLogin := make(chan struct{})
	var loginCalls atomic.Int32
	f.service.loginWithProxies = func(ctx context.Context, email, _, _, _, _ string) (*login.LoginResult, error) {
		if loginCalls.Add(1) == 1 {
			close(loginStarted)
		}
		select {
		case <-finishLogin:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &login.LoginResult{Email: email, AccessToken: "new-at", RefreshToken: "new-rt", ChatGPTAccountID: "workspace", PlanType: "plus"}, nil
	}
	f.service.autoRecovery.Store(false)
	f.service.Start()
	select {
	case <-loginStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not reach the simulated browser login")
	}
	if f.service.processNextRecovery() {
		t.Fatal("the second worker consumed a task whose delivery still held the account lease")
	}
	pending, err := f.store.GetAccountRecoveryTaskByID(ctx, delivery.RecoveryTaskID)
	if err != nil || pending.State != store.RecoveryQueued || pending.RetryCount != 0 {
		t.Fatalf("busy delivery dropped out of the queue: state=%s retries=%d err=%v", pending.State, pending.RetryCount, err)
	}
	lease.Release()
	f.service.notify()

	waitCompleted := func(taskID int64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			task, err := f.store.GetAccountRecoveryTaskByID(ctx, taskID)
			if err != nil {
				t.Fatal(err)
			}
			switch task.State {
			case store.RecoveryCompleted:
				return
			case store.RecoveryFailed, store.RecoveryCanceled, store.RecoveryUnknown:
				t.Fatalf("task %d stopped at %s (%s)", taskID, task.State, task.ErrorCode)
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("task %d did not complete", taskID)
	}
	waitCompleted(delivery.RecoveryTaskID)
	if got := f.state(t); got.State != store.RecoveryLoggingIn || loginCalls.Load() != 1 {
		t.Fatalf("delivery blocked on the first login or started another one: first=%s login_calls=%d", got.State, loginCalls.Load())
	}
	close(finishLogin)
	waitCompleted(f.task.ID)
	f.service.Stop()
	if loginCalls.Load() != 1 || f.applyCalls != 1 || other.applyCalls != 1 || f.service.paused.Load() {
		t.Fatalf("unexpected duplicate work: logins=%d recovery_writes=%d delivery_writes=%d paused=%v",
			loginCalls.Load(), f.applyCalls, other.applyCalls, f.service.paused.Load())
	}
}
