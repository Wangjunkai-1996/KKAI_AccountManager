package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestBoundDeliveryGroupFailuresKeepSchedulePaused(t *testing.T) {
	for _, mode := range []string{"unavailable", "write unconfirmed", "readback mismatch", "identity changed", "probe failed"} {
		t.Run(mode, func(t *testing.T) {
			f, worker, delivery := newBoundDeliveryFixture(t)
			ctx := context.Background()
			delivery.Options.BoundGroupID = 7
			options, _ := json.Marshal(delivery.Options)
			if _, err := f.db.Exec("UPDATE account_deliveries SET options_json=? WHERE id=?", string(options), delivery.ID); err != nil {
				t.Fatal(err)
			}
			if mode == "probe failed" {
				f.probeOK = false
			}
			puts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/admin/groups/all" {
					groups := []any{}
					if mode != "unavailable" {
						groups = append(groups, map[string]any{"id": 7, "name": "selected", "platform": "openai", "status": "active"})
					}
					writeRecoveryEnvelope(w, groups)
					return
				}
				if r.URL.Path == "/admin/accounts/901" {
					if r.Method == http.MethodPut {
						puts++
						if mode == "write unconfirmed" {
							w.WriteHeader(503)
							return
						}
						writeRecoveryEnvelope(w, map[string]any{})
						return
					}
					rec := httptest.NewRecorder()
					f.handle(rec, r)
					var result struct{ Data map[string]any }
					if err := json.NewDecoder(rec.Body).Decode(&result); err != nil {
						t.Error(err)
						w.WriteHeader(500)
						return
					}
					result.Data["group_ids"] = []int{9}
					if mode == "identity changed" && f.testCalls > 0 {
						result.Data["id"] = 902
					}
					writeRecoveryEnvelope(w, result.Data)
					return
				}
				f.handle(w, r)
			}))
			defer server.Close()
			f.service.sub2.baseURL, f.service.sub2.client = server.URL, server.Client()
			worker.runOnce()
			delivery, err := f.store.GetAccountDelivery(ctx, delivery.ID)
			if err != nil || delivery.RecoveryTaskID == 0 {
				t.Fatalf("handoff: %v %+v", err, delivery)
			}
			task, err := f.store.ClaimAccountRecoveryTask(ctx, delivery.RecoveryTaskID)
			if err != nil {
				t.Fatal(err)
			}
			f.service.process(task)
			task, err = f.store.GetAccountRecoveryTaskByID(ctx, task.ID)
			if err != nil || task.State == store.RecoveryCompleted || f.schedule {
				t.Fatalf("unsafe completion: %v %+v", err, task)
			}
			want := 0
			if mode == "write unconfirmed" || mode == "readback mismatch" {
				want = 1
			}
			if puts != want {
				t.Fatalf("group writes=%d want=%d", puts, want)
			}
		})
	}
}
