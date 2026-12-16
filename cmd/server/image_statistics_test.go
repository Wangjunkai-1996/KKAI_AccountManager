package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestImageStatisticsDelay(t *testing.T) {
	var s imageStatistics
	for _, step := range []struct{ elapsed, want time.Duration }{
		{time.Second, 20 * time.Second},
		{5 * time.Second, 25 * time.Second},
		{time.Second, 23750 * time.Millisecond},
		{time.Minute, 90 * time.Second},
	} {
		if got := s.delay(step.elapsed); got != step.want {
			t.Fatalf("delay = %s, want %s", got, step.want)
		}
	}
}

func TestImageStatisticsReadOnly(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/internal/accounts" || r.URL.RawQuery != "report=statistics&source_instance=local" {
			t.Errorf("unexpected statistics request: %s %s", r.Method, r.URL)
		}
		n := calls.Add(1)
		if n == 2 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(429)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"source_instance": "local", "target_instance": "test", "as_of": time.Now().UTC(),
			"accounts": 1155 - n, "recorded_quota": 1300 - n, "unknown_quota": 2,
		})
	}))
	defer upstream.Close()
	s := imageStatistics{client: &imageSupplyClient{base: upstream.URL, http: upstream.Client(), source: "local", target: "test"}}
	results := make(chan imageReportResponse, 8)
	for range cap(results) {
		go func() { results <- s.snapshot(context.Background()) }()
	}
	for range cap(results) {
		if res := <-results; res.Failed || res.Snapshot == nil || res.Snapshot.Accounts != 1154 || res.AfterMS < 1000 {
			t.Fatalf("first report: %+v", res)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("parallel viewers triggered multiple reads")
	}
	first := *s.last
	s.next = time.Time{}
	failed := s.snapshot(t.Context())
	if !failed.Failed || *failed.Snapshot != first || failed.AfterMS < 119000 {
		t.Fatalf("failed refresh lost history or retry limit: %+v", failed)
	}
	s.next = time.Time{}
	w := httptest.NewRecorder()
	s.handle(w, httptest.NewRequest("GET", "/api/image-supply/statistics", nil))
	var result imageReportResponse
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &result) != nil ||
		result.Failed || result.Snapshot == nil || result.Snapshot.Accounts != 1152 || result.Snapshot.RecordedQuota != 1297 ||
		result.Snapshot.UnknownQuota != 2 || strings.Contains(w.Body.String(), "instance") {
		t.Fatalf("new report: %s", w.Body.String())
	}
}

func TestImageStatisticsInvalid(t *testing.T) {
	const valid = `{"source_instance":"local","target_instance":"test","as_of":"NOW","accounts":2,"recorded_quota":3,"unknown_quota":1}`
	for _, change := range [][2]string{
		{"local", "other"}, {"test", "other"}, {"NOW", "2020-01-01T00:00:00Z"},
		{`"accounts":2`, `"accounts":2,"accounts":2`}, {`"accounts":2`, `"accounts":null`},
		{`"recorded_quota":3`, `"recorded_quota":-1`}, {`"unknown_quota":1`, `"unknown_quota":2`},
		{`"unknown_quota":1`, `"unknown_quota":3`}, {`"unknown_quota":1`, `"rows":[]`},
	} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := strings.Replace(valid, change[0], change[1], 1)
			_, _ = w.Write([]byte(strings.Replace(body, "NOW", time.Now().UTC().Format(time.RFC3339Nano), 1)))
		}))
		s := imageStatistics{client: &imageSupplyClient{base: upstream.URL, http: upstream.Client(), source: "local", target: "test"}}
		result := s.snapshot(t.Context())
		upstream.Close()
		if !result.Failed || result.Snapshot != nil {
			t.Errorf("accepted invalid report: %v", change)
		}
	}
}
