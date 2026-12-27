package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func batchFixture(t *testing.T) (*recoveryFixture, *reloginBatchService, *int) {
	t.Helper()
	f := newRecoveryFixture(t, true)
	ctx := context.Background()
	if _, err := f.store.UpdateAccountRecoveryTask(ctx, f.task.ID, store.RecoveryCanceled, "fixture"); err != nil {
		t.Fatal(err)
	}
	oldHistory, oldImporter, oldRecovery := loginHistory, sub2Importer, accountRecoveryService
	loginHistory, sub2Importer, accountRecoveryService = f.store, f.service.sub2, f.service
	t.Cleanup(func() { loginHistory, sub2Importer, accountRecoveryService = oldHistory, oldImporter, oldRecovery })
	route, revision, groups := 1, 7, []int64{3}
	var mu sync.Mutex
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/admin/egress-routes/assignable":
			writeRecoveryEnvelope(w, map[string]any{"items": []any{map[string]any{"id": 1, "kind": "proxy", "protocol": "http", "state": "active", "eligible": true, "proxy_id": 1, "public_ip": "104.223.77.152"}}})
			return
		case "/admin/groups/all":
			writeRecoveryEnvelope(w, []any{map[string]any{"id": 7, "name": "chosen", "platform": "openai", "status": "active"}})
			return
		case "/admin/accounts/901":
			if r.Method == http.MethodPut {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if pool, ok := body["egress_pool"].(map[string]any); ok {
					route = int(pool["primary_route_id"].(float64))
					revision++
				}
				if ids, ok := body["group_ids"].([]any); ok {
					groups = nil
					for _, v := range ids {
						groups = append(groups, int64(v.(float64)))
					}
				}
				writeRecoveryEnvelope(w, map[string]any{})
				return
			}
			rec := httptest.NewRecorder()
			f.handle(rec, r)
			var envelope struct{ Data map[string]any }
			_ = json.NewDecoder(rec.Body).Decode(&envelope)
			envelope.Data["egress_revision"] = revision
			envelope.Data["egress_mode"] = "pool"
			envelope.Data["egress_pool"] = map[string]any{"route_ids": []int{route}, "primary_route_id": route, "concurrency_per_egress": 3}
			envelope.Data["group_ids"] = groups
			writeRecoveryEnvelope(w, envelope.Data)
			return
		}
		f.handle(w, r)
	}))
	t.Cleanup(remote.Close)
	sub2Importer.baseURL, sub2Importer.client = remote.URL, remote.Client()
	s := newReloginBatchService(nil)
	s.available.Store(true)
	s.check = f.service.checkLoginProxy
	s.observe = func(context.Context, string) (string, error) { return "104.223.77.152", nil }
	calls := new(int)
	s.login = func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.LoginResult, error) {
		*calls++
		if proxy != "http://fixture.example:8080" || upstream != "" {
			t.Error("wrong login exit")
		}
		return &login.LoginResult{Email: email, AccessToken: "new-at", RefreshToken: "new-rt", ChatGPTAccountID: "workspace", PlanType: "plus"}, nil
	}
	t.Cleanup(s.stop)
	return f, s, calls
}
func createBatchHTTP(t *testing.T, s *reloginBatchService, accountID int64) store.ReloginBatch {
	t.Helper()
	body := fmt.Sprintf(`{"request_key":"login-11111111-1111-4111-8111-111111111111","account_ids":[%d],"route_id":1,"group_id":7}`, accountID)
	request := httptest.NewRequest("POST", "/api/relogin-batches", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.handle(w, request)
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var out struct{ Batch store.ReloginBatch }
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	// Repeating admission must return the same batch, even after disconnect.
	again := httptest.NewRecorder()
	s.handle(again, httptest.NewRequest("POST", "/api/relogin-batches", strings.NewReader(body)))
	if again.Code != 200 {
		t.Fatalf("replay: %d %s", again.Code, again.Body.String())
	}
	return out.Batch
}
func TestReloginBatchBackgroundOriginalDelivery(t *testing.T) {
	f, s, calls := batchFixture(t)
	ctx := context.Background()
	b := createBatchHTTP(t, s, f.account.ID)
	if err := s.step(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	i := b.Items[0]
	if *calls != 1 || i.State != "delivering" || i.AttemptID == 0 || i.DeliveryID == 0 || i.ObservedIP != "104.223.77.152" {
		t.Fatalf("login flow: %+v calls=%d", i, *calls)
	}
	delivery, err := f.store.GetAccountDelivery(ctx, i.DeliveryID)
	if err != nil {
		t.Fatal(err)
	}
	if delivery.AllowCreate || delivery.OriginalRemoteID != 901 || delivery.Options.BoundGroupID != 7 {
		t.Fatal("wrong original receipt", delivery)
	}
	// Production delivery engine performs the existing update/probe/enable path.
	d := newAccountDeliveryService(f.store, sub2Importer, f.service)
	defer d.Stop()
	d.runOnce()
	delivery, _ = f.store.GetAccountDelivery(ctx, i.DeliveryID)
	task, err := f.store.ClaimAccountRecoveryTask(ctx, delivery.RecoveryTaskID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.process(task)
	if err = s.step(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if b.Items[0].State != "success" {
		t.Fatalf("original restore failed: %+v", b.Items[0])
	}
	if *calls != 1 || f.loginCalls != 0 || f.applyCalls != 1 {
		t.Fatal("duplicate auth or update", *calls, f.loginCalls, f.applyCalls)
	}
	for _, m := range f.methods {
		if m == "POST /admin/accounts" || m == "POST /admin/accounts/data" {
			t.Fatal("replacement created")
		}
	}
}
func TestReloginBatchOnlyCurrentEmailChallengeSkips(t *testing.T) {
	f, s, calls := batchFixture(t)
	ctx := context.Background()
	prior, err := f.store.StartAttempt(ctx, f.account.Email)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.FinishAttempt(ctx, prior.ID, false, nil, &store.Failure{Code: "email_verification_required"}); err != nil {
		t.Fatal(err)
	}
	prior.Release()
	b := createBatchHTTP(t, s, f.account.ID)
	s.login = func(ctx context.Context, _, _, _, _, _ string) (*login.LoginResult, error) {
		*calls++
		if login.ManualEmailCodeBudget(ctx) > 0 {
			t.Error("manual prompt active")
		}
		return nil, context.Canceled
	}
	if err = s.step(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if *calls != 1 || b.Items[0].AttemptID == 0 {
		t.Fatal("historical email status blocked this login")
	}
	// Login-package tests cover the actual challenge classifier and mailbox override.
	// Feed that safe classification into the batch outcome boundary.
	if err = s.loginFailure(b, &b.Items[0], login.LoginErrorEmailVerificationRequired, "需要邮箱验证码"); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if *calls != 1 || b.Items[0].State != "email_skipped" || b.Items[0].DeliveryID != 0 {
		t.Fatalf("skip before attempt or wrong result: %+v calls %d", b.Items[0], *calls)
	}
}
func TestReloginBatchRestartDoesNotReplayCompletedLogin(t *testing.T) {
	f, s, calls := batchFixture(t)
	ctx := context.Background()
	b := createBatchHTTP(t, s, f.account.ID)
	if err := s.step(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	// Crash immediately after atomic credential+delivery commit, before final batch save.
	i := b.Items[0]
	i.State = "running"
	i.DeliveryID = 0
	if err := f.store.SaveReloginBatchItem(ctx, i); err != nil {
		t.Fatal(err)
	}
	if err := s.step(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if *calls != 1 || b.Items[0].State != "delivering" || b.Items[0].DeliveryID == 0 {
		t.Fatal("replayed login", b.Items[0], *calls)
	}
}
func TestReloginBatchIPMismatchPausesRemaining(t *testing.T) {
	f, s, calls := batchFixture(t)
	ctx := context.Background()
	b := createBatchHTTP(t, s, f.account.ID)
	s.observe = func(context.Context, string) (string, error) { return "45.38.132.166", nil }
	if err := s.step(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if *calls != 0 || b.Items[0].State != "failed" || b.State != "pausing" {
		t.Fatal("unconfirmed IP used", b.Items[0], *calls, b.State)
	}
}
func TestReloginBatchCancelStopsCurrentLogin(t *testing.T) {
	f, s, _ := batchFixture(t)
	ctx := context.Background()
	b := createBatchHTTP(t, s, f.account.ID)
	entered := make(chan struct{})
	done := make(chan error, 1)
	s.login = func(ctx context.Context, _, _, _, _, _ string) (*login.LoginResult, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	go func() { done <- s.step() }()
	<-entered
	w := httptest.NewRecorder()
	s.handle(w, httptest.NewRequest("POST", fmt.Sprintf("/api/relogin-batches/%d/cancel", b.ID), strings.NewReader(`{}`)))
	if w.Code != 200 {
		t.Fatalf("cancel %d", w.Code)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	if b.Items[0].State != "review" {
		t.Fatal("faked rollback", b.Items[0])
	}
}

func TestReloginBatchWorkerOutlivesRequest(t *testing.T) {
	f, s, _ := batchFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	body := fmt.Sprintf(`{"request_key":"login-22222222-2222-4222-8222-222222222222","account_ids":[%d],"route_id":1}`, f.account.ID)
	w := httptest.NewRecorder()
	s.handle(w, httptest.NewRequest("POST", "/api/relogin-batches", strings.NewReader(body)).WithContext(ctx))
	if w.Code != 201 {
		t.Fatal(w.Body.String())
	}
	cancel()
	entered := make(chan struct{})
	original := s.login
	s.login = func(ctx context.Context, a, b, c, d, e string) (*login.LoginResult, error) {
		if ctx.Err() != nil {
			t.Error("worker inherited closed request")
		}
		close(entered)
		return original(ctx, a, b, c, d, e)
	}
	s.Start()
	defer s.Stop()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not continue without HTTP request")
	}
}

func TestReloginBatchChangedLoginCredentialsBlocked(t *testing.T) {
	f, s, calls := batchFixture(t)
	ctx := context.Background()
	b := createBatchHTTP(t, s, f.account.ID)
	if _, err := f.store.UpsertCredentials(ctx, store.Credentials{Email: f.account.Email, Password: "updated-password"}); err != nil {
		t.Fatal(err)
	}
	if err := s.step(); err != nil {
		t.Fatal(err)
	}
	b, _ = f.store.GetReloginBatch(ctx, b.ID)
	credentials, err := f.store.GetCredentialsByID(ctx, f.account.ID)
	if err != nil || *calls != 0 || b.Items[0].Code != "binding_changed" || credentials.Password != "updated-password" {
		t.Fatal("stale credentials used or overwritten", *calls, b.Items[0].Code, err)
	}
}

// A known rejection before the PUT has no uncertain remote operation to review.
// Its fixed reason must survive persistence and restart reconciliation.
func TestReloginBatchEgressPreflightFailure(t *testing.T) {
	f, s, calls := batchFixture(t)
	ctx := context.Background()
	b := createBatchHTTP(t, s, f.account.ID)
	f.mu.Lock()
	f.detailStatus, f.schedule = "active", false
	f.mu.Unlock()
	if err := s.step(); err != nil {
		t.Fatal(err)
	}
	b, err := f.store.GetReloginBatch(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	i := b.Items[0]
	if *calls != 0 || i.State != "failed" || i.Code != "egress_account_paused" || i.ReviewAfter != 0 || !strings.Contains(i.Message, "未发送出口变更，未开始登录") {
		t.Fatalf("preflight rejection was not settled: state=%s code=%s calls=%d message=%s", i.State, i.Code, *calls, i.Message)
	}
	state, code, delivery, err := f.store.ReloginAttemptEvidence(ctx, i)
	if err != nil || state != "failed" || code != i.Code || delivery != 0 {
		t.Fatalf("incorrect persisted receipt: %s %s %d %v", state, code, delivery, err)
	}
	i.State = "running"
	if err := s.reconcile(b, &i); err != nil {
		t.Fatal(err)
	}
	if i.State != "failed" || i.Code != code || !strings.Contains(i.Message, "未发送出口变更，未开始登录") {
		t.Fatal("restart lost preflight evidence", i.State, i.Code, i.Message)
	}
}
