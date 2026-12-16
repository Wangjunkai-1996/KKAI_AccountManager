package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const recoveryTestEpoch = "0123456789abcdef0123456789abcdef"

func recoveryTestRow(id int, operation, state string, rowRevision, usageRevision int, extra string) string {
	return fmt.Sprintf(`{"account_id":%d,"source_instance":"src","operation_id":%q,"state":%q,"desired_state":"active","accepted_revision":2,"active_revision":2,"credential_revision":1,"web_user_id":"user-%d","workspace_id":"workspace-%d","plan_type":"free","row_revision":%d,"usage_revision":%d,"recent_usage":[],"cycle_success_ranges":[]%s}`,
		id, operation, state, id, id, rowRevision, usageRevision, extra)
}

func recoveryTestPage(first, last int, next, inventory, snapshot, asOf, rowExtra string) string {
	var rows []string
	for id := first; id <= last; id++ {
		if inventory == "" {
			rows = append(rows, fmt.Sprintf(`{"account_id":%d,"source_instance":"src","operation_id":"op-%d","state":"paused","desired_state":"paused","accepted_revision":2,"active_revision":2}`, id, id))
			continue
		}
		rowRevision := id
		if (rowExtra == "quota_changed" || rowExtra == "quota_state_changed" || rowExtra == "next_check_changed") && id == last {
			rowRevision++
		}
		usageRevision := 0
		state := "ready"
		if rowExtra == "quota_state_changed" && id == last {
			state = "quota_wait"
		}
		if rowExtra == "quota_changed" && id == last {
			usageRevision++
		}
		extra := ""
		if rowExtra == "projection_a" || rowExtra == "projection_b" {
			block, check := "quota_unknown", "2026-12-16T10:00:00Z"
			if rowExtra == "projection_b" {
				block, check = "image_poll_cooldown", "2026-12-16T10:05:00Z"
			}
			extra = fmt.Sprintf(`,"dispatch_block_reason":%q,"cooldown_until":%q,"quota_recheck_not_before":%q`, block, check, check)
		}
		if rowExtra == "next_check_changed" && id == last {
			extra += `,"next_check_at":"2026-12-16T10:05:00Z"`
		}
		if rowExtra == "quota_changed" && id == last {
			extra += `,"quota_remaining":3,"quota_total":5,"successful_images_total":2`
		}
		operation := fmt.Sprintf("op-%d", id)
		if rowExtra == "receipt_changed" && id == last {
			operation = "changed-operation"
		}
		rows = append(rows, recoveryTestRow(id, operation, state, rowRevision, usageRevision, extra))
	}
	var metadata string
	if inventory != "" {
		metadata = fmt.Sprintf(`,"inventory_revision":%q,"snapshot_revision":%q,"as_of":%q`, inventory, snapshot, asOf)
	}
	return fmt.Sprintf(`{"target_instance":"dst","rows":[%s],"next_after_account_id":%s%s}`, strings.Join(rows, ","), next, metadata)
}

func recoveryTestBaseline(first, last int, inventory string) map[int64]store.ImageRemoteAccount {
	rows := make(map[int64]store.ImageRemoteAccount, last-first+1)
	for id := first; id <= last; id++ {
		row := store.ImageRemoteAccount{SourceInstance: "src", AccountID: int64(id),
			OperationID: fmt.Sprintf("op-%d", id), State: "paused", DesiredState: "paused",
			AcceptedRevision: 2, ActiveRevision: 2}
		if inventory != "" {
			user, workspace, plan := fmt.Sprintf("user-%d", id), fmt.Sprintf("workspace-%d", id), "free"
			row.State, row.DesiredState, row.CredentialRevision = "ready", "active", 1
			row.WebUserID, row.WorkspaceID, row.PlanType = &user, &workspace, &plan
			row.InventoryEpoch = recoveryTestEpoch
			rowRevision, usageRevision := int64(id), int64(0)
			row.RowRevision, row.UsageRevision = &rowRevision, &usageRevision
		}
		rows[int64(id)] = row
	}
	return rows
}

