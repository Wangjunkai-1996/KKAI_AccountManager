package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestSub2OAuthListPagination(t *testing.T) {
	first := `{"items":[{"id":41}],"page":1,"pages":2,"total":2,"page_size":1}`
	for _, tc := range []struct {
		name  string
		pages []string
		want  int
	}{
		{"empty", []string{`{"items":[],"page":1,"pages":0,"total":0}`}, 0},
		{"legacy_empty", []string{`{"items":[],"total":0}`}, 0},
		{"legacy_single", []string{`{"items":[{"id":"42","parent_account_id":null}],"total":1}`}, 1},
		{"single", []string{`{"items":[{"id":42}],"page":1,"pages":1,"total":1}`}, 1},
		{"max_int64", []string{`{"items":[{"id":9223372036854775807}],"total":1}`}, 1},
		{"multiple", []string{first, `{"items":[{"id":42}],"page":2,"pages":2,"total":2,"page_size":1}`}, 2},
		{"total_shrinks", []string{first, `{"items":[{"id":42}],"page":2,"pages":1,"total":1,"page_size":1}`}, -1},
		{"total_grows", []string{first, `{"items":[{"id":42}],"page":2,"pages":3,"total":3,"page_size":1}`}, -1},
		{"pages_drift", []string{first, `{"items":[{"id":42}],"page":2,"pages":3,"total":2,"page_size":1}`}, -1},
		{"size_drift", []string{first, `{"items":[{"id":42}],"page":2,"pages":1,"total":2,"page_size":2}`}, -1},
		{"short_page", []string{`{"items":[{"id":41}],"page":1,"pages":1,"total":2}`}, -1},
		{"duplicate", []string{first, `{"items":[{"id":41}],"page":2,"pages":2,"total":2,"page_size":1}`}, -1},
		{"reverse", []string{`{"items":[{"id":42},{"id":41}],"page":1,"pages":1,"total":2}`}, -1},
		{"wrong_page", []string{`{"items":[],"page":2,"pages":0,"total":0}`}, -1},
		{"missing_page", []string{`{"items":[{"id":41}],"pages":2,"total":2,"page_size":1}`}, -1},
		{"missing_later_meta", []string{first, `{"items":[{"id":42}],"total":2,"page_size":1}`}, -1},
		{"missing_total", []string{`{"items":[]}`}, -1},
		{"missing_items", []string{`{"total":0}`}, -1},
		{"null_items", []string{`{"items":null,"total":0}`}, -1},
		{"null_row", []string{`{"items":[null],"total":1}`}, -1},
		{"fraction_id", []string{`{"items":[{"id":42.5}],"total":1}`}, -1},
		{"overflow_id", []string{`{"items":[{"id":9223372036854775808}],"total":1}`}, -1},
		{"negative_id", []string{`{"items":[{"id":-1}],"total":1}`}, -1},
		{"zero_id", []string{`{"items":[{"id":0}],"total":1}`}, -1},
		{"invalid_parent", []string{`{"items":[{"id":42,"parent_account_id":"broken"}],"total":1}`}, -1},
		{"fraction_total", []string{`{"items":[],"total":0.5}`}, -1},
		{"invalid_size", []string{`{"items":[],"total":0,"page_size":101}`}, -1},
		{"malformed", []string{`{`}, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/admin/accounts" || r.URL.Query().Get("sort_by") != "id" || r.URL.Query().Get("sort_order") != "asc" || r.URL.Query().Get("page_size") != "100" {
					t.Errorf("unexpected request %s", r.URL)
				}
				reads++
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				if page < 1 || page > len(tc.pages) {
					t.Errorf("unexpected page %d", page)
					w.WriteHeader(500)
					return
				}
				fmt.Fprintf(w, `{"code":0,"data":%s}`, tc.pages[page-1])
			}))
			defer server.Close()
			svc := &sub2ImportService{baseURL: server.URL, client: server.Client()}
			got, err := svc.listOAuthAccounts(context.Background())
			if tc.want < 0 {
				if err == nil || got != nil || classifyRecoveryError(err).Code != "protocol_error" {
					t.Fatalf("partial inventory escaped: rows=%v err=%v", got, err)
				}
			} else if err != nil || len(got) != tc.want {
				t.Fatalf("rows=%v err=%v", got, err)
			}
			if reads != len(tc.pages) {
				t.Fatalf("read %d pages, want %d", reads, len(tc.pages))
			}
		})
	}

	t.Run("deadline_preserves_error_chain", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer server.Close()
		svc := &sub2ImportService{baseURL: server.URL, client: server.Client()}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		rows, err := svc.listOAuthAccounts(ctx)
		if rows != nil || !errors.Is(err, context.DeadlineExceeded) || classifyRecoveryError(err).Code != "timeout" {
			t.Fatalf("deadline lost: rows=%v err=%v", rows, err)
		}
	})

	t.Run("discovery_callers_reject_prefix", func(t *testing.T) {
		for _, caller := range []string{"history", "first_delivery", "monitor"} {
			t.Run(caller, func(t *testing.T) {
				f := newMonitorFixture(t)
				ctx := context.Background()
				a, err := f.store.UpsertCredentials(ctx, store.Credentials{Email: "pending@example.test", Password: "pw"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = f.db.Exec("UPDATE accounts SET plan_type='plus',sub2_policy='eligible' WHERE id=?", a.ID); err != nil {
					t.Fatal(err)
				}
				listReads, boundReads, creates := 0, 0, 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/admin/accounts" {
						listReads++
						page, _ := strconv.Atoi(r.URL.Query().Get("page"))
						total := 2
						if page == 2 {
							total = 1
						}
						writeRecoveryEnvelope(w, map[string]any{"items": []any{map[string]any{"id": 40 + page, "platform": "openai", "type": "oauth", "credentials": map[string]any{"email": a.Email}}}, "page": page, "pages": total, "total": total, "page_size": 1})
						return
					}
					if r.Method == http.MethodPost && r.URL.Path != "/admin/accounts/usage/batch" {
						creates++
					}
					if r.URL.Path == "/admin/accounts/901" {
						boundReads++
						f.handle(w, r)
						return
					}
					if r.URL.Path == "/admin/accounts/usage/batch" {
						writeRecoveryEnvelope(w, map[string]any{"usage": map[string]any{}})
						return
					}
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(500)
				}))
				defer server.Close()
				f.service.sub2.baseURL = server.URL
				switch caller {
				case "history":
					_, states, err := f.service.sub2.syncAccountStatuses(ctx)
					if err != nil || !states[a.ID].Unknown || !states[a.ID].Stale || states[a.ID].AssociationStatus == "unmatched" {
						t.Fatalf("states=%v err=%v", states, err)
					}
				case "first_delivery":
					if _, err := f.service.sub2.ensureTask(ctx, a.ID); err == nil {
						t.Fatal("partial list created a delivery intention")
					}
				case "monitor":
					f.service.autoRecovery.Store(true)
					states, err := f.service.readMonitorStatuses(ctx, &monitorScanResult{})
					if !errors.Is(err, errMonitorDiscoveryIncomplete) || !states[f.account.ID].Exists {
						t.Fatalf("states=%v err=%v", states, err)
					}
				}
				if _, err := f.store.GetSub2Import(ctx, "fixture", a.ID); !errors.Is(err, store.ErrSub2ImportNotFound) || listReads != 2 || creates != 0 {
					t.Fatalf("partial list escaped: err=%v lists=%d creates=%d", err, listReads, creates)
				}
				if caller != "first_delivery" && boundReads == 0 {
					t.Fatal("discovery failure skipped existing binding")
				}
			})
		}
	})
}

