package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// Use the real delivery/recovery executors with isolated SQLite and a Sub2
// HTTP fixture. Counters observe actual POSTs, not calls to mocked workers.
type firstDeliveryFixture struct {
	f                                           *recoveryFixture
	delivery                                    *accountDeliveryService
	mu                                          sync.Mutex
	posts                                       int
	exists, visible, loseReply, incompleteReply bool
	createReplyStatus                           int
	payload                                     sub2DataImportRequest
	groups                                      []int64
	loginGroups, groupsDuringValidation         []int64
	groupWrites                                 int
}

func newFirstDeliveryFixture(t *testing.T) *firstDeliveryFixture {
	t.Helper()
	f := newRecoveryFixture(t, true)
	for _, table := range []string{"account_recovery_rechecks", "account_recovery_tasks", "sub2_imports"} {
		if _, err := f.db.Exec("DELETE FROM " + table); err != nil {
			t.Fatal(err)
		}
	}
	f.detailStatus, f.detailError, f.recoveryMarker = "active", "", nil
	x := &firstDeliveryFixture{f: f, visible: true, groups: []int64{}}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		x.mu.Lock()
		defer x.mu.Unlock()
		if r.URL.Path == "/admin/accounts/data" && r.Method == http.MethodPost {
			x.posts++
			if err := json.NewDecoder(r.Body).Decode(&x.payload); err != nil || len(x.payload.Data.Accounts) != 1 {
				t.Errorf("invalid create body: %v", err)
				w.WriteHeader(400)
				return
			}
			x.exists = true
			marker := x.payload.Data.Accounts[0].Extra["kkai_auth_import"].(map[string]any)
			f.detailOperation = marker["operation_id"].(string)
			f.detailWorkspace = x.payload.Data.Accounts[0].Credentials["chatgpt_account_id"].(string)
			if x.loseReply {
				w.WriteHeader(503)
				return
			}
			if x.createReplyStatus != 0 {
				w.WriteHeader(x.createReplyStatus)
				return
			}
			if x.incompleteReply {
				writeRecoveryEnvelope(w, map[string]any{})
				return
			}
			writeRecoveryEnvelope(w, map[string]any{"account_created": 1, "account_failed": 0})
			return
		}
		if r.URL.Path == "/admin/accounts" && (!x.exists || !x.visible) {
			writeRecoveryEnvelope(w, map[string]any{"items": []any{}, "total": 0, "pages": 1})
			return
		}
		if r.URL.Path == "/admin/groups/all" {
			if x.groupsDuringValidation != nil {
				x.groups = x.groupsDuringValidation
			}
			writeRecoveryEnvelope(w, []any{map[string]any{"id": 12, "platform": "openai", "status": "active"}, map[string]any{"id": 13, "platform": "openai", "status": "active"}})
			return
		}
		if r.URL.Path == "/admin/accounts/901" && r.Method == http.MethodPut {
			x.groupWrites++
			var body struct {
				GroupIDs []int64 `json:"group_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			x.groups = body.GroupIDs
			writeRecoveryEnvelope(w, map[string]any{})
			return
		}
		rr := httptest.NewRecorder()
		f.handle(rr, r)
		if r.URL.Path == "/admin/accounts/901" {
			var envelope map[string]any
			if json.Unmarshal(rr.Body.Bytes(), &envelope) == nil {
				if data, ok := envelope["data"].(map[string]any); ok {
					data["group_ids"] = x.groups
					writeRecoveryEnvelope(w, data)
					return
				}
			}
		}
		for key, values := range rr.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(rr.Code)
		_, _ = w.Write(rr.Body.Bytes())
	}))
	t.Cleanup(api.Close)
	f.service.sub2.baseURL, f.service.sub2.client = api.URL, api.Client()
	f.service.autoRecovery.Store(false)
	x.delivery = newAccountDeliveryService(f.store, f.service.sub2, f.service)
	t.Cleanup(func() { x.delivery.Stop() })
	return x
}

func (x *firstDeliveryFixture) login(t *testing.T, token string, updateOnly bool) store.AccountDelivery {
	t.Helper()
	ctx := context.Background()
	attempt, err := x.f.store.StartAttempt(ctx, x.f.account.Email)
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	result := &store.Result{AccessToken: token, RefreshToken: "refresh-" + token, ChatGPTAccountID: "workspace", PlanType: "self_serve_business_prolite", ExpiresAt: 2100000000}
	options := store.DeliveryOptions{FingerprintMode: "device", GroupIDs: []int64{13, 12}, Concurrency: 50, Priority: 1, Merchant: "fixture", Deadline: "2026-12-31"}
	if x.loginGroups != nil {
		options.GroupIDs = x.loginGroups
	}
	var task store.AccountDelivery
	if updateOnly {
		task, err = x.f.store.FinishAttemptAndQueueDeliveryUpdate(ctx, attempt.ID, result, "fixture", options)
	} else {
		task, err = x.f.store.FinishAttemptAndQueueDelivery(ctx, attempt.ID, result, "fixture", options)
	}
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func (x *firstDeliveryFixture) complete(t *testing.T, task store.AccountDelivery) {
	t.Helper()
	ctx := context.Background()
	x.delivery.process(ctx, task)
	current, err := x.f.store.GetAccountDelivery(ctx, task.ID)
	if err != nil || current.RecoveryTaskID == 0 {
		t.Fatalf("delivery did not hand off: %+v %v", current, err)
	}
	recovery, err := x.f.store.ClaimAccountRecoveryTask(ctx, current.RecoveryTaskID)
	if err != nil {
		t.Fatal(err)
	}
	x.f.service.process(recovery)
	statuses, err := listDeliveryStatuses(ctx, x.f.store, "fixture")
	if err != nil || statuses[task.AccountID].State != "completed" {
		t.Fatalf("delivery incomplete: %+v %v", statuses[task.AccountID], err)
	}
	if x.f.applyCalls != 1 || x.f.testCalls != 1 || !x.f.schedule || !reflect.DeepEqual(x.groups, []int64{12, 13}) {
		t.Fatalf("acceptance: apply=%d probe=%d schedule=%v groups=%v", x.f.applyCalls, x.f.testCalls, x.f.schedule, x.groups)
	}
}

func TestAccountDeliveryTripleLoginCreatesOnce(t *testing.T) {
	for _, checkpoint := range []string{"before_import_row", "queued_before_pin", "queued_after_pin"} {
		t.Run(checkpoint, func(t *testing.T) {
			x := newFirstDeliveryFixture(t)
			first := x.login(t, "v1", false)
			var original store.Sub2Import
			if checkpoint != "before_import_row" {
				var err error
				original, err = x.f.service.sub2.ensureDeliveryTask(context.Background(), first.AccountID, true, first.Options)
				if err != nil {
					t.Fatal(err)
				}
				if checkpoint == "queued_after_pin" {
					if _, err = x.f.store.UpdateAccountDeliveryForOperation(context.Background(), first, "checking", "", "", nil, 0); err != nil {
						t.Fatal(err)
					}
					if err = x.f.store.PinDeliveryImportOperation(context.Background(), first, original); err != nil {
						t.Fatal(err)
					}
				}
			}
			x.login(t, "v2", false)
			latest := x.login(t, "v3", false)
			if !latest.AllowCreate {
				t.Fatalf("create authorization lost: %+v", latest)
			}
			x.complete(t, latest)
			binding, err := x.f.store.GetSub2Import(context.Background(), "fixture", latest.AccountID)
			if err != nil || binding.Sub2AccountID != 901 || x.posts != 1 || x.payload.Data.Accounts[0].Credentials["access_token"] != "v3" || x.payload.Data.Accounts[0].Concurrency != 50 {
				t.Fatalf("create acceptance posts=%d binding=%+v err=%v", x.posts, binding, err)
			}
			if original.ID != 0 && (binding.OperationID != original.OperationID || binding.IdempotencyKey != original.IdempotencyKey) {
				t.Fatal("original durable operation replaced")
			}
		})
	}
}

func TestAccountDeliveryManualRepairCreatesOnce(t *testing.T) {
	x := newFirstDeliveryFixture(t)
	old := x.login(t, "manual", true)
	ticket := store.DeliveryExpectation{ID: old.ID, CredentialVersion: old.CredentialVersion, IntentRevision: old.IntentRevision}
	current, err := x.f.store.QueueAccountDelivery(context.Background(), old.AccountID, "fixture", old.Options, ticket)
	if err != nil || !current.AllowCreate || current.ImportOperationID != "" {
		t.Fatalf("manual repair: %+v %v", current, err)
	}
	duplicate, err := x.f.store.QueueAccountDelivery(context.Background(), old.AccountID, "fixture", old.Options, ticket)
	if err != nil || !current.SameIntent(duplicate) {
		t.Fatalf("duplicate: %+v %v", duplicate, err)
	}
	x.delivery.process(context.Background(), old)
	if x.posts != 0 {
		t.Fatal("stale worker created account")
	}
	x.complete(t, current)
	if x.posts != 1 {
		t.Fatalf("posts=%d", x.posts)
	}
}

func TestAccountDeliveryLostCreateReloginRestartReconciles(t *testing.T) {
	for _, reply := range []string{"lost", "incomplete", "timeout", "conflict"} {
		t.Run(reply, func(t *testing.T) {
			x := newFirstDeliveryFixture(t)
			x.visible = false
			x.loseReply = reply == "lost"
			x.incompleteReply = reply == "incomplete"
			switch reply {
			case "timeout":
				x.createReplyStatus = http.StatusRequestTimeout
			case "conflict":
				x.createReplyStatus = http.StatusConflict
			}
			first := x.login(t, "old", false)
			x.delivery.process(context.Background(), first)
			binding, err := x.f.store.GetSub2Import(context.Background(), "fixture", first.AccountID)
			if err != nil || binding.State != "unknown" || x.posts != 1 {
				t.Fatalf("uncertain create not retained: %+v posts=%d err=%v", binding, x.posts, err)
			}
			latest := x.login(t, "new", false)
			if !latest.ReconcileOnly || latest.AllowCreate || latest.ImportOperationID != binding.OperationID {
				t.Fatalf("original operation unreachable: %+v", latest)
			}
			// Close/reopen the real database; no in-memory handoff is needed.
			var seq int
			var name, path string
			if err := x.f.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
				t.Fatal(err)
			}
			if err := x.f.store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.Open(path, filepath.Join(filepath.Dir(path), "secret.key"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { reopened.Close() })
			x.f.store = reopened
			x.f.service.store = reopened
			x.f.service.sub2.store = reopened
			x.delivery.store = reopened
			x.visible = true
			x.complete(t, latest)
			if x.posts != 1 {
				t.Fatalf("restart sent %d creates", x.posts)
			}
			credentials, _ := x.f.applyBody["credentials"].(map[string]any)
			if credentials["access_token"] != "new" {
				t.Fatal("latest credentials were not applied to original binding")
			}
		})
	}
}

func TestAccountDeliveryLinkedExistingCreatesNone(t *testing.T) {
	x := newFirstDeliveryFixture(t)
	x.exists = true
	x.f.externalAccount = true
	task := x.login(t, "latest", false)
	// An externally managed account retains its existing groups.
	x.groups = []int64{12, 13}
	x.complete(t, task)
	if x.posts != 0 {
		t.Fatalf("existing account created again: %d", x.posts)
	}
}

func TestAccountDeliveryResumesInterruptedInitialGroups(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		current, during, expected []int64
		writes                    int
	}{
		{name: "empty", expected: []int64{12, 13}, writes: 1},
		{name: "existing", current: []int64{13}, expected: []int64{13}},
		{name: "assigned_during_validation", during: []int64{13}, expected: []int64{13}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testAccountDeliveryResumesInterruptedInitialGroups(t, tc.current, tc.during, tc.expected, tc.writes)
		})
	}
}

func testAccountDeliveryResumesInterruptedInitialGroups(t *testing.T, current, during, expected []int64, writes int) {
	t.Helper()
	ctx := context.Background()
	x := newFirstDeliveryFixture(t)
	claim := func(d store.AccountDelivery) store.AccountRecoveryTask {
		t.Helper()
		x.delivery.process(ctx, d)
		current, err := x.f.store.GetAccountDelivery(ctx, d.ID)
		if err != nil || current.RecoveryTaskID == 0 {
			t.Fatalf("handoff: state=%s code=%s err=%v", current.State, current.ErrorCode, err)
		}
		task, err := x.f.store.ClaimAccountRecoveryTask(ctx, current.RecoveryTaskID)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	first := claim(x.login(t, "first", false))
	// The remote record exists, but the first verification has not run.
	x.loginGroups = []int64{13}
	x.groups, x.groupsDuringValidation = current, during
	next := x.login(t, "second", false)
	if next.OriginalBindingID == 0 || next.AllowCreate || next.ImportCredentialVersion != 0 {
		t.Fatal("expected a bound update")
	}
	x.f.service.process(first)
	prior, err := x.f.store.GetAccountRecoveryTaskByID(ctx, first.ID)
	if err != nil || prior.ErrorCode != "version_changed" {
		t.Fatalf("first task: state=%s code=%s err=%v", prior.State, prior.ErrorCode, err)
	}
	x.f.service.process(claim(next))
	statuses, err := listDeliveryStatuses(ctx, x.f.store, "fixture")
	got := statuses[next.AccountID]
	if err != nil || got.State != "completed" {
		t.Fatalf("interrupted groups: state=%s code=%s err=%v", got.State, got.ErrorCode, err)
	}
	if x.posts != 1 || x.groupWrites != writes || !reflect.DeepEqual(x.groups, expected) ||
		x.f.applyCalls != 1 || x.f.testCalls != 1 || !x.f.schedule {
		t.Fatalf("expected one original account and groups %v: posts=%d groups=%v writes=%d events=%v", expected, x.posts, x.groups, x.groupWrites, x.f.events)
	}
}