func recoveryTestRange(first, last int, inventory, snapshot, asOf, rowExtra string) (string, string) {
	if last < first {
		return recoveryTestPage(1, 0, "null", inventory, snapshot, asOf, ""), ""
	}
	next := "null"
	if last-first+1 == 25 {
		next = strconv.Itoa(last)
	}
	return recoveryTestPage(first, last, next, inventory, snapshot, asOf, rowExtra), next
}

func TestImageRecoverySnapshot(t *testing.T) {
	inv1, inv2 := recoveryTestEpoch+":1", recoveryTestEpoch+":2"
	firstA := recoveryTestPage(1, 25, "25", inv1, "digest-a", "2026-12-16T10:00:00Z", "")
	lastA := recoveryTestPage(26, 26, "null", inv1, "digest-b", "2026-12-16T10:00:00Z", "")
	projectionB := recoveryTestPage(26, 26, "null", inv1, "digest-f", "2026-12-16T10:01:00Z", "projection_b")
	quotaChanged := recoveryTestPage(26, 26, "null", inv1, "digest-g", "2026-12-16T10:01:00Z", "quota_changed")
	nextCheckChanged := recoveryTestPage(26, 26, "null", inv1, "digest-h", "2026-12-16T10:01:00Z", "next_check_changed")
	receiptChanged := recoveryTestPage(26, 26, "null", inv1, "digest-i", "2026-12-16T10:01:00Z", "receipt_changed")
	legacyFirst, _ := recoveryTestRange(1, 25, "", "", "", "")
	legacySingle := recoveryTestPage(1, 25, "null", "", "", "", "")
	badInventory := strings.Replace(firstA, inv1, "bad", 1)
	invalidCursor := recoveryTestPage(1, 25, "24", inv1, "digest", "2026-12-16T10:00:00Z", "")
	duplicateRow := recoveryTestPage(25, 26, "26", inv1, "digest", "2026-12-16T10:00:00Z", "")

	for _, tc := range []struct {
		name      string
		responses []string
		after     []string
		baseline  map[int64]store.ImageRemoteAccount
		revision  string
		want      string
		count     int
	}{
		{"legacy_single", []string{legacySingle}, []string{"0"}, recoveryTestBaseline(1, 25, ""), "", "", 25},
		{"versioned_single", []string{recoveryTestPage(1, 25, "null", inv1, "digest", "2026-12-16T10:00:00Z", "")}, []string{"0"}, recoveryTestBaseline(1, 25, inv1), inv1, "", 25},
		{"empty", []string{recoveryTestPage(1, 0, "null", inv1, "digest", "2026-12-16T10:00:00Z", "")}, []string{"0"}, recoveryTestBaseline(1, 25, inv1), inv1, "evidence_incomplete", 0},
		{"stable_multipage", []string{firstA, lastA}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "", 26},
		{"advisory_projection_changes", []string{firstA, projectionB}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "", 26},
		{"quota_and_revision_changes", []string{firstA, quotaChanged}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "", 26},
		{"next_check_plan_and_row_revision_change", []string{firstA, nextCheckChanged}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "", 26},
		{"quota_state_changes", []string{firstA, recoveryTestPage(26, 26, "null", inv1, "digest-j", "2026-12-16T10:01:00Z", "quota_state_changed")}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "", 26},
		{"legacy_multipage", []string{legacyFirst}, []string{"0"}, recoveryTestBaseline(1, 26, ""), "", "snapshot_unavailable", 0},
		{"invalid_inventory_revision", []string{badInventory}, []string{"0"}, recoveryTestBaseline(1, 26, inv1), inv1, "snapshot_unavailable", 0},
		{"version_changed_within_pass", []string{firstA, strings.Replace(lastA, inv1, inv2, 1)}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "snapshot_changed", 0},
		{"receipt_changed", []string{firstA, receiptChanged}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "snapshot_changed", 0},
		{"invalid_cursor", []string{invalidCursor}, []string{"0"}, recoveryTestBaseline(1, 26, inv1), inv1, "cursor_invalid", 0},
		{"empty_next_page", []string{firstA, recoveryTestPage(26, 25, "null", inv1, "digest", "2026-12-16T10:00:00Z", "")}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "cursor_invalid", 0},
		{"duplicate_row", []string{firstA, duplicateRow}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "evidence_incomplete", 0},
		{"page_failed", []string{firstA, "unavailable"}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "evidence_incomplete", 0},
		{"page_timeout", []string{firstA, "timeout"}, []string{"0", "25"}, recoveryTestBaseline(1, 26, inv1), inv1, "check_timeout", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := imageSupplyClient{base: "http://fixture.invalid", source: "src", target: "dst",
				http: &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
					if calls >= len(tc.responses) {
						t.Fatalf("unexpected request number %d", calls+1)
					}
					q := r.URL.Query()
					if r.Method != http.MethodGet || r.URL.Path != "/internal/accounts" || len(q) != 3 ||
						q.Get("source_instance") != "src" || q.Get("limit") != "25" || q.Get("after_account_id") != tc.after[calls] {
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
					case "unavailable":
						return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
			rows, code := client.recoverySnapshot(context.Background(), tc.baseline, tc.revision)
			if code != tc.want || calls != len(tc.responses) || len(rows) != tc.count || code != "" && rows != nil {
				t.Fatalf("code=%q rows=%d reads=%d", code, len(rows), calls)
			}
			for id, row := range rows {
				if row.OperationID != fmt.Sprintf("op-%d", id) ||
					(tc.name == "next_check_plan_and_row_revision_change" && id == 26 && row.NextCheckAt == nil) ||
					(tc.name != "next_check_plan_and_row_revision_change" && row.NextCheckAt != nil) {
					t.Fatal("original page contents lost or overwritten")
				}
			}
		})
	}
}

func TestImageRecoverySnapshotExpired(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(1, 0))
	defer cancel()
	if rows, code := (&imageSupplyClient{}).recoverySnapshot(ctx, nil, ""); rows != nil || code != "check_timeout" {
		t.Fatalf("expired snapshot: code=%q rows=%d", code, len(rows))
	}
}

