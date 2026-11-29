package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const confirmationPath = "/api/plan-confirmations"

type confirmationFixture struct {
	store   *store.Store
	handler http.Handler
	auth    *adminAuth
	session *http.Cookie
}

func newConfirmationFixture(t *testing.T) confirmationFixture {
	t.Helper()
	st := newTestHistory(t)
	s := newPlanConfirmationService(st, nil)
	t.Cleanup(s.Stop)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/free-accounts", s.handleFreeAccounts)
	mux.HandleFunc(confirmationPath, s.handleCollection)
	mux.HandleFunc(confirmationPath+"/", s.handleAction)
	a := testAdmin(t)
	ticket, err := a.ticket("session", time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	return confirmationFixture{st, a.wrap(mux), a, &http.Cookie{Name: a.cookieName, Value: ticket}}
}

func (f confirmationFixture) call(t *testing.T, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, f.auth.config.Origin+path, strings.NewReader(body))
	r.AddCookie(f.session)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", f.auth.config.Origin)
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("response cache control = %q", w.Header().Get("Cache-Control"))
	}
	if strings.Contains(w.Body.String(), "private-fixture-") {
		t.Fatalf("%s exposed a synthetic secret", path)
	}
	return w
}

func (f confirmationFixture) account(t *testing.T, email, plan string) int64 {
	t.Helper()
	ctx := t.Context()
	a, attempt, err := f.store.BeginAttempt(ctx, store.Credentials{Email: email, Password: "private-fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	exp := time.Now().Add(time.Hour).Unix()
	err = f.store.FinishAttempt(ctx, attempt.ID, true, &store.Result{AccessToken: "private-fixture-access", RefreshToken: "private-fixture-refresh", PlanType: plan, AccessTokenExpiresAt: &exp, ExpiresAt: exp, ChatGPTAccountID: "ws-fixture"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

func TestFreeAccountAPIReadOnly(t *testing.T) {
	f := newConfirmationFixture(t)
	id := f.account(t, "available@example.test", "free")
	for range 2 {
		w := f.call(t, "GET", "/api/free-accounts?q=available", "", 200)
		var got store.FreeAccountList
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !got.Success || len(got.Rows) != 1 || got.Rows[0].AccountID != id || got.Rows[0].Eligibility != "available" || got.MatchedTotal != 1 || got.Counts.Available != 1 {
			t.Fatalf("unexpected local list: %+v", got)
		}
	}
	account, err := f.store.GetAccountByID(t.Context(), id)
	if err != nil || account.AttemptCount != 1 {
		t.Fatalf("read changed attempt history: %d, %v", account.AttemptCount, err)
	}
	for _, q := range []string{"page=0", "view=free&view=free", "unrecognized=1", "sort=", "page_size=101"} {
		f.call(t, "GET", "/api/free-accounts?"+q, "", 400)
	}
}

func TestPlanConfirmationAPIValidationAndScope(t *testing.T) {
	f := newConfirmationFixture(t)
	const good = `{"request_key":"could-admit","account_ids":[800]}`
	for _, tc := range []struct {
		label, body string
		code        int
	}{
		{"duplicate", `{"request_key":"could-admit","account_ids":[800],"request_key":"new"}`, 400},
		{"unknown", `{"request_key":"could-admit","account_ids":[800],"trigger":"workspace"}`, 400},
		{"trailing", good + ` {}`, 400}, {"null", "null", 400}, {"null-ids", `{"request_key":"could-admit","account_ids":null}`, 400},
		{"null-id", `{"request_key":"could-admit","account_ids":[null]}`, 400}, {"empty-ids", `{"request_key":"could-admit","account_ids":[]}`, 400},
		{"oversize", strings.Repeat(" ", 32<<10) + good, 413},
	} {
		t.Run(tc.label, func(t *testing.T) { f.call(t, "POST", confirmationPath, tc.body, tc.code) })
	}
	for _, tc := range []struct {
		label, origin, content string
		session                bool
		code                   int
	}{
		{"media", f.auth.config.Origin, "text/plain", true, 415},
		{"unauthenticated", f.auth.config.Origin, "application/json", false, 401},
		{"cross-origin", "https://unrelated.example.test", "application/json", true, 403},
		{"no-origin", "", "application/json", true, 403},
	} {
		t.Run(tc.label, func(t *testing.T) {
			r := httptest.NewRequest("POST", f.auth.config.Origin+confirmationPath, strings.NewReader(good))
			r.Header.Set("Origin", tc.origin)
			r.Header.Set("Content-Type", tc.content)
			if tc.session {
				r.AddCookie(f.session)
			}
			w := httptest.NewRecorder()
			f.handler.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("got %d, want %d", w.Code, tc.code)
			}
		})
	}
	for _, path := range []string{"/api/free-accounts", confirmationPath + "?state=active", confirmationPath + "/" + strings.Repeat("0", 32)} {
		r := httptest.NewRequest("GET", f.auth.config.Origin+path, nil)
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code != 401 {
			t.Fatalf("unprotected GET %s: %d", path, w.Code)
		}
	}
	f.call(t, "POST", confirmationPath, good, 201) // Rejected bodies must not consume the key.
}

func TestPlanConfirmationAPIReceiptsAndStopOwnership(t *testing.T) {
	f := newConfirmationFixture(t)
	id1 := f.account(t, "first@example.test", "plus")
	id2 := f.account(t, "second@example.test", "team")
	submit := func(key string, ids []int64, wantStatus int, wantReplay bool) store.PlanConfirmationBatch {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"request_key": key, "account_ids": ids})
		w := f.call(t, "POST", confirmationPath, string(body), wantStatus)
		var result struct {
			Success bool
			Batch   store.PlanConfirmationBatch
			Reused  *bool
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if !result.Success || result.Reused == nil || *result.Reused != wantReplay || result.Batch.ID == "" {
			t.Fatalf("invalid receipt: %s", w.Body.String())
		}
		return result.Batch
	}
	first := submit("first", []int64{id1}, 201, false)
	second := submit("second", []int64{id2, id1, id1}, 201, false)
	if first.Counts.Accepted != 1 || second.Counts.Requested != 2 || second.Counts.Accepted != 1 || second.Counts.AlreadyRunning != 1 {
		t.Fatalf("overlap counts: %+v", second.Counts)
	}
	replay := submit("second", []int64{id1, id2}, 200, true)
	if replay.ID != second.ID {
		t.Fatalf("replayed batch %s, want %s", replay.ID, second.ID)
	}
	f.call(t, "POST", confirmationPath, fmt.Sprintf(`{"request_key":"second","account_ids":[%d]}`, id1), 409)
	f.call(t, "POST", confirmationPath+"/"+second.ID+"/stop", `{"ids":[]}`, 400)
	for range 2 {
		w := f.call(t, "POST", confirmationPath+"/"+second.ID+"/stop", "{}", 200)
		var response struct{ Batch store.PlanConfirmationBatch }
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if response.Batch.State != "stopped" || response.Batch.Counts.Canceled != 1 || response.Batch.Counts.AlreadyRunning != 1 {
			t.Fatalf("stop receipt: %+v", response.Batch)
		}
	}
	w := f.call(t, "GET", confirmationPath+"/"+first.ID, "", 200)
	var detail struct{ Batch store.PlanConfirmationBatch }
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Batch.State != "active" || len(detail.Batch.Items) != 1 || detail.Batch.Items[0].State != "queued" || detail.Batch.PauseReason != nil {
		t.Fatalf("other batch changed: %+v", detail.Batch)
	}
}

func TestPlanConfirmationAPIAutomaticPause(t *testing.T) {
	f := newConfirmationFixture(t)
	ctx := t.Context()
	const email = "workspace@example.test"
	f.account(t, email, "team")
	_, a, err := f.store.BeginAttempt(ctx, store.Credentials{Email: email, Password: "private-fixture-password"})
	if err != nil {
		t.Fatal(err)
	}
	err = f.store.FinishAttempt(ctx, a.ID, false, nil, &store.Failure{Code: "deactivated_workspace", HTTPStatus: 402})
	a.Release()
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.SetAutoRecoveryEnabled(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err = f.store.EnqueueWorkspaceConfirmations(ctx); err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		if err = f.store.SetAutoRecoveryEnabled(ctx, enabled); err != nil {
			t.Fatal(err)
		}
		w := f.call(t, "GET", confirmationPath+"?state=active", "", 200)
		var response struct{ Batches []store.PlanConfirmationBatch }
		if err = json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if len(response.Batches) != 1 || response.Batches[0].Trigger != "workspace" || response.Batches[0].Items != nil {
			t.Fatalf("active summaries: %+v", response)
		}
		check := func(b store.PlanConfirmationBatch) {
			t.Helper()
			if enabled && b.PauseReason != nil || !enabled && (b.PauseReason == nil || *b.PauseReason != "auto_recovery_disabled") {
				t.Fatalf("enabled=%v, batch=%+v", enabled, b)
			}
		}
		check(response.Batches[0])
		w = f.call(t, "GET", confirmationPath+"/"+response.Batches[0].ID, "", 200)
		var detail struct{ Batch store.PlanConfirmationBatch }
		if err = json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
			t.Fatal(err)
		}
		check(detail.Batch)
	}
}
