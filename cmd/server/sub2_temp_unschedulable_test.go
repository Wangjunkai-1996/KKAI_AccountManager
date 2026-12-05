package main

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func tempSchedulingDetail() map[string]any {
	return map[string]any{
		"status": "active", "error_message": "", "schedulable": true,
		"temp_unschedulable_until": nil, "temp_unschedulable_reason": "",
		"rate_limit_reset_at": nil, "overload_until": nil,
		"expires_at": nil, "auto_pause_on_expired": false,
		"credentials": map[string]any{}, "extra": map[string]any{},
	}
}

func tempLimit(until time.Time) map[string]any {
	return map[string]any{"rate_limit_reset_at": until.UTC().Format(time.RFC3339Nano)}
}

func TestSub2TempUnschedulableSharedCleanup(t *testing.T) {
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	past := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	for _, test := range []struct {
		name       string
		change     func(map[string]any, map[string]any, map[string]any)
		status     int
		body       string
		lostReply  bool
		afterError string
		wantCode   string
		deletes    int32
	}{
		{name: "any temp reason permits cleanup", deletes: 1},
		{name: "probe updated timestamp", deletes: 1, change: func(_, current, _ map[string]any) { current["updated_at"] = "changed by probe" }},
		{name: "no active temp", change: func(before, current, _ map[string]any) {
			before["temp_unschedulable_until"], current["temp_unschedulable_until"] = nil, nil
		}},
		{name: "expired historical temp", change: func(before, current, _ map[string]any) {
			before["temp_unschedulable_until"], current["temp_unschedulable_until"] = past, past
		}},
		{name: "malformed temp", wantCode: "scheduling_unknown", change: func(_, current, _ map[string]any) { current["temp_unschedulable_until"] = "tomorrow" }},
		{name: "missing temp", wantCode: "scheduling_unknown", change: func(_, current, _ map[string]any) { delete(current, "temp_unschedulable_until") }},
		{name: "changed temp", wantCode: "temp_state_changed", change: func(_, current, _ map[string]any) {
			current["temp_unschedulable_until"] = time.Now().Add(2 * time.Hour).Format(time.RFC3339Nano)
		}},
		{name: "changed reason", wantCode: "temp_state_changed", change: func(_, current, _ map[string]any) { current["temp_unschedulable_reason"] = "new restriction" }},
		{name: "changed schedule", wantCode: "temp_state_changed", change: func(_, current, _ map[string]any) { current["schedulable"] = false }},
		{name: "model mapping changed during probe", wantCode: "temp_state_changed", change: func(_, current, _ map[string]any) {
			current["credentials"] = map[string]any{"model_mapping": map[string]any{store.AccountCheckModel: "another-model"}}
		}},
		{name: "model mapping changed without temp", wantCode: "temp_state_changed", change: func(before, current, _ map[string]any) {
			before["temp_unschedulable_until"], current["temp_unschedulable_until"] = nil, nil
			current["credentials"] = map[string]any{"model_mapping": map[string]any{store.AccountCheckModel: "another-model"}}
		}},
		{name: "model mapping changed during delete", wantCode: "temp_state_changed", deletes: 1, change: func(_, _, after map[string]any) {
			after["credentials"] = map[string]any{"model_mapping": map[string]any{store.AccountCheckModel: "another-model"}}
		}},
		{name: "same model mapping in fresh objects", deletes: 1, change: func(before, current, after map[string]any) {
			for _, detail := range []map[string]any{before, current, after} {
				detail["credentials"] = map[string]any{"model_mapping": map[string]any{store.AccountCheckModel: "mapped-model"}}
			}
		}},
		{name: "other credential metadata may change", deletes: 1, change: func(_, current, after map[string]any) {
			current["credentials"] = map[string]any{"expires_at": 1000.0}
			after["credentials"] = map[string]any{"expires_at": 2000.0}
		}},
		{name: "probe wrote error", wantCode: "probe_failed", change: func(_, current, _ map[string]any) { current["status"], current["error_message"] = "error", "401" }},
		{name: "temp remains", wantCode: "temp_cleanup_unconfirmed", deletes: 1, change: func(_, _, after map[string]any) { after["temp_unschedulable_until"] = future }},
		{name: "reason remains", wantCode: "temp_cleanup_unconfirmed", deletes: 1, change: func(_, _, after map[string]any) { after["temp_unschedulable_reason"] = "residual" }},
		{name: "model residue never replays delete", deletes: 1, change: func(_, _, after map[string]any) {
			after["extra"] = map[string]any{"model_rate_limits": map[string]any{store.AccountCheckModel: tempLimit(time.Now().Add(time.Hour))}}
		}},
		{name: "lost response resolved by read", lostReply: true, deletes: 1},
		{name: "read failed after delete", afterError: "timeout", wantCode: "timeout", deletes: 1},
		{name: "unsupported 404 is not missing account", status: 404, wantCode: "temp_cleanup_unsupported", deletes: 1},
		{name: "unsupported 405", status: 405, wantCode: "temp_cleanup_unsupported", deletes: 1},
		{name: "trusted detail 404 proves missing", status: 404, afterError: "account_missing", wantCode: "account_missing", deletes: 1},
		{name: "management auth failure", status: 401, wantCode: "sub2_auth_rejected", deletes: 1},
		{name: "redirect is not followed", status: 307, wantCode: "protocol_error", deletes: 1},
		{name: "missing success code", body: `{"data":{}}`, wantCode: "protocol_error", deletes: 1},
		{name: "missing success data", body: `{"code":0}`, wantCode: "protocol_error", deletes: 1},
		{name: "failed success envelope", body: `{"code":42,"data":{}}`, wantCode: "protocol_error", deletes: 1},
		{name: "oversized response", body: strings.Repeat(" ", recoveryProbeLimit+1), wantCode: "protocol_error", deletes: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := tempSchedulingDetail()
			before["temp_unschedulable_until"], before["temp_unschedulable_reason"] = future, "not a 503 whitelist reason"
			current, after := maps.Clone(before), tempSchedulingDetail()
			if test.change != nil {
				test.change(before, current, after)
			}
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodDelete || r.URL.Path != "/admin/accounts/901/temp-unschedulable" || r.Header.Get("x-api-key") != "test-admin-key" {
					t.Errorf("unexpected cleanup request: method=%s path=%s", r.Method, r.URL.Path)
				}
				if test.lostReply {
					connection, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = connection.Close()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if test.status >= 300 && test.status < 400 {
					w.Header().Set("Location", "/must-not-follow")
				}
				if test.status != 0 {
					w.WriteHeader(test.status)
				}
				body := test.body
				if body == "" {
					body = `{"code":0,"data":{"message":"Temp unschedulable cleared successfully"}}`
				}
				_, _ = fmt.Fprint(w, body)
			}))
			defer server.Close()
			service := &sub2RecoveryService{sub2: &sub2ImportService{baseURL: server.URL, client: server.Client(), adminAPIKey: "test-admin-key"}}
			reads := 0
			_, err := service.clearTempAfterProbe(context.Background(), 901, before, func(context.Context) (map[string]any, error) {
				reads++
				if reads == 1 {
					return current, nil
				}
				if test.afterError != "" {
					return nil, &recoveryOperationError{Code: test.afterError}
				}
				return after, nil
			})
			if test.wantCode == "" && err != nil || test.wantCode != "" && (err == nil || classifyRecoveryError(err).Code != test.wantCode) {
				t.Fatalf("cleanup error=%v; want code=%q", err, test.wantCode)
			}
			if requests.Load() != test.deletes || reads != int(test.deletes)+1 {
				t.Fatalf("requests=%d reads=%d; want deletes=%d and a fresh read after each write", requests.Load(), reads, test.deletes)
			}
			if err != nil && classifyRecoveryError(err).CredentialInvalid {
				t.Fatal("cleanup failure must never invalidate credentials")
			}
		})
	}
}

