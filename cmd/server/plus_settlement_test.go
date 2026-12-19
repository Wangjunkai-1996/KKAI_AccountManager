package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestPlusSettlementRetriesAfterRemoteMissing(t *testing.T) {
	now := time.Date(2026, 12, 19, 14, 0, 0, 0, plusZone)
	start := now.Add(-28 * time.Hour)
	end := now.Add(-32 * time.Minute)
	dir := t.TempDir()
	path := filepath.Join(dir, "accounts.db")
	history, err := store.Open(path, filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	ctx := t.Context()
	_, attempt, err := history.BeginAttempt(ctx, store.Credentials{Email: "settle@example.test", Password: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	if err := history.FinishAttempt(ctx, attempt.ID, true, &store.Result{PlanType: "plus"}, nil); err != nil {
		t.Fatal(err)
	}
	account, err := history.GetAccount(ctx, "settle@example.test")
	if err != nil {
		t.Fatal(err)
	}
	_, err = history.LinkSub2Account(ctx, "test", account.ID, 42, "linked-42")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`UPDATE plus_costs SET started_at=?, ended_at=?, usd=21.2770957, checked_at=?;
		UPDATE sub2_imports SET state='remote_missing'`, start.Unix(), end.Unix(), end.Add(-5*time.Minute).Unix())
	if err != nil {
		t.Fatal(err)
	}

	var requests atomic.Int32
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/admin/usage" || query.Get("account_id") != "42" ||
			query.Get("start_date") != "2026-12-18" || query.Get("end_date") != "2026-12-19" {
			t.Errorf("unexpected query %s", r.URL)
		}
		if requests.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":{"page":1,"page_size":100,"total":4,"items":[
			{"id":1,"account_id":42,"created_at":%q,"total_cost":9},
			{"id":2,"account_id":42,"created_at":%q,"total_cost":21.2770957},
			{"id":3,"account_id":42,"created_at":%q,"total_cost":0.0061164},
			{"id":4,"account_id":42,"created_at":%q,"total_cost":99}
		]}}`, start.Add(-time.Nanosecond).Format(time.RFC3339Nano), start.Format(time.RFC3339Nano),
			end.Add(-time.Nanosecond).Format(time.RFC3339Nano), end.Format(time.RFC3339Nano))
	}))
	defer remote.Close()
	s := &sub2ImportService{store: history, destinationKey: "test", baseURL: remote.URL, adminAPIKey: "fixture", client: remote.Client()}
	s.settleEndedPlusCosts(ctx, end.Add(time.Minute)) // let async log writers finish
	s.settleEndedPlusCosts(ctx, now)
	row, err := history.GetPlusCost(ctx, "test", account.ID)
	if err != nil || requests.Load() != 1 || row.Settled || row.RemoteID != 0 || row.USD == nil || *row.USD != 21.2770957 {
		t.Fatalf("failed read changed ledger: %+v, %v", row, err)
	}
	s.settleEndedPlusCosts(ctx, now.Add(time.Minute))
	s.settleEndedPlusCosts(ctx, now.Add(2*time.Minute))
	row, err = history.GetPlusCost(ctx, "test", account.ID)
	if err != nil || requests.Load() != 2 || !row.Settled || row.Review || row.USD == nil || fmt.Sprintf("%.8f", *row.USD) != "21.28321210" {
		t.Fatalf("frozen settlement: %+v, %v", row, err)
	}
}

func TestPlusSettlementAggregatesFullDaysAndChecksBoundaryPagination(t *testing.T) {
	start := time.Date(2026, 12, 15, 13, 0, 0, 0, plusZone)
	end := start.AddDate(0, 0, 3)
	for _, drift := range []bool{false, true} {
		t.Run(fmt.Sprintf("drift=%t", drift), func(t *testing.T) {
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch r.URL.Path {
				case "/admin/usage/stats":
					if q.Get("start_date") != "2026-12-16" || q.Get("end_date") != "2026-12-17" || q.Get("nocache") != "true" {
						t.Errorf("unexpected full-day query %s", r.URL)
					}
					fmt.Fprint(w, `{"code":0,"data":{"total_requests":2,"total_cost":13}}`)
				case "/admin/usage":
					day, _ := time.ParseInLocation(time.DateOnly, q.Get("start_date"), plusZone)
					total, page, count := 1, 1, 1
					if day.Equal(plusDay(start)) {
						total, count = 101, 100
						if q.Get("page") == "2" {
							page, count = 2, 1
							if drift {
								total++
							}
						}
					}
					items := make([]map[string]any, 0, count)
					for i := 1; i <= count; i++ {
						items = append(items, map[string]any{"id": (page-1)*100 + i, "account_id": 42, "created_at": day.Add(12*time.Hour - time.Duration(day.Day()-15)*time.Hour), "total_cost": 1})
					}
					json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"total": total, "page": page, "page_size": 100, "items": items}})
				default:
					t.Errorf("unexpected route %s", r.URL)
				}
			}))
			defer remote.Close()
			s := &sub2ImportService{baseURL: remote.URL, adminAPIKey: "fixture", client: remote.Client()}
			// First-day requests are before start; the last-day request is before end.
			if got, ok := s.readPlusSettlement(t.Context(), 42, start, end); ok == drift || (!drift && got != 14) {
				t.Fatalf("cost = %v, valid = %v", got, ok)
			}
		})
	}
}
