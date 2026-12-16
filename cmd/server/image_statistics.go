package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// These totals describe the ledger at AsOf. They carry no per-account data
// and cannot serve as receipts for reconciliation or recovery.
type imageReport struct {
	AsOf          time.Time `json:"as_of"`
	Accounts      int64     `json:"accounts"`
	RecordedQuota int64     `json:"recorded_quota"`
	UnknownQuota  int64     `json:"unknown_quota"`
}

func (c *imageSupplyClient) readReport(ctx context.Context) (*imageReport, error) {
	query := url.Values{"source_instance": {c.source}, "report": {"statistics"}}
	var raw json.RawMessage
	if err := c.call(ctx, http.MethodGet, "/internal/accounts?"+query.Encode(), nil, &raw); err != nil {
		return nil, err
	}
	fields, err := imageListFields(raw)
	var report imageReport
	var source, target string
	invalid := &imageManagementError{code: "invalid_response"}
	if err != nil || len(fields) != 6 ||
		json.Unmarshal(fields["source_instance"], &source) != nil || source != c.source ||
		json.Unmarshal(fields["target_instance"], &target) != nil || target != c.target ||
		json.Unmarshal(fields["as_of"], &report.AsOf) != nil || report.AsOf.IsZero() {
		return nil, invalid
	}
	for name, n := range map[string]*int64{
		"accounts": &report.Accounts, "recorded_quota": &report.RecordedQuota, "unknown_quota": &report.UnknownQuota,
	} {
		if string(fields[name]) == "null" || json.Unmarshal(fields[name], n) != nil || *n < 0 || *n > imageMaxInteger {
			return nil, invalid
		}
	}
	if report.UnknownQuota > report.Accounts || report.UnknownQuota == report.Accounts && report.RecordedQuota != 0 {
		return nil, invalid
	}
	report.AsOf = report.AsOf.UTC()
	return &report, nil
}

// One immutable aggregate per service, refreshed only while a viewer asks for it.
type imageStatistics struct {
	client *imageSupplyClient
	mu     sync.Mutex
	last   *imageReport
	next   time.Time
	mean   time.Duration
	failed bool
}

type imageReportResponse struct {
	Snapshot *imageReport `json:"snapshot"`
	Failed   bool         `json:"refresh_failed"`
	AfterMS  int64        `json:"refresh_after_ms"`
}

func (s *imageStatistics) delay(elapsed time.Duration) time.Duration {
	if s.mean == 0 {
		s.mean = elapsed
	} else {
		s.mean += (elapsed - s.mean) / 4
	}
	return min(90*time.Second, 15*time.Second+5*s.mean)
}

func (s *imageStatistics) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		confirmationError(w, 405, "method_not_allowed", "仅支持 GET")
		return
	}
	if !validQuery(r) {
		confirmationError(w, 400, "invalid_request", "统计不接受查询参数")
		return
	}
	if s.client == nil {
		confirmationError(w, 503, "not_configured", "尚未配置图服统计")
		return
	}
	result := s.snapshot(r.Context())
	if r.Context().Err() == nil {
		confirmationJSON(w, 200, result)
	}
}

func (s *imageStatistics) snapshot(ctx context.Context) imageReportResponse {
	// Only report readers share this lock. Serialize the bounded fetch so
	// simultaneous tabs cannot start competing scans of the same ledger.
	s.mu.Lock()
	defer s.mu.Unlock()
	start := time.Now()
	if !start.Before(s.next) && ctx.Err() == nil {
		s.refresh(ctx, start)
	}
	return imageReportResponse{s.last, s.failed, max(1000, time.Until(s.next).Milliseconds())}
}

func (s *imageStatistics) refresh(ctx context.Context, start time.Time) {
	read, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	report, err := s.client.readReport(read)
	if ctx.Err() != nil {
		return
	}
	now := time.Now()
	// A new snapshot must date from this request, allowing small clock skew.
	const skew = 5 * time.Second
	s.failed = err != nil || report.AsOf.After(now.Add(skew)) || report.AsOf.Before(start.Add(-skew)) ||
		s.last != nil && report.AsOf.Before(s.last.AsOf)
	if s.failed {
		delay := 30 * time.Second
		if remote, ok := err.(*imageManagementError); ok {
			delay = max(delay, remote.retryAfter)
		}
		s.next = now.Add(delay)
		return
	}
	s.last = report
	s.next = now.Add(s.delay(now.Sub(start)))
}