func TestSub2AccountIDPrecision(t *testing.T) {
	t.Run("cleanup", testSub2AccountIDCleanup)
	t.Run("pause_receipt", testSub2AccountIDPauseReceipt)
	const id int64 = 9007199254740995
	const nextID int64 = id + 1 // Both would round to the same float64.
	for _, quoted := range []bool{false, true} {
		for _, split := range []bool{false, true} {
			t.Run(fmt.Sprintf("link/quoted=%t/split=%t", quoted, split), func(t *testing.T) {
				history, accountID := testOAuthStore(t)
				encodeID := func(v int64) any {
					if quoted {
						return strconv.FormatInt(v, 10)
					}
					return v
				}
				row := func(v int64) map[string]any {
					email := "other@example.test"
					if v == id {
						email = "sub2@example.com"
					}
					return map[string]any{"id": encodeID(v), "platform": "openai", "type": "oauth", "status": "error", "schedulable": true, "credentials": map[string]any{"email": email, "chatgpt_account_id": "chatgpt-1"}}
				}
				badDetail, detailReads, lists := false, 0, 0
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/admin/accounts" {
						lists++
						page, _ := strconv.Atoi(r.URL.Query().Get("page"))
						rows := []any{row(id), row(nextID)}
						size, pages := 100, 1
						if split {
							size, pages = 1, 2
							rows = rows[page-1 : page]
						}
						writeRecoveryEnvelope(w, map[string]any{"items": rows, "total": 2, "page": page, "pages": pages, "page_size": size})
						return
					}
					if r.Method != http.MethodGet || r.URL.Path != "/admin/accounts/"+strconv.FormatInt(id, 10) {
						t.Errorf("rounded or unexpected request %s %s", r.Method, r.URL.Path)
						w.WriteHeader(500)
						return
					}
					detailReads++
					detail := row(id)
					if badDetail {
						detail["id"] = encodeID(nextID)
					}
					writeRecoveryEnvelope(w, detail)
				}))
				defer server.Close()
				svc := &sub2ImportService{store: history, baseURL: server.URL, client: server.Client(), adminAPIKey: "fixture", destinationKey: "test"}
				badDetail = true
				if _, err := svc.ensureTask(context.Background(), accountID); err == nil {
					t.Fatal("adjacent wrong detail created a binding")
				}
				if _, err := history.GetSub2Import(context.Background(), "test", accountID); !errors.Is(err, store.ErrSub2ImportNotFound) {
					t.Fatalf("wrong detail persisted an import intention: %v", err)
				}
				badDetail = false
				binding, err := svc.ensureTask(context.Background(), accountID)
				if err != nil || binding.Sub2AccountID != id || binding.State != "imported" || !strings.HasPrefix(binding.OperationID, "linked-") {
					t.Fatalf("binding=%+v err=%v", binding, err)
				}
				wantLists := 1
				if split {
					wantLists = 2
				}
				if lists != 2*wantLists || detailReads != 2 {
					t.Fatalf("lists=%d detail=%d", lists, detailReads)
				}
				account, err := history.GetAccountByID(context.Background(), accountID)
				if err != nil {
					t.Fatal(err)
				}
				for _, cached := range []bool{false, true} {
					for _, bad := range []bool{false, true} {
						badDetail = bad
						svc.statusCache = nil
						ctx := context.Background()
						if cached {
							ctx = withSub2StatusCache(ctx)
						}
						for range 2 {
							status := svc.readSub2AccountStatus(ctx, id, time.Now(), &binding, account)
							if bad && (!status.Unknown || !status.Stale) || !bad && (!status.Exists || status.Unknown) {
								t.Fatalf("cached=%t bad=%t status=%+v", cached, bad, status)
							}
						}
					}
				}
				badDetail = true
				observer := &sub2RecoveryService{store: history, sub2: svc}
				if finding := observer.inspectErrorDetail(context.Background(), id); finding.Reason != "detail_identity_invalid" || finding.State != "unverified" {
					t.Fatalf("wrong adjacent detail accepted: %+v", finding)
				}
			})
		}
	}

	t.Run("original_import_reconciles_after_drift", func(t *testing.T) {
		history, accountID := testOAuthStore(t)
		ctx := context.Background()
		svc := &sub2ImportService{store: history, destinationKey: "test"}
		payload, operation, key, err := svc.buildPayload(accountID, store.DeliveryOptions{Priority: 1, Concurrency: 3, Merchant: "fixture", Deadline: "2026-12-31"})
		if err != nil {
			t.Fatal(err)
		}
		task, _, err := history.CreateOrGetSub2Import(ctx, "test", accountID, operation, key, payload)
		if err != nil {
			t.Fatal(err)
		}
		drift, badDetail := true, false
		creates, details, lists := 0, 0, 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == "/admin/accounts/data" {
				creates++
				writeRecoveryEnvelope(w, map[string]any{"account_created": 1, "account_failed": 0})
				return
			}
			if r.Method != http.MethodGet {
				t.Errorf("unexpected write %s %s", r.Method, r.URL.Path)
				w.WriteHeader(500)
				return
			}
			row := map[string]any{"id": id, "extra": map[string]any{"kkai_auth_import": map[string]any{"operation_id": operation, "source_account_id": accountID}}}
			if r.URL.Path == "/admin/accounts" {
				lists++
				page, _ := strconv.Atoi(r.URL.Query().Get("page"))
				total := 1
				if drift && page == 1 {
					total = 2
				}
				if page == 2 {
					row["id"] = nextID
				}
				writeRecoveryEnvelope(w, map[string]any{"items": []any{row}, "page": page, "pages": total, "total": total, "page_size": 1})
				return
			}
			if r.URL.Path != "/admin/accounts/"+strconv.FormatInt(id, 10) {
				t.Errorf("wrong detail URL %s", r.URL.Path)
				w.WriteHeader(500)
				return
			}
			details++
			if badDetail {
				row["id"] = nextID
			}
			writeRecoveryEnvelope(w, row)
		}))
		defer server.Close()
		svc.baseURL, svc.client = server.URL, server.Client()
		if err = svc.processQueued(ctx, task); err == nil || lists != 2 || details != 0 {
			t.Fatalf("drift accepted err=%v lists=%d details=%d", err, lists, details)
		}
		stored, err := history.GetSub2ImportByID(ctx, task.ID)
		if err != nil || stored.State != "unknown" || !stored.CreateAcknowledged || stored.OperationID != operation {
			t.Fatalf("lost receipt %+v %v", stored, err)
		}
		drift, badDetail = false, true
		if err = svc.reconcile(ctx, task.ID); err == nil {
			t.Fatal("adjacent wrong detail confirmed import")
		}
		badDetail = false
		if err = svc.reconcile(ctx, task.ID); err != nil {
			t.Fatal(err)
		}
		stored, err = history.GetSub2ImportByID(ctx, task.ID)
		if err != nil || stored.State != "imported" || stored.Sub2AccountID != id || stored.OperationID != operation || creates != 1 {
			t.Fatalf("receipt=%+v creates=%d err=%v", stored, creates, err)
		}
	})
}

