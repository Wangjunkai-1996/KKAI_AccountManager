package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestPlusSyncStandardUsageWindows(t *testing.T) {
	now := time.Date(2026, 12, 17, 8, 0, 0, 0, plusZone)
	old, used, total, zero := 12.0, 100.0, 112.0, 0.0
	row := store.PlusCost{StartedAt: now.Add(-24 * time.Hour).Unix()}
	stats := recentAccountCost{readAt: now, TotalStandardCost: &total, history: []plusUsageDay{
		{"2026-12-15", &old}, {"2026-12-16", &zero}, {"2026-12-17", &used},
	}}
	check := func(want float64, ok bool) {
		t.Helper()
		if got, valid := plusStandardUsage(row, stats, false); valid != ok || got != want {
			t.Fatalf("usage = %v, %v, want %v, %v", got, valid, want, ok)
		}
	}
	check(100, true) // A linked ID has pre-existing usage on earlier dates.
	row.USD, row.CheckedAt = &total, now.Unix()-1
	check(0, false) // Filtered usage also cannot fall within the same day.
	row.USD, row.CheckedAt = nil, 0
	stats.history[0].Date = "2026-12-16"
	check(0, false) // Duplicate date.
	stats.history[1].Date = "2026-12-15"
	check(0, false) // First day cannot be split.
	stats.history = stats.history[1:]
	check(0, false) // The daily total is incomplete.
	row.StartedAt = now.AddDate(0, 0, -90).Unix()
	check(112, true) // All 90 requested days now belong to this account.
	row.EndedAt = now.Add(-5 * time.Second).Unix()
	check(0, false) // A background read after manual closure is not the close receipt.
	row.EndedAt = now.Add(-time.Minute).Unix()
	check(0, false) // Delayed close, no proof of the last day's amount.
	row.CheckedAt, row.USD = row.EndedAt-1, &total
	check(112, true)
	stats.TotalStandardCost = &zero
	check(0, false) // A failed source may respond with a spurious zero.
	stats.TotalStandardCost = &total
	stats.readAt = now.AddDate(0, 0, 1)
	check(0, false) // A later read already lost the first requested day.
	row.StartedAt = now.AddDate(0, 0, -2).Unix()
	row.USD = nil
	row.Exclusive = true
	stats.history = []plusUsageDay{{"2026-12-16", &used}, {"2026-12-18", &old}}
	check(100, true) // A closed interval with no spend on its last day.
	stats.Stale = true
	check(0, false)
}

func plusSyncFixture(t *testing.T, handler http.HandlerFunc) (*sub2ImportService, int64) {
	t.Helper()
	history, id := testOAuthStore(t)
	binding, _, err := history.CreateOrGetSub2Import(t.Context(), "test", id, "batch-fixture", "batch-key", []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if err := history.UpdateSub2Import(t.Context(), binding.ID, "imported", true, 42, ""); err != nil {
		t.Fatal(err)
	}
	remote := httptest.NewServer(handler)
	t.Cleanup(remote.Close)
	return &sub2ImportService{store: history, destinationKey: "test", baseURL: remote.URL, adminAPIKey: "fixture", client: remote.Client()}, id
}

func TestPlusSyncFreshClose(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed=%t", fail), func(t *testing.T) {
			var calls atomic.Int32
			s, id := plusSyncFixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/admin/accounts/42/stats?days=90" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				amount := 92
				if calls.Add(1) > 1 {
					if fail {
						http.Error(w, "unavailable", 503)
						return
					}
					amount = 100
				}
				fmt.Fprintf(w, `{"code":0,"data":{"summary":{"days":91,"total_cost":50,"total_standard_cost":%d,"total_requests":3,"total_tokens":20}}}`, amount)
			})
			read := func() store.PlusCost {
				t.Helper()
				got, err := s.store.GetPlusCost(t.Context(), "test", id)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			s.plusEnabled.Store(true)
			recentAccountCostRequest(t, s, "GET", fmt.Sprintf("?account_ids=%d", id))
			active := read()
			if !active.Exclusive || active.USD == nil || *active.USD != 92 || active.Settled {
				t.Fatalf("active snapshot: %+v", active)
			}
			s.syncPlusCost(t.Context(), active, false)
			if _, err := s.store.EndPlusCost(t.Context(), active.ID, "结束"); err != nil {
				t.Fatal(err)
			}
			s.syncPlusCost(t.Context(), read(), true)
			got := read()
			if calls.Load() != 2 || got.USD == nil || got.Settled == fail || got.Review != fail ||
				(fail && *got.USD != 92) || (!fail && *got.USD != 100) {
				t.Fatalf("final snapshot: %+v, requests %d", got, calls.Load())
			}
		})
	}
}

