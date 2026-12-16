package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestImageRecoverySnapshot(t *testing.T) {
	const version = `,"snapshot_revision":"epoch-1"`
	page := func(start, end int, cursor, revision string) string {
		var rows []string
		for i := start; i <= end; i++ {
			rows = append(rows, fmt.Sprintf(`{"account_id":%d,"source_instance":"src","operation_id":"op-%d","state":"paused","desired_state":"paused","accepted_revision":2,"active_revision":2}`, i, i))
		}
		return `{"target_instance":"dst","rows":[` + strings.Join(rows, ",") + `],"next_after_account_id":` + cursor + revision + "}"
	}
	first := page(1, 25, "25", version)
	last := page(26, 26, "null", version)
	changed := strings.Replace(first, "epoch-1", "epoch-2", 1)
	replanned := strings.Replace(first, `"state":"paused"`, `"next_check_at":"2026-12-15T10:01:00Z","state":"paused"`, 1)
	for _, tc := range []struct {
		name      string
		responses []string
		want      string
		count     int
	}{
		{"legacy_single", []string{page(1, 25, "null", "")}, "", 25},
		{"single_with_revision", []string{page(1, 25, "null", version)}, "", 25},
		{"empty", []string{page(1, 0, "null", version)}, "evidence_incomplete", 0},
		{"multiple", []string{first, last, first}, "snapshot_unavailable", 0},
		{"replanned", []string{first, last, replanned}, "snapshot_unavailable", 0},
		{"legacy_first", []string{page(1, 25, "25", "")}, "snapshot_unavailable", 0},
		{"legacy_final", []string{first, page(26, 26, "null", "")}, "snapshot_unavailable", 0},
		{"invalid_version", []string{first, page(26, 26, "null", `,"snapshot_revision":"bad value"`)}, "snapshot_unavailable", 0},
		{"duplicate_version", []string{first, page(26, 26, "null", version+version)}, "snapshot_unavailable", 0},
		{"version_changed", []string{first, strings.Replace(last, "epoch-1", "epoch-2", 1)}, "snapshot_changed", 0},
		{"invalid_cursor", []string{first, page(26, 26, "25", version)}, "cursor_invalid", 0},
		{"empty_next_page", []string{first, page(26, 25, "null", version)}, "cursor_invalid", 0},
		{"duplicate_row", []string{first, page(25, 26, "null", version)}, "evidence_incomplete", 0},
		{"reread_missing_version", []string{first, last, page(1, 25, "25", "")}, "snapshot_unavailable", 0},
		{"reread_revision", []string{first, last, changed}, "snapshot_changed", 0},
		{"reread_target", []string{first, last, strings.Replace(first, "dst", "other", 1)}, "evidence_incomplete", 0},
		{"reread_cursor", []string{first, last, page(1, 25, "24", version)}, "cursor_invalid", 0},
		{"reread_end", []string{first, last, page(1, 25, "null", version)}, "snapshot_changed", 0},
		{"reread_different_receipt", []string{first, last, strings.Replace(first, "op-25", "other", 1)}, "snapshot_changed", 0},
		{"reread_same_count", []string{first, last, page(2, 26, "26", version)}, "snapshot_changed", 0},
		{"reread_failed", []string{first, last, "unavailable"}, "evidence_incomplete", 0},
		{"reread_timeout", []string{first, last, "timeout"}, "check_timeout", 0},
		{"read_timeout", []string{first, "read_timeout"}, "check_timeout", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := imageSupplyClient{base: "http://fixture.invalid", source: "src", target: "dst",
				http: &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
					if calls >= len(tc.responses) {
						t.Fatalf("unexpected request number %d", calls+1)
					}
					after := 0
					if calls == 1 {
						after = 25
					}
					q := r.URL.Query()
					if r.Method != http.MethodGet || r.URL.Path != "/internal/accounts" || len(q) != 3 ||
						q.Get("source_instance") != "src" || q.Get("limit") != "25" || q.Get("after_account_id") != strconv.Itoa(after) {
						t.Fatal("unexpected recovery request")
					}
					if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 15*time.Second {
						t.Fatal("missing request budget")
					}
					body := tc.responses[calls]
					calls++
					switch body {
					case "timeout":
						return nil, context.DeadlineExceeded
					case "read_timeout":
						return &http.Response{StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(context.DeadlineExceeded))}, nil
					case "unavailable":
						return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
			rows, code := client.recoverySnapshot(context.Background())
			if code != tc.want || calls != len(tc.responses) || len(rows) != tc.count || code != "" && rows != nil {
				t.Fatalf("code=%q rows=%d reads=%d", code, len(rows), calls)
			}
			for i := 1; i <= tc.count; i++ {
				row := rows[int64(i)]
				if row.OperationID != fmt.Sprintf("op-%d", i) || row.NextCheckAt != nil {
					t.Fatal("original page contents lost or overwritten")
				}
			}
		})
	}
}

func TestImageRecoverySnapshotExpired(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer cancel()
	if rows, code := (&imageSupplyClient{}).recoverySnapshot(ctx); rows != nil || code != "check_timeout" {
		t.Fatalf("expired snapshot: code=%q rows=%d", code, len(rows))
	}
}

func TestImageRecoverySnapshotRestart(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	reads := []struct{ after, revision, id, next string }{
		{"0", "previous", "1", "1"}, {"1", "previous", "2", "null"},
		{"0", "current", "3", "3"}, {"3", "current", "4", "4"}, {"4", "current", "5", "null"},
		{"0", "current", "3", "3"},
	}
	calls := 0
	client := imageSupplyClient{base: "http://fixture.invalid", source: "src", target: "dst",
		http: &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
			if calls >= len(reads) || r.Method != http.MethodGet || r.URL.Query().Get("after_account_id") != reads[calls].after {
				t.Fatal("unexpected request during recovery restart")
			}
			page := reads[calls]
			calls++
			if calls == 2 {
				stop()
			}
			body := fmt.Sprintf(`{"target_instance":"dst","snapshot_revision":%q,"rows":[{"source_instance":"src","account_id":%s,"operation_id":"op-%s"}],"next_after_account_id":%s}`,
				page.revision, page.id, page.id, page.next)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
	if rows, code := client.recoverySnapshot(ctx); rows != nil || code != "evidence_incomplete" || calls != 2 {
		t.Fatal("canceled read retained evidence")
	}
	view := client.readRecoveryView(context.Background())
	rows := view.rows
	if view.block != "" || len(rows) != 3 || rows[3].AccountID != 3 || rows[4].AccountID != 4 || rows[5].AccountID != 5 || calls != len(reads) {
		t.Fatal("new read did not return exactly the new snapshot")
	}
	if evidence, code := view.evidence(); evidence != nil || code != "snapshot_unavailable" {
		t.Fatal("short pages were mistaken for a single page after restart")
	}
}
