package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestInspectionCleanupCurrentAuthority(t *testing.T) {
	for _, scenario := range []string{"official", "discarded", "free", "free_becomes_paid", "marker_changed", "rate_limit", "unknown_apply", "replacement"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f := newRecoveryFixture(t, false)
			category, policy, status, plan := "retire", "official_unavailable", "deactivated", "plus"
			if scenario == "discarded" {
				policy, status = "discarded", "discarded"
			}
			if scenario == "free" || scenario == "free_becomes_paid" {
				category, policy, status, plan = "free", "free_local", "active", "free"
			}
			if _, err := f.db.Exec("UPDATE accounts SET sub2_policy=?,status=?,plan_type=? WHERE id=?", policy, status, plan, f.account.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec("UPDATE sub2_imports SET credential_version=0 WHERE account_id=?", f.account.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.Exec("UPDATE login_attempts SET chatgpt_account_id=NULL WHERE account_id=?", f.account.ID); err != nil {
				t.Fatal(err)
			}
			b, err := f.store.GetSub2Import(ctx, "fixture", f.account.ID)
			if err != nil {
				t.Fatal(err)
			}
			finding := store.InspectionFinding{RemoteID: 901, AccountID: b.AccountID, Binding: &b, Category: category, State: "pending", Reason: "current_evidence"}
			if err = f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: "test", ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}, ErrorIDs: []int64{901}, Findings: []store.InspectionFinding{finding}}); err != nil {
				t.Fatal(err)
			}
			if err = f.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
				t.Fatal(err)
			}
			if err = f.service.saveRecoverySetting(ctx, true); err != nil {
				t.Fatal(err)
			}
			claim, err := f.store.ClaimInspectionFinding(ctx, "fixture", time.Now(), "test")
			if err != nil || claim == nil {
				t.Fatalf("claim: %v", err)
			}
			var removed, unavailable, foreign atomic.Bool
			var deletes atomic.Int32
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET /admin/accounts/901":
					if removed.Load() {
						if unavailable.Load() {
							w.WriteHeader(503)
							return
						}
						w.WriteHeader(404)
						_, _ = w.Write([]byte(`{"code":404,"message":"account not found"}`))
						return
					}
					op := "operation"
					if foreign.Load() {
						op = "replacement"
					}
					writeRecoveryEnvelope(w, map[string]any{"id": 901, "platform": "openai", "type": "oauth", "status": "error", "schedulable": false, "updated_at": "2026-11-30T03:00:00Z", "credentials": map[string]any{"email": f.account.Email, "chatgpt_account_id": "remote-workspace", "plan_type": "team"}, "extra": map[string]any{"kkai_auth_import": map[string]any{"source_account_id": b.AccountID, "operation_id": op}}})
				case "GET /admin/accounts":
					writeRecoveryEnvelope(w, map[string]any{"items": []any{map[string]any{"id": 901}}, "page": 1, "pages": 1, "total": 1})
				case "DELETE /admin/accounts/901":
					deletes.Add(1)
					if scenario == "rate_limit" {
						w.Header().Set("Retry-After", "300")
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					removed.Store(true)
					unavailable.Store(true)
					_, _ = w.Write([]byte("{"))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(405)
				}
			}))
			defer api.Close()
			f.service.sub2.baseURL = api.URL
			if scenario == "unknown_apply" {
				if _, err = f.db.Exec("UPDATE sub2_inspection_findings SET operation_state='unknown' WHERE id=?", claim.ID); err != nil {
					t.Fatal(err)
				}
			}
			if err = f.service.processInspectionCleanup(ctx, *claim); err != nil {
				t.Fatal(err)
			}
			if scenario == "replacement" {
				if _, err = f.db.Exec("UPDATE sub2_imports SET operation_id='replacement',state='imported' WHERE id=?", b.ID); err != nil {
					t.Fatal(err)
				}
				foreign.Store(true)
				newBinding, err := f.store.GetSub2Import(ctx, "fixture", b.AccountID)
				if err != nil {
					t.Fatal(err)
				}
				finding.Binding = &newBinding
				if err = f.store.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: "test", ObservedAt: time.Now(), Complete: true, RemoteIDs: []int64{901}, ErrorIDs: []int64{901}, Findings: []store.InspectionFinding{finding}}); err != nil {
					t.Fatal(err)
				}
				newClaim, err := f.store.ClaimInspectionFinding(ctx, "fixture", time.Now(), "test")
				if err != nil || newClaim == nil || newClaim.ID == claim.ID {
					t.Fatal("replacement not claimable", err)
				}
				if err = f.service.processInspectionCleanup(ctx, *newClaim); err != nil {
					t.Fatal(err)
				}
				var phase, reason string
				if err = f.db.QueryRow("SELECT phase,reason FROM sub2_inspection_retirements WHERE finding_id=?", claim.ID).Scan(&phase, &reason); err != nil || phase != "canceled" || reason != "binding_replaced" || deletes.Load() != 0 {
					t.Fatalf("old intent phase=%s reason=%s err=%v", phase, reason, err)
				}
				return
			}
			if scenario == "free_becomes_paid" {
				if _, err = f.db.Exec("UPDATE accounts SET sub2_policy='eligible',plan_type='plus' WHERE id=?", b.AccountID); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "marker_changed" {
				foreign.Store(true)
			}
			run := func(t *testing.T, s *sub2ImportService) error {
				t.Helper()
				binding, err := s.store.GetSub2Import(ctx, "fixture", b.AccountID)
				if err != nil {
					t.Fatal(err)
				}
				lease, err := s.store.AcquireAccountRecovery(ctx, b.AccountID)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
				return s.deleteDeletedAccountWithLease(ctx, lease, b.AccountID, binding.CredentialVersion, binding)
			}
			if err = run(t, f.service.sub2); err == nil {
				t.Fatal("unconfirmed or revoked action succeeded")
			}
			if scenario == "unknown_apply" {
				if deletes.Load() != 0 {
					t.Fatal("unknown apply skipped grace period")
				}
				if _, err = f.db.Exec("UPDATE sub2_inspection_retirements SET next_at=0"); err != nil {
					t.Fatal(err)
				}
				if err = run(t, f.service.sub2); err == nil || deletes.Load() != 1 {
					t.Fatal("timed-out write prevented retirement")
				}
			}
			if scenario == "rate_limit" {
				pending, readErr := f.store.GetSub2Import(ctx, "fixture", b.AccountID)
				if readErr != nil {
					t.Fatal(readErr)
				}
				f.service.sub2.markSub2CleanupPending(ctx, pending, err)
				var next int64
				var reason string
				if err = f.db.QueryRow("SELECT next_at,reason FROM sub2_inspection_retirements WHERE finding_id=?", claim.ID).Scan(&next, &reason); err != nil || reason != "rate_limited" || time.Until(time.UnixMilli(next)) < 290*time.Second {
					t.Fatalf("retry=%s until=%d err=%v", reason, next, err)
				}
				if err = run(t, f.service.sub2); err == nil || deletes.Load() != 1 {
					t.Fatal("ignored retry-after")
				}
				for n := 0; n < 5; n++ {
					if _, err = f.db.Exec("UPDATE sub2_inspection_retirements SET next_at=0"); err != nil {
						t.Fatal(err)
					}
					if err = run(t, f.service.sub2); err == nil {
						t.Fatal("rate-limited action completed")
					}
				}
				if deletes.Load() != 4 {
					t.Fatalf("writes=%d", deletes.Load())
				}
				return
			}
			if scenario == "marker_changed" || scenario == "free_becomes_paid" {
				if deletes.Load() != 0 {
					t.Fatal("changed identity or intent deleted")
				}
				return
			}
			if deletes.Load() != 1 {
				t.Fatal("did not dispatch exactly once")
			}
			var path string
			if err = f.db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
				t.Fatal(err)
			}
			db, err := store.Open(path, filepath.Join(filepath.Dir(path), "secret.key"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			after := &sub2ImportService{store: db, destinationKey: "fixture", baseURL: api.URL, adminAPIKey: "fixture", client: api.Client()}
			if err = db.RecordInspectionInventory(ctx, store.InspectionInventory{Destination: "fixture", Instance: "reopened", ObservedAt: time.Now(), Complete: true}); err != nil {
				t.Fatal(err)
			}
			unavailable.Store(false)
			if err = run(t, after); err != nil {
				t.Fatal(err)
			}
			var phase string
			if err = f.db.QueryRow("SELECT phase FROM sub2_inspection_retirements WHERE finding_id=?", claim.ID).Scan(&phase); err != nil || phase != "completed" || deletes.Load() != 1 {
				t.Fatalf("phase=%s writes=%d err=%v", phase, deletes.Load(), err)
			}
			if scenario == "unknown_apply" {
				var old string
				if err = f.db.QueryRow("SELECT operation_state FROM sub2_inspection_findings WHERE id=?", claim.ID).Scan(&old); err != nil || old != "target_removed" {
					t.Fatalf("late receipt state=%s err=%v", old, err)
				}
			}
			binding, err := db.GetSub2Import(ctx, "fixture", b.AccountID)
			if err != nil || binding.State != store.Sub2RemoteMissing {
				t.Fatal("missing tombstone")
			}
		})
	}
}
