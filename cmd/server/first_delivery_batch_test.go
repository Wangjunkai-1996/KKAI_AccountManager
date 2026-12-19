package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestFirstDeliveryBatchConcurrency(t *testing.T) {
	const size = 24
	run := func(t *testing.T, workers int) {
		ctx := context.Background()
		f := newRecoveryFixture(t, true)
		if _, err := f.store.UpdateAccountRecoveryTask(ctx, f.task.ID, store.RecoveryCanceled, "isolate batch"); err != nil {
			t.Fatal(err)
		}
		type createdAccount struct {
			f                         *recoveryFixture
			operation, idempotencyKey string
		}
		var mu sync.Mutex
		remote := make(map[int64]*createdAccount)
		createCounts := make(map[int64]int)
		var activePosts, peakPosts, browserLogins atomic.Int32
		f.service.loginWithProxies = func(context.Context, string, string, string, string, string) (*login.LoginResult, error) {
			browserLogins.Add(1)
			return nil, fmt.Errorf("delivery started an extra login")
		}
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/admin/accounts":
				// Background inventory plus new accounts exercise ordered,
				// stable pagination instead of a single-page lookup.
				time.Sleep(5 * time.Millisecond)
				mu.Lock()
				ids := make([]int64, 0, len(remote))
				for id := range remote {
					ids = append(ids, id)
				}
				sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
				items := make([]map[string]any, 0, 100+len(ids))
				for id := 1; id <= 100; id++ {
					items = append(items, map[string]any{"id": id, "platform": "openai", "type": "oauth"})
				}
				for _, id := range ids {
					a := remote[id]
					items = append(items, map[string]any{"id": id, "platform": "openai", "type": "oauth",
						"extra": map[string]any{"kkai_auth_import": map[string]any{"operation_id": a.operation, "source_account_id": a.f.account.ID}}})
				}
				mu.Unlock()
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if page < 1 || (page-1)*100 >= len(items) {
					http.Error(w, "unexpected page", http.StatusBadRequest)
					return
				}
				total := len(items)
				writeRecoveryEnvelope(w, map[string]any{"items": items[(page-1)*100 : min(page*100, total)], "total": total,
					"page": page, "pages": (total + 99) / 100, "page_size": 100})
			case r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/data":
				var body sub2DataImportRequest
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Data.Accounts) != 1 {
					http.Error(w, "invalid create", http.StatusBadRequest)
					return
				}
				item := body.Data.Accounts[0]
				marker, _ := item.Extra["kkai_auth_import"].(map[string]any)
				source, _ := sub2AccountID(marker["source_account_id"])
				operation, _ := marker["operation_id"].(string)
				key := r.Header.Get("Idempotency-Key")
				if source <= 0 || operation == "" || key == "" {
					http.Error(w, "missing operation identity", http.StatusBadRequest)
					return
				}
				n := activePosts.Add(1)
				for peak := peakPosts.Load(); n > peak && !peakPosts.CompareAndSwap(peak, n); peak = peakPosts.Load() {
				}
				defer activePosts.Add(-1)
				time.Sleep(90 * time.Millisecond)
				email, _ := item.Credentials["email"].(string)
				workspace, _ := item.Credentials["chatgpt_account_id"].(string)
				plan, _ := item.Credentials["plan_type"].(string)
				id := 1000 + source
				mu.Lock()
				createCounts[source]++
				if remote[id] == nil {
					remote[id] = &createdAccount{operation: operation, idempotencyKey: key, f: &recoveryFixture{
						account: store.Account{ID: source, Email: email}, schedule: true, detailEmail: email, detailWorkspace: workspace,
						detailPlan: plan, detailOperation: operation, detailStatus: "active", credentialReady: true, probeOK: true,
					}}
				}
				mu.Unlock()
				writeRecoveryEnvelope(w, map[string]any{"account_created": 1, "account_failed": 0})
			case strings.HasPrefix(r.URL.Path, "/admin/accounts/"):
				value := strings.Split(strings.TrimPrefix(r.URL.Path, "/admin/accounts/"), "/")[0]
				id, _ := strconv.ParseInt(value, 10, 64)
				mu.Lock()
				a := remote[id]
				mu.Unlock()
				if a == nil {
					http.NotFound(w, r)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/probe") {
					time.Sleep(18 * time.Millisecond)
				}
				a.f.handleRemote(w, r, id)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(api.Close)
		importer := f.service.sub2
		importer.baseURL, importer.client = api.URL, api.Client()
		delivery := newAccountDeliveryService(f.store, importer, f.service)
		t.Cleanup(delivery.Stop)
		f.service.autoRecovery.Store(false)
		importer.initLifecycle()
		importer.deliverySlots = make(chan struct{}, workers)
		for i := range size {
			email := fmt.Sprintf("first-delivery-%d@example.test", i)
			_, attempt, err := f.store.BeginAttempt(ctx, store.Credentials{Email: email, Password: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := f.store.FinishAttemptAndQueueDelivery(ctx, attempt.ID, &store.Result{
				AccessToken: "fixture-at", RefreshToken: "fixture-rt", PlanType: "plus", ChatGPTAccountID: email,
			}, importer.destinationKey, store.DeliveryOptions{Merchant: "fixture", Deadline: "2026-12-31", Priority: 1, Concurrency: 3})
			attempt.Release()
			if err != nil || !receipt.AllowCreate {
				t.Fatalf("queue %d: allow create=%t err=%v", i, receipt.AllowCreate, err)
			}
		}
		// The existing verification pool is identical in the two runs.
		f.service.wg.Add(recoveryWorkerCount)
		for range recoveryWorkerCount {
			go f.service.runWorker(f.service.recoveryWake, f.service.processNextRecovery)
		}
		started := time.Now()
		delivery.Start()
		deadline := started.Add(22 * time.Second)
		for {
			var completed int
			if err := f.db.QueryRow(`SELECT count(*) FROM account_recovery_tasks WHERE purpose='delivery' AND state='completed'`).Scan(&completed); err != nil {
				t.Fatal(err)
			}
			if completed == size {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("completed %d/%d deliveries, paused=%t", completed, size, f.service.paused.Load())
			}
			time.Sleep(15 * time.Millisecond)
		}
		makespan := time.Since(started)
		delivery.Stop()
		f.service.Stop()
		rows, err := f.db.Query(`SELECT d.first_claimed_at-d.created_at, r.updated_at-d.created_at, d.account_id, d.credential_version,
			r.apply_dispatched_version, i.sub2_account_id, i.operation_id, i.idempotency_key
			FROM account_deliveries d JOIN account_recovery_tasks r ON r.id=d.recovery_task_id
			JOIN sub2_imports i ON i.account_id=d.account_id AND i.destination_key=d.destination_key WHERE r.state='completed'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var claims, finishes []time.Duration
		mu.Lock()
		defer mu.Unlock()
		for rows.Next() {
			var claim, finish, source, version, applied, id int64
			var operation, key string
			if err := rows.Scan(&claim, &finish, &source, &version, &applied, &id, &operation, &key); err != nil {
				t.Fatal(err)
			}
			a := remote[id]
			if createCounts[source] != 1 || a == nil || a.operation != operation || a.idempotencyKey != key ||
				a.f.applyCalls != 1 || a.f.testCalls != 1 || !a.f.schedule || version != applied {
				t.Fatalf("account %d did not settle with exactly one create and writeback at the intended version", source)
			}
			claims = append(claims, time.Duration(claim)*time.Millisecond)
			finishes = append(finishes, time.Duration(finish)*time.Millisecond)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(claims) != size || len(remote) != size || peakPosts.Load() != int32(workers) || browserLogins.Load() != 0 {
			t.Fatalf("checked %d/%d accounts, remote=%d, peak posts=%d, browser logins=%d", len(claims), size, len(remote), peakPosts.Load(), browserLogins.Load())
		}
		sort.Slice(claims, func(i, j int) bool { return claims[i] < claims[j] })
		sort.Slice(finishes, func(i, j int) bool { return finishes[i] < finishes[j] })
		p50 := func(x []time.Duration) time.Duration { return (x[(size-1)/2] + x[size/2]) / 2 }
		// The race detector changes the share of time spent in SQLite. Log
		// timings and assert on overlap and remote effects in both builds.
		t.Logf("workers=%d n=%d first claim p50=%s p90=%s end-to-end p50=%s p90=%s batch=%s", workers, size,
			p50(claims), claims[(9*size-1)/10], p50(finishes), finishes[(9*size-1)/10], makespan.Round(time.Millisecond))
	}
	t.Run("serial", func(t *testing.T) { run(t, 1) })
	t.Run("parallel", func(t *testing.T) { run(t, deliveryWorkerCount) })
}