func testSub2AccountIDCleanup(t *testing.T) {
	const id int64 = 9007199254740995
	for _, scenario := range []string{"clear", "child", "adjacent_parent", "invalid_parent", "fraction_parent", "overflow_parent", "missing_target", "drift", "rate_limit"} {
		t.Run(scenario, func(t *testing.T) {
			history, accountID := testOAuthStore(t)
			ctx := context.Background()
			binding, err := history.LinkSub2Account(ctx, "test", accountID, id, "linked-fixture")
			if err != nil {
				t.Fatal(err)
			}
			if err = history.MarkOfficialUnavailable(ctx, accountID, binding.CredentialVersion, binding, store.LifecycleEvent{Source: "official", Status: "deleted", Code: "account_deleted", DedupeKey: binding.OfficialCleanupEvidenceKey(binding.CredentialVersion)}); err != nil {
				t.Fatal(err)
			}
			mode, removed, deleted, pauses, lists := scenario, false, 0, 0, 0
			path := "/admin/accounts/" + strconv.FormatInt(id, 10)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.Method + " " + r.URL.Path {
				case "GET " + path:
					if removed {
						w.WriteHeader(404)
						fmt.Fprint(w, `{"code":404,"message":"account not found"}`)
						return
					}
					stamp := "2026-11-30T01:00:00Z"
					if pauses > 0 {
						stamp = "2026-11-30T01:00:01Z"
					}
					writeRecoveryEnvelope(w, map[string]any{"id": id, "platform": "openai", "type": "oauth", "schedulable": pauses == 0, "updated_at": stamp, "credentials": map[string]any{"email": "sub2@example.com", "chatgpt_account_id": "chatgpt-1"}, "extra": map[string]any{"kkai_auth_import": map[string]any{"source_account_id": accountID, "operation_id": binding.OperationID}}})
				case "POST " + path + "/schedulable":
					pauses++
					writeRecoveryEnvelope(w, map[string]any{"id": id, "schedulable": false, "updated_at": "2026-11-30T01:00:01Z"})
				case "GET /admin/accounts":
					lists++
					if mode == "rate_limit" {
						w.Header().Set("Retry-After", "17")
						w.WriteHeader(429)
						return
					}
					rows := []any{map[string]any{"id": id}}
					if mode == "drift" {
						page, _ := strconv.Atoi(r.URL.Query().Get("page"))
						total := 2
						if page == 2 {
							total = 1
							rows = []any{map[string]any{"id": id + 3}}
						}
						writeRecoveryEnvelope(w, map[string]any{"items": rows, "page": page, "pages": total, "total": total, "page_size": 1})
						return
					}
					if mode == "missing_target" {
						rows = []any{map[string]any{"id": id + 3}}
					}
					if mode == "child" || mode == "adjacent_parent" || strings.HasSuffix(mode, "parent") {
						var parent any = id
						switch mode {
						case "adjacent_parent":
							parent = id + 1
						case "invalid_parent":
							parent = "invalid"
						case "fraction_parent":
							parent = 1.5
						case "overflow_parent":
							parent = json.Number("9223372036854775808")
						}
						rows = append(rows, map[string]any{"id": id + 3, "parent_account_id": parent})
					}
					writeRecoveryEnvelope(w, map[string]any{"items": rows, "total": len(rows)})
				case "DELETE " + path:
					deleted++
					removed = true
					writeRecoveryEnvelope(w, map[string]any{})
				default:
					t.Errorf("wrong account request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			svc := &sub2ImportService{store: history, baseURL: server.URL, client: server.Client(), adminAPIKey: "fixture", destinationKey: "test"}
			err = svc.deleteDeletedAccount(ctx, accountID, binding.CredentialVersion)
			if scenario != "clear" && scenario != "adjacent_parent" {
				if err == nil || deleted != 0 {
					t.Fatalf("unsafe delete mode=%s deleted=%d err=%v", mode, deleted, err)
				}
				got, readErr := history.GetSub2Import(ctx, "test", accountID)
				if readErr != nil || got.State != "cleanup_pending" || got.Sub2AccountID != id {
					t.Fatalf("frozen binding lost %+v %v", got, readErr)
				}
				if scenario == "drift" && lists != 2 {
					t.Fatalf("second page not read: %d", lists)
				}
				if scenario == "rate_limit" && classifyRecoveryError(err).RetryAfterSeconds != 17 {
					t.Fatalf("lost Retry-After: %v", err)
				}
				mode = "clear"
				err = svc.deleteDeletedAccount(ctx, accountID, binding.CredentialVersion)
			}
			if err != nil || deleted != 1 || pauses != 1 {
				t.Fatalf("stable retry err=%v deleted=%d pauses=%d", err, deleted, pauses)
			}
			got, err := history.GetSub2Import(ctx, "test", accountID)
			if err != nil || got.State != store.Sub2RemoteMissing || got.Sub2AccountID != id {
				t.Fatalf("missing receipt %+v %v", got, err)
			}
		})
	}
}

func testSub2AccountIDPauseReceipt(t *testing.T) {
	const id int64 = 9007199254740995
	for _, scenario := range []string{"valid", "wrong_adjacent", "unchanged_time", "still_scheduled"} {
		t.Run(scenario, func(t *testing.T) {
			history, _ := testOAuthStore(t)
			path := "/admin/accounts/" + strconv.FormatInt(id, 10)
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path && r.Method == http.MethodGet {
					writeRecoveryEnvelope(w, map[string]any{"id": id, "updated_at": "2026-11-30T01:00:00Z", "schedulable": true})
					return
				}
				if r.URL.Path != path+"/schedulable" || r.Method != http.MethodPost {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
					w.WriteHeader(500)
					return
				}
				posts++
				var request map[string]bool
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request["schedulable"] {
					t.Errorf("invalid pause request: %v %v", request, err)
				}
				receiptID, stamp, scheduled := id, "2026-11-30T01:00:01Z", false
				switch scenario {
				case "wrong_adjacent":
					receiptID++
				case "unchanged_time":
					stamp = "2026-11-30T01:00:00Z"
				case "still_scheduled":
					scheduled = true
				}
				writeRecoveryEnvelope(w, map[string]any{"id": receiptID, "schedulable": scheduled, "updated_at": stamp})
			}))
			defer server.Close()
			svc := &sub2RecoveryService{store: history, sub2: &sub2ImportService{store: history, baseURL: server.URL, client: server.Client(), destinationKey: "test"}}
			before, err := svc.sub2Account(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			var receipt map[string]any
			if err = svc.setSchedulableReceipt(context.Background(), id, false, &receipt); err != nil {
				t.Fatal(err)
			}
			stamp := sub2PauseReceiptStamp(before, receipt, id)
			if (stamp != "") != (scenario == "valid") || posts != 1 {
				t.Fatalf("wrong pause evidence: scenario=%s stamp=%q posts=%d", scenario, stamp, posts)
			}
		})
	}
}

// Keep identifiers as literal JSON bytes through the HTTP boundary. This also
// ensures account decoding does not change unrelated nested numeric fields.
func TestSub2AccountIDParser(t *testing.T) {
	for _, value := range []any{float64(1 << 53), float64(1.5), json.Number("1e3"), json.Number("9223372036854775808"), "+42", " 42", "", nil, true} {
		if id, ok := sub2AccountID(value); ok {
			t.Fatalf("accepted unsafe ID %v as %d", value, id)
		}
	}
	var detail map[string]any
	if err := unmarshalSub2Account([]byte(`{"id":9007199254740995,"parent_account_id":"9007199254740996","priority":3,"credentials":{"expires_at":123},"egress_pool":{"route_ids":[11]}}`), &detail); err != nil {
		t.Fatal(err)
	}
	if id, ok := sub2AccountID(detail["id"]); !ok || id != 9007199254740995 {
		t.Fatalf("id=%v", detail["id"])
	}
	if detail["priority"] != float64(3) || detail["credentials"].(map[string]any)["expires_at"] != float64(123) {
		t.Fatalf("unrelated numeric fields changed: %v", detail)
	}
}