func TestPlusSyncCleanup(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failed=%t", fail), func(t *testing.T) {
			history, binding := officialCleanupFixture(t)
			var deleted, checked atomic.Bool
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /admin/accounts/42":
					if deleted.Load() {
						w.WriteHeader(404)
						io.WriteString(w, `{"code":404,"message":"account not found"}`)
						return
					}
					io.WriteString(w, `{"code":0,"data":{"id":42,"platform":"openai","type":"oauth","schedulable":false,"updated_at":"2026-11-20T00:00:00Z","credentials":{"email":"sub2@example.com","chatgpt_account_id":"chatgpt-1"}}}`)
				case "GET /admin/accounts/42/stats":
					checked.Store(true)
					if fail {
						w.WriteHeader(503)
						return
					}
					io.WriteString(w, `{"code":0,"data":{"summary":{"days":90,"total_cost":0,"total_standard_cost":0,"total_requests":0,"total_tokens":0}}}`)
				case "GET /admin/accounts":
					io.WriteString(w, `{"code":0,"data":{"items":[{"id":42}],"total":1}}`)
				case "DELETE /admin/accounts/42":
					if !checked.Load() {
						t.Error("did not check usage before cleanup")
					}
					deleted.Store(true)
					io.WriteString(w, `{"code":0}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
			}))
			defer remote.Close()
			s := &sub2ImportService{store: history, destinationKey: "test", baseURL: remote.URL, adminAPIKey: "fixture", client: remote.Client()}
			s.plusEnabled.Store(true)
			if err := s.deleteDeletedAccount(t.Context(), binding.AccountID, binding.CredentialVersion); err != nil {
				t.Fatal(err)
			}
			got, err := history.GetPlusCost(t.Context(), "test", binding.AccountID)
			if err != nil || !deleted.Load() || got.Settled == fail || (fail && got.USD != nil) || (!fail && (got.USD == nil || *got.USD != 0)) {
				t.Fatalf("unexpected cleanup or amount: %+v, %v", got, err)
			}
		})
	}
}

func TestPlusSyncStop(t *testing.T) {
	started := make(chan struct{}, 1)
	s, _ := plusSyncFixture(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
	})
	s.startPlusSync()
	defer s.Stop()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("background sync did not start")
	}
	s.Stop()
}

func TestPlusSyncStaleUsage(t *testing.T) {
	s, _ := plusSyncFixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("ledger must be local") })
	now := time.Date(2026, 12, 18, 0, 10, 0, 0, plusZone)
	usd := 100.0
	rows := []store.PlusCost{
		{RemoteID: 1, CheckedAt: now.Unix(), USD: &usd},
		{RemoteID: 2, CheckedAt: now.Add(-11 * time.Minute).Unix(), USD: &usd},
		{RemoteID: 3, CheckedAt: now.Unix(), USD: &usd},
		{Settled: true, CheckedAt: 1, USD: &usd},
		{RemoteID: 4, CheckedAt: now.Unix() - 60, USD: &usd},
		{RemoteID: 5, CheckedAt: now.Unix(), USD: &usd},
		{RemoteID: 6, CheckedAt: now.Unix(), USD: &usd},
	}
	s.cacheRecentAccountCost(3, recentAccountCost{}, false)
	s.cacheRecentAccountCost(4, recentAccountCost{readAt: now}, true)
	s.cacheRecentAccountCost(5, recentAccountCost{}, true)
	s.cacheRecentAccountCost(6, recentAccountCost{readAt: now}, true)
	s.markStalePlusCosts(rows, now)
	for i, want := range []bool{false, true, true, false, true, true, false} {
		if rows[i].Review != want || *rows[i].USD != 100 {
			t.Fatalf("unexpected freshness at %d: %+v", i, rows[i])
		}
	}
}