func TestImageRecoverySnapshotRestart(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	responses := []string{
		recoveryTestPage(1, 25, "25", recoveryTestEpoch+":1", "digest", "2026-12-16T10:00:00Z", ""),
		recoveryTestPage(26, 26, "null", recoveryTestEpoch+":1", "digest", "2026-12-16T10:00:00Z", ""),
	}
	baseline := recoveryTestBaseline(1, 26, recoveryTestEpoch+":1")
	calls := 0
	client := imageSupplyClient{base: "http://fixture.invalid", source: "src", target: "dst",
		http: &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
			if calls >= len(responses) {
				t.Fatal("unexpected recovery request")
			}
			wantAfter := []string{"0", "25", "0", "25"}[calls]
			if r.URL.Query().Get("after_account_id") != wantAfter {
				t.Fatal("unexpected recovery cursor")
			}
			body := responses[calls]
			calls++
			if calls == 2 {
				stop()
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
	if rows, code := client.recoverySnapshot(ctx, baseline, recoveryTestEpoch+":1"); rows != nil || code != "evidence_incomplete" || calls != 2 {
		t.Fatalf("canceled read: code=%q rows=%d calls=%d", code, len(rows), calls)
	}
	calls = 0
	view := client.readRecoveryView(context.Background(), baseline, recoveryTestEpoch+":1")
	if view.block != "" || len(view.rows) != 26 || calls != len(responses) {
		t.Fatalf("new read: block=%q rows=%d calls=%d", view.block, len(view.rows), calls)
	}
}