func TestSub2TempUnschedulableSchedulingFields(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		name        string
		change      func(map[string]any)
		wantCode    string
		minimumWait int
		maximumWait int
		summary     string
	}{
		{name: "clear"},
		{name: "expired historical temp", change: func(d map[string]any) { d["temp_unschedulable_until"] = now.Add(-time.Minute).Format(time.RFC3339Nano) }, summary: "保留历史字段"},
		{name: "reason alone is historical", change: func(d map[string]any) { d["temp_unschedulable_reason"] = "old reason" }, summary: "保留历史字段"},
		{name: "missing global field", change: func(d map[string]any) { delete(d, "rate_limit_reset_at") }, wantCode: "scheduling_unknown"},
		{name: "malformed overload", change: func(d map[string]any) { d["overload_until"] = false }, wantCode: "scheduling_unknown"},
		{name: "missing auto pause flag", change: func(d map[string]any) { delete(d, "auto_pause_on_expired") }, wantCode: "scheduling_unknown"},
		{name: "expiry without auto pause", change: func(d map[string]any) { d["expires_at"] = float64(now.Add(-time.Hour).Unix()) }},
		{name: "expiry with auto pause", change: func(d map[string]any) {
			d["expires_at"], d["auto_pause_on_expired"] = float64(now.Add(-time.Hour).Unix()), true
		}, wantCode: "account_expired"},
		{name: "latest relevant deadline", change: func(d map[string]any) {
			d["temp_unschedulable_until"] = now.Add(30 * time.Minute).Format(time.RFC3339Nano)
			d["rate_limit_reset_at"] = now.Add(time.Hour).Format(time.RFC3339Nano)
			d["overload_until"] = now.Add(2 * time.Hour).Format(time.RFC3339Nano)
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{"other-model": tempLimit(now.Add(3 * time.Hour))}}
		}, wantCode: "scheduling_blocked", minimumWait: 7190, maximumWait: 7200, summary: "临时禁调度仍在生效"},
		{name: "current model limit", change: func(d map[string]any) {
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{store.AccountCheckModel: tempLimit(now.Add(2 * time.Hour))}}
		}, wantCode: "scheduling_blocked", minimumWait: 7190, maximumWait: 7200},
		{name: "other model limit", change: func(d map[string]any) {
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{"other-model": tempLimit(now.Add(time.Hour))}}
		}, summary: "部分模型限制仍存在"},
		{name: "expired current model limit", change: func(d map[string]any) {
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{store.AccountCheckModel: tempLimit(now.Add(-time.Hour))}}
		}, summary: "仅剩已到期的模型限制历史记录"},
		{name: "exact model mapping", change: func(d map[string]any) {
			d["credentials"] = map[string]any{"model_mapping": map[string]any{store.AccountCheckModel: "mapped-model", "*": "other-model"}}
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{"mapped-model": tempLimit(now.Add(time.Hour))}}
		}, wantCode: "scheduling_blocked", minimumWait: 3590, maximumWait: 3600},
		{name: "wildcard mapping unknown", change: func(d map[string]any) {
			d["credentials"] = map[string]any{"model_mapping": map[string]any{"gpt-*": "mapped-model"}}
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{"mapped-model": tempLimit(now.Add(time.Hour))}}
		}, wantCode: "scheduling_unknown"},
		{name: "wildcard without limits needs no mapping", change: func(d map[string]any) {
			d["credentials"] = map[string]any{"model_mapping": map[string]any{"gpt-*": "mapped-model"}}
		}},
		{name: "wildcard with expired limits needs no mapping", change: func(d map[string]any) {
			d["credentials"] = map[string]any{"model_mapping": map[string]any{"gpt-*": "mapped-model"}}
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{"mapped-model": tempLimit(now.Add(-time.Hour))}}
		}, summary: "仅剩已到期的模型限制历史记录"},
		{name: "missing extra unknown", change: func(d map[string]any) { delete(d, "extra") }, wantCode: "scheduling_unknown"},
		{name: "null extra has no limits", change: func(d map[string]any) { d["extra"] = nil }},
		{name: "malformed model record", change: func(d map[string]any) {
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{"other-model": map[string]any{"rate_limit_reset_at": "bad"}}}
		}, wantCode: "scheduling_unknown"},
		{name: "missing model reset unknown", change: func(d map[string]any) {
			d["extra"] = map[string]any{"model_rate_limits": map[string]any{"other-model": map[string]any{}}}
		}, wantCode: "scheduling_unknown"},
		{name: "paused schedule", change: func(d map[string]any) { d["schedulable"] = false }, wantCode: "manual_pause"},
	} {
		t.Run(test.name, func(t *testing.T) {
			detail := tempSchedulingDetail()
			if test.change != nil {
				test.change(detail)
			}
			err := verifySub2Scheduling(detail, true)
			if test.wantCode == "" && err != nil || test.wantCode != "" && (err == nil || classifyRecoveryError(err).Code != test.wantCode) {
				t.Fatalf("scheduling error=%v; want code=%q", err, test.wantCode)
			}
			if test.minimumWait > 0 {
				wait := classifyRecoveryError(err).RetryAfterSeconds
				if wait < test.minimumWait || wait > test.maximumWait {
					t.Fatalf("retry wait=%d; want [%d,%d]", wait, test.minimumWait, test.maximumWait)
				}
			}
			if test.summary != "" && !strings.Contains(tempCleanupSummary(detail), test.summary) {
				t.Fatalf("summary=%q; want %q", tempCleanupSummary(detail), test.summary)
			}
		})
	}
}
