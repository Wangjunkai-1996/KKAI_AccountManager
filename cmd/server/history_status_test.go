package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestHistoryLocalSnapshotAndPageRefresh(t *testing.T) {
	db, id := testOAuthStore(t)
	ctx := context.Background()
	other, err := db.UpsertCredentials(ctx, store.Credentials{Email: "other@example.test", Password: "fixture-only"})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		destination     string
		account, remote int64
	}{
		{"test", id, 42}, {"test", other.ID, 43}, {"other", id, 44},
	} {
		if _, err := db.LinkSub2Account(ctx, item.destination, item.account, item.remote, fmt.Sprintf("linked-test-%d", item.remote)); err != nil {
			t.Fatal(err)
		}
	}
	var details, usage atomic.Int32
	var fail atomic.Bool
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/accounts/42":
			details.Add(1)
			if fail.Load() {
				w.WriteHeader(503)
				return
			}
			fmt.Fprint(w, `{"code":0,"data":{"id":42,"platform":"openai","type":"oauth","name":"Fixture","status":"active","schedulable":true,"error_message":"","auto_pause_on_expired":true,"expires_at":null,"temp_unschedulable_until":null,"temp_unschedulable_reason":null,"rate_limit_reset_at":null,"overload_until":null,"extra":{},"egress_mode":"pool","egress_pool":{"primary_route_id":12,"route_ids":[12,13]},"credentials":{"email":"sub2@example.com","access_token":"do-not-serialize"}}}`)
		case "/admin/accounts/usage/batch":
			usage.Add(1)
			var req struct {
				IDs []int64 `json:"account_ids"`
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.IDs) != 1 || req.IDs[0] != 42 {
				t.Error("usage was not limited to the page")
			}
			fmt.Fprint(w, `{"code":0,"data":{"usage":{"42":{"five_hour":{"utilization":77}}}}}`)
		default:
			t.Errorf("unexpected remote call: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer remote.Close()
	prev, oldDB := sub2Importer, loginHistory
	defer func() { sub2Importer, loginHistory = prev, oldDB }()
	loginHistory = db
	sub2Importer = &sub2ImportService{store: db, baseURL: remote.URL, adminAPIKey: "fixture", client: remote.Client(), destinationKey: "test"}
	get := func(handler http.HandlerFunc, url string, result any) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest("GET", url, nil))
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "do-not-serialize") || json.Unmarshal(rec.Body.Bytes(), result) != nil {
			t.Fatalf("invalid or unsafe response HTTP %d", rec.Code)
		}
	}
	list := func() historyListResponse {
		var p historyListResponse
		get(handleHistory(), "/api/history?view=local", &p)
		if !p.Success || !p.DeferredStatuses || !p.ImportsAvailable || len(p.Data) != 2 || len(p.Imports) != 2 {
			t.Fatal("incomplete or cross-destination list")
		}
		return p
	}
	page := func(query string) sub2AccountStatus {
		var p historyStatusResponse
		get(sub2Importer.handleHistoryStatuses, fmt.Sprintf("/api/history/status?account_ids=%d,%d%s", id, id, query), &p)
		if !p.Success || len(p.Imports) != 1 || len(p.Statuses) != 1 || p.Versions[id] == 0 {
			t.Fatal("invalid page scope or version")
		}
		return p.Statuses[id]
	}
	if len(list().Sub2Statuses) != 0 || details.Load() != 0 || usage.Load() != 0 {
		t.Fatal("local list contacted Sub2")
	}
	if !page("&background=1").Exists || details.Load() != 1 || usage.Load() != 0 {
		t.Fatal("offscreen request must skip usage")
	}
	current := page("")
	if current.Quota == nil || details.Load() != 1 || usage.Load() != 1 {
		t.Fatal("page did not reuse details or refresh quota")
	}
	if s := list().Sub2Statuses[id]; s.Name != "Fixture" || s.Stale || s.Quota == nil || usage.Load() != 1 {
		t.Fatal("snapshot not reused")
	}
	if current.PrimaryRouteID != 12 || current.SchedulingVerified {
		t.Fatal("cached history must only show the configured primary")
	}
	current = page("&verify_binding=1")
	if !current.SchedulingVerified || details.Load() != 2 || usage.Load() != 1 {
		t.Fatalf("binding verification must read fresh status without usage: %+v", current)
	}
	fail.Store(true)
	sub2Importer.statusCache = nil
	if s := page("&verify_binding=1"); s.SchedulingVerified || !s.Stale || !s.Unknown || s.Quota == nil || !s.CheckedAt.Equal(current.CheckedAt) {
		t.Fatal("failure lost last known data or advanced freshness")
	}
	entry := sub2Importer.historyCache[id]
	entry.version++
	sub2Importer.historyCache[id] = entry
	if len(list().Sub2Statuses) != 0 {
		t.Fatal("old credential snapshot reused")
	}
	entry.version--
	entry.operation = "another-operation"
	sub2Importer.historyCache[id] = entry
	if len(list().Sub2Statuses) != 0 {
		t.Fatal("old binding snapshot reused")
	}
	entry.status.CheckedAt = time.Now().Add(-16 * time.Minute)
	sub2Importer.historyCache[id] = entry
	list()
	if len(sub2Importer.historyCache) != 0 {
		t.Fatal("expired entries retained")
	}
}

func TestHistoryLocalStatusScopeRequired(t *testing.T) {
	s := &sub2ImportService{}
	for _, q := range []string{"", "account_ids=0", "account_ids=1,-2", "account_ids=" + strings.Repeat("1,", 100) + "2"} {
		rec := httptest.NewRecorder()
		s.handleHistoryStatuses(rec, httptest.NewRequest("GET", "/api/history/status?"+q, nil))
		if rec.Code != 400 {
			t.Fatalf("invalid scope %q returned %d", q, rec.Code)
		}
	}
}
