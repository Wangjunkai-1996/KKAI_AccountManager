package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func TestImageSupplyLoginFallsBackBeforeOneBrowserAttempt(t *testing.T) {
	ctx := context.Background()
	history, err := store.Open(filepath.Join(t.TempDir(), "accounts.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	if err = history.ConfigureImageSupply(ctx, "auth-test", "image-test"); err != nil {
		t.Fatal(err)
	}
	if _, err = history.SetImageSupplyEnabled(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	const saved = "http://stale.example:8080"
	var account store.Account
	for _, plan := range []string{"team", "free"} {
		var attempt store.Attempt
		account, attempt, err = history.BeginAttempt(ctx, store.Credentials{Email: "fixture@example.test", Password: "fixture", Proxy: saved})
		if err != nil {
			t.Fatal(err)
		}
		err = history.FinishAttempt(ctx, attempt.ID, true, &store.Result{PlanType: plan, AccessToken: "codex-at", RefreshToken: "codex-rt"}, nil)
		attempt.Release()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, err := history.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("claim login task=%+v err=%v", task, err)
	}
	var events []string
	service := &imageSupplyService{store: history, ctx: ctx,
		checkProxy: func(_ context.Context, proxy string) (login.ProxyCheckResult, error) {
			events = append(events, "probe:"+proxy)
			if proxy == saved {
				return login.ProxyCheckResult{HTTPStatus: http.StatusProxyAuthRequired}, nil
			}
			return login.ProxyCheckResult{Reachable: true, HTTPStatus: http.StatusForbidden}, nil
		},
		login: func(ctx context.Context, _, _, _, proxy, _ string) (*login.WebImageCredentials, error) {
			events = append(events, "login:"+proxy)
			if !login.IsSingleAttempt(ctx) {
				t.Error("image OAuth did not use the one-browser-attempt context")
			}
			return nil, &recoveryOperationError{Code: "invalid_totp", RequiresAction: true}
		},
	}
	service.executeLogin(*task)
	if !slices.Equal(events, []string{"probe:" + saved, "probe:direct", "login:direct"}) {
		t.Fatalf("unexpected proxy and OAuth order: %v", events)
	}
	rows, err := history.ListImageSupplyAccounts(ctx, store.ImageSupplyFilter{View: "bindings"})
	if err != nil || len(rows.Rows) != 1 || rows.Rows[0].ImageSupply.State != "review_required" || rows.Rows[0].ImageSupply.Reason != "invalid_totp" {
		t.Fatalf("unexpected deterministic failure outcome: %+v err=%v", rows, err)
	}
	credentials, err := history.GetCredentialsByID(ctx, account.ID)
	if err != nil || credentials.Proxy != saved {
		t.Fatalf("fallback did not preserve stored proxy: %v", err)
	}
}

func TestDirectImageLoginFailureAutomaticallyLeavesPool(t *testing.T) {
	for _, tc := range []struct {
		name, stage string
		status      int
		remove      bool
	}{
		{"confirmed", login.LoginStageEmail, http.StatusBadRequest, true},
		{"target_receipt", login.LoginStageEmail, 0, true},
		{"ordinary_404", login.LoginStageEmail, 0, true},
		{"wrong_stage", login.LoginStagePassword, http.StatusBadRequest, false},
		{"rate_limit", login.LoginStageEmail, http.StatusTooManyRequests, false},
		{"no_browser_start", login.LoginStageEmail, http.StatusBadRequest, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			s, h, logins := newBatchLoginFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "target_receipt" {
					if r.Method == http.MethodGet {
						_, _ = w.Write([]byte(`{"target_instance":"image-test","row":null}`))
						return
					}
					var command struct {
						Desired   string `json:"desired_state"`
						Operation string `json:"operation_id"`
						Revision  int64  `json:"managed_revision"`
					}
					id, err := strconv.ParseInt(filepath.Base(r.URL.Path), 10, 64)
					if err != nil || r.Method != http.MethodPut || json.NewDecoder(r.Body).Decode(&command) != nil || command.Desired != "removed" {
						t.Error("unexpected automatic removal request")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					row := store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: id,
						OperationID: command.Operation, AcceptedRevision: command.Revision,
						ActiveRevision: command.Revision, DesiredState: "removed", State: "removed"}
					_ = json.NewEncoder(w).Encode(map[string]any{"target_instance": "image-test", "row": row})
					return
				}
				if tc.name != "ordinary_404" || r.Method != http.MethodGet {
					t.Error("unexpected request to the simulated target")
				}
				reads.Add(1)
				http.NotFound(w, r)
			}))
			original := batchAdmit(t, h)
			task := claimBatchWork(t, s, "login")
			if err := s.store.MarkImageLoginStarted(s.ctx, task); err != nil {
				t.Fatal(err)
			}
			if tc.name != "no_browser_start" {
				if err := s.store.BeginImageLoginBrowserAttempt(s.ctx, task); err != nil {
					t.Fatal(err)
				}
			}
			// Replay the structured browser failure through the normal worker.
			info := login.LoginErrorInfo{Code: login.LoginErrorEmailVerificationRequired, Stage: tc.stage, HTTPStatus: tc.status}
			failure := &recoveryOperationError{Code: info.Code, HTTPStatus: info.HTTPStatus, RequiresAction: true}
			s.loginFailure(task, failure, info, *original.Email)
			if s.storageFailed.Load() || logins.Load() != 0 {
				t.Fatal("local failure settlement failed or tried to log in again")
			}
			account, err := s.store.GetAccountByID(s.ctx, original.AccountID)
			if err != nil || account.IsTerminalUnavailable() {
				t.Fatalf("failure incorrectly retired the source account, %v", err)
			}
			if !tc.remove {
				got := batchQueryReceipt(t, h, imageTestKey)
				if !got.Stopped() || got.LoginProgress == nil || got.LoginProgress.Removal != nil ||
					got.LoginProgress.Retirement != nil || got.Relation != "current" || got.RetryAllowed {
					t.Fatalf("invalid evidence changed the pool binding %+v", got)
				}
				if control, err := s.store.ClaimImageTask(s.ctx, "control"); err != nil || control != nil {
					t.Fatalf("unexpected control work %+v, %v", control, err)
				}
				return
			}
			check := func(want string) *store.ImageLoginPoolRemoval {
				t.Helper()
				got := batchQueryTimeline(t, h, imageTestKey)
				p := got.LoginProgress
				if got.OperationID != original.OperationID || got.Relation != "superseded" || got.TaskState != "canceled" ||
					got.Stopped() || got.RetryAllowed || got.NextRetryAt != nil || p == nil || p.Outcome != "failed" ||
					p.ReasonCode == nil || *p.ReasonCode != failure.Code || p.Retirement != nil || p.Removal == nil ||
					p.Removal.State != want || (p.Removal.RemovedAt != nil) != (want == "confirmed") ||
					got.Timeline.Steps["login"].State != "failed" || got.Timeline.Steps["apply"].State != "skipped" ||
					got.Timeline.Steps["verify"].State != "skipped" {
					t.Fatalf("wanted %s with original failure, got %+v and %+v", want, got, p)
				}
				return p.Removal
			}
			check("pending")
			removal := claimBatchWork(t, s, "control")
			if removal.BindingID != task.BindingID || removal.DesiredState != "removed" || removal.Permanent ||
				!removal.Automatic || removal.Sent || removal.ManagedRevision <= task.ManagedRevision {
				t.Fatalf("unexpected removal task %+v", removal)
			}
			if tc.name == "target_receipt" {
				s.executeControl(removal)
				check("confirmed")
				if s.storageFailed.Load() {
					t.Fatal("automatic removal failed")
				}
				return
			}
			if tc.name == "ordinary_404" {
				s.executeControl(removal)
				if reads.Load() != 1 {
					t.Fatal("expected one point read")
				}
				check("unconfirmed")
				return
			}
			proof := store.ImageRemoteAccount{SourceInstance: task.SourceInstance, AccountID: task.AccountID,
				OperationID: removal.OperationID, AcceptedRevision: removal.ManagedRevision, ActiveRevision: removal.ManagedRevision,
				DesiredState: "removed", State: "removed"}
			reconcile := func(row store.ImageRemoteAccount) error {
				return s.store.ReconcileImageAccount(s.ctx, task.TargetInstance, row)
			}
			if err := reconcile(proof); !errors.Is(err, store.ErrImageConflict) {
				t.Fatalf("accepted receipt before send, %v", err)
			}
			check("pending")
			if err := s.store.MarkImageTaskSent(s.ctx, removal); err != nil {
				t.Fatal(err)
			}
			wrong := proof
			wrong.OperationID = task.OperationID
			if err := reconcile(wrong); !errors.Is(err, store.ErrImageConflict) {
				t.Fatalf("accepted a different operation, %v", err)
			}
			check("pending")
			if err := reconcile(proof); err != nil {
				t.Fatal(err)
			}
			first := check("confirmed")
			if err := reconcile(proof); err != nil {
				t.Fatal(err)
			}
			w := h.call(http.MethodPost, imageBatchURL, imageTestBody)
			checkBatchResponse(t, w, http.StatusOK)
			var replay struct {
				Replayed bool
				Receipt  store.ImageLoginReceipt
			}
			if err := json.Unmarshal(w.Body.Bytes(), &replay); err != nil {
				t.Fatal(err)
			}
			p := replay.Receipt.LoginProgress
			if !replay.Replayed || replay.Receipt.OperationID != original.OperationID || p == nil || p.Outcome != "failed" ||
				p.ReasonCode == nil || *p.ReasonCode != failure.Code || p.Retirement != nil || p.Removal == nil ||
				p.Removal.State != "confirmed" || p.Removal.RemovedAt == nil || !p.Removal.RemovedAt.Equal(*first.RemovedAt) {
				t.Fatalf("replay lost the original failure or first confirmation %+v", p)
			}
		})
	}
}

func TestImageUsernameAlreadyExistsRetriesOnce(t *testing.T) {
	for _, tc := range []struct {
		name, code, stage string
		status            int
		retry             bool
		verifyOnRetry     bool
	}{
		{"http_collision", "username_already_exists", "password", http.StatusBadRequest, true, false},
		{"callback_collision", "username_already_exists", "oauth", 0, true, false},
		{"collision_then_email_verification", "username_already_exists", "oauth", http.StatusBadRequest, true, true},
		{"other_bad_request", "invalid_request", "password", http.StatusBadRequest, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h, _ := newBatchLoginFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("failed login must not access the image target")
				http.NotFound(w, r)
			}))
			original := batchAdmit(t, h)
			info := login.LoginErrorInfo{Code: tc.code, Stage: tc.stage, HTTPStatus: tc.status}
			failure := imageChallengeWithRetryAfter{
				error: &recoveryOperationError{Code: "login_required", HTTPStatus: tc.status, RequiresAction: true},
				delay: 90 * time.Second,
			}
			attempt := func(task store.ImageTask) {
				t.Helper()
				if err := s.store.MarkImageLoginStarted(s.ctx, task); err != nil {
					t.Fatal(err)
				}
				if err := s.store.BeginImageLoginBrowserAttempt(s.ctx, task); err != nil {
					t.Fatal(err)
				}
				s.loginFailure(task, failure, info, *original.Email)
			}
			task := claimBatchWork(t, s, "login")
			start := time.Now().Truncate(time.Millisecond)
			attempt(task)
			got := batchQueryReceipt(t, h, imageTestKey)
			if tc.retry {
				if got.TaskState != "retry_wait" || got.TaskReason == nil || *got.TaskReason != tc.code ||
					got.NextRetryAt == nil || got.NextRetryAt.Before(start.Add(failure.delay)) || got.Stopped() {
					t.Fatalf("expected a delayed retry with the original code: %+v", got)
				}
				if early, err := s.store.ClaimImageTask(s.ctx, "login"); early != nil || err != nil {
					t.Fatalf("retry ran before its deadline: %+v %v", early, err)
				}
				_, _, err := s.store.ApplyImageSupplyAction(s.ctx, store.ImageSupplyAction{
					Action: "retry", RequestKey: "retry-collision", AccountID: original.AccountID, ExpectedRevision: got.ControlRevision,
				})
				if err != nil {
					t.Fatal(err)
				}
				retry := claimBatchWork(t, s, "login")
				if retry.OperationID != task.OperationID || retry.Attempts != 1 {
					t.Fatalf("retried a different operation: %+v", retry)
				}
				if tc.verifyOnRetry {
					info = login.LoginErrorInfo{Stage: login.LoginStageEmail, Code: login.LoginErrorEmailVerificationRequired}
					failure.error = &recoveryOperationError{Code: info.Code, RequiresAction: true}
				}
				attempt(retry)
				got = batchQueryReceipt(t, h, imageTestKey)
				if tc.verifyOnRetry {
					p := got.LoginProgress
					if got.NextRetryAt != nil || p == nil || p.ReasonCode == nil || *p.ReasonCode != info.Code ||
						p.Removal == nil || p.Removal.State != "pending" || p.Retirement != nil {
						t.Fatalf("retry did not transition into removal: %+v", got)
					}
					remove := claimBatchWork(t, s, "control")
					if !remove.Automatic || remove.Permanent || remove.DesiredState != "removed" ||
						remove.BindingID != task.BindingID {
						t.Fatalf("unexpected removal after email verification: %+v", remove)
					}
					return
				}
			}
			if got.TaskState != "review_required" || !got.Stopped() || got.NextRetryAt != nil ||
				got.LoginProgress == nil || got.LoginProgress.Removal != nil || got.LoginProgress.Retirement != nil {
				t.Fatalf("unexpected stopped result: %+v", got)
			}
			if tc.retry && (got.TaskReason == nil || *got.TaskReason != tc.code ||
				got.LoginProgress.ReasonCode == nil || *got.LoginProgress.ReasonCode != tc.code) {
				t.Fatalf("lost exact upstream code: %+v", got)
			}
			if remove, err := s.store.ClaimImageTask(s.ctx, "control"); remove != nil || err != nil {
				t.Fatalf("unexpected removal after OAuth conflict: %+v %v", remove, err)
			}
		})
	}
}

func TestImageSupplyRecoversLostReceiptAfterRestart(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "accounts.db")
	history, err := store.Open(db, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = history.Close() }()
	if err := history.ConfigureImageSupply(ctx, "auth-test", "image-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := history.SetImageSupplyEnabled(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	for _, plan := range []string{"team", "free"} {
		_, attempt, err := history.BeginAttempt(ctx, store.Credentials{Email: "fixture@example.test", Password: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		err = history.FinishAttempt(ctx, attempt.ID, true, &store.Result{PlanType: plan, AccessToken: "codex-at", RefreshToken: "codex-rt"}, nil)
		attempt.Release()
		if err != nil {
			t.Fatal(err)
		}
	}
	task, err := history.ClaimImageTask(ctx, "login")
	if err != nil || task == nil {
		t.Fatalf("login task missing: %v", err)
	}
	if err = history.MarkImageLoginStarted(ctx, *task); err != nil {
		t.Fatal(err)
	}
	if err = history.SaveImageLoginResult(ctx, *task, store.ImageCredentials{AccessToken: "web-at", RefreshToken: "web-rt", ExpectedEmail: "fixture@example.test"}); err != nil {
		t.Fatal(err)
	}
	task, err = history.ClaimImageTask(ctx, "control")
	if err != nil || task == nil {
		t.Fatalf("delivery task missing: %v", err)
	}

	var remote atomic.Pointer[store.ImageRemoteAccount]
	var writes atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			writes.Add(1)
			var body struct {
				OperationID string                 `json:"operation_id"`
				Credentials store.ImageCredentials `json:"credentials"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.OperationID != task.OperationID || body.Credentials.RefreshToken != "web-rt" {
				t.Error("unexpected frozen delivery payload")
				w.WriteHeader(422)
				return
			}
			webID := "fixture-web-user"
			now := time.Now().UTC()
			remote.Store(&store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: task.AccountID,
				OperationID: task.OperationID, AcceptedRevision: task.ManagedRevision, ActiveRevision: task.ManagedRevision,
				CredentialRevision: 1, DesiredState: "active", State: "ready", WebUserID: &webID, CheckedAt: &now})
			// The target committed, but the response was lost before AUTH received it.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: remote.Load()})
	}))
	defer target.Close()
	client := &imageSupplyClient{base: target.URL, source: "auth-test", target: "image-test", http: target.Client()}
	if err = history.MarkImageTaskSent(ctx, *task); err != nil {
		t.Fatal(err)
	}
	if _, err = client.put(ctx, *task); err == nil {
		t.Fatal("first delivery should lose its response")
	}
	if err = history.Close(); err != nil {
		t.Fatal(err)
	}
	history, err = store.Open(db, "")
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := history.ClaimImageTask(ctx, "control")
	if err != nil || recovered == nil || !recovered.Sent || recovered.OperationID != task.OperationID || recovered.Credentials == nil {
		t.Fatalf("missing durable delivery checkpoint: %v", err)
	}
	service := &imageSupplyService{store: history, ctx: ctx, client: client}
	service.executeControl(*recovered)
	if writes.Load() != 1 || service.storageFailed.Load() {
		t.Fatalf("delivery was repeated or storage stopped: writes=%d", writes.Load())
	}
	listing, err := history.ListImageSupplyAccounts(ctx, store.ImageSupplyFilter{View: "bindings"})
	if err != nil || len(listing.Rows) != 1 || listing.Rows[0].ImageSupply.State != "ready" {
		t.Fatalf("read-back did not settle the task: %+v %v", listing, err)
	}

	// A 401 attributed to the just-installed generation should enqueue one
	// recovery, even when the same target observation is read repeatedly.
	row := *remote.Load()
	endpoint, status := "web_poll", http.StatusUnauthorized
	row.State = "reauth_required"
	row.Observation = &store.ImageObservation{ID: "47cdbcd0-8885-4a6b-a300-e428d44e006a", Kind: "auth_invalid", Stage: "poll", SourceEndpoint: &endpoint,
		ObservedWebUserID: row.WebUserID, HTTPStatus: &status, Code: "upstream_401", ManagedRevision: row.ActiveRevision, CredentialRevision: row.CredentialRevision, CheckedAt: time.Now().UTC()}
	for range 2 {
		if err = history.ReconcileImageAccount(ctx, "image-test", row); err != nil {
			t.Fatal(err)
		}
	}
	recovery, err := history.ClaimImageTask(ctx, "login")
	if err != nil || recovery == nil || recovery.Reason != "reauthorize" || recovery.ManagedRevision <= task.ManagedRevision || recovery.Credentials != nil {
		t.Fatalf("missing recovery for current 401: %v", err)
	}
	duplicate, err := history.ClaimImageTask(ctx, "login")
	if err != nil || duplicate != nil {
		t.Fatal("duplicated recovery")
	}
	_, original, err := history.GetOAuthResultByID(ctx, task.AccountID)
	if err != nil || original.RefreshToken != "codex-rt" {
		t.Fatal("web delivery changed the Codex credentials")
	}
}

func TestImageSupplyArchivesSupersededOperationThroughReadOnlyPoint(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "accounts.db")
	history, err := store.Open(path, "")
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	if err := history.ConfigureImageSupply(ctx, "auth-test", "image-test"); err != nil {
		t.Fatal(err)
	}
	if _, err := history.SetImageSupplyEnabled(ctx, true, 0); err != nil {
		t.Fatal(err)
	}
	const email = "superseded@example.test"
	for _, plan := range []string{"team", "free"} {
		_, attempt, err := history.BeginAttempt(ctx, store.Credentials{Email: email, Password: "only-a-test-password"})
		if err != nil {
			t.Fatal(err)
		}
		err = history.FinishAttempt(ctx, attempt.ID, true, &store.Result{PlanType: plan, AccessToken: "only-a-test-codex-at", RefreshToken: "only-a-test-codex-rt"}, nil)
		attempt.Release()
		if err != nil {
			t.Fatal(err)
		}
	}
	pending, err := history.ClaimImageTask(ctx, "login")
	if err != nil || pending == nil {
		t.Fatalf("missing login task: %v", err)
	}
	if err := history.MarkImageLoginStarted(ctx, *pending); err != nil {
		t.Fatal(err)
	}
	if err := history.SaveImageLoginResult(ctx, *pending, store.ImageCredentials{AccessToken: "only-a-test-web-at", RefreshToken: "only-a-test-web-rt", ExpectedEmail: email}); err != nil {
		t.Fatal(err)
	}
	old, err := history.ClaimImageTask(ctx, "control")
	if err != nil || old == nil {
		t.Fatalf("missing control task: %v", err)
	}
	if err := history.MarkImageTaskSent(ctx, *old); err != nil {
		t.Fatal(err)
	}
	list, err := history.ListImageSupplyAccounts(ctx, store.ImageSupplyFilter{View: "bindings"})
	if err != nil || len(list.Rows) != 1 || list.Rows[0].ImageSupply == nil {
		t.Fatalf("missing binding: %v", err)
	}
	row := list.Rows[0]
	pause := store.ImageSupplyAction{
		RequestKey: "fixture-explicit-pause", AccountID: row.AccountID, Action: "pause",
		ExpectedRevision: row.ImageSupply.Revision, ExpectedSourceVersion: row.SourceVersion,
	}
	applyPause := func() *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(pause)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/api/image-supply/actions", strings.NewReader(string(raw)))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		(&imageSupplyService{store: history}).handleActions(response, request)
		if response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), "only-a-test-") {
			t.Fatal("action response cached or exposed a secret")
		}
		return response
	}
	applied := applyPause()
	if applied.Code != http.StatusAccepted {
		t.Fatalf("pause HTTP status = %d", applied.Code)
	}
	var accepted store.ImageSupplyReceipt
	if err := json.Unmarshal(applied.Body.Bytes(), &accepted); err != nil || accepted.OperationID == "" || accepted.OperationID == old.OperationID {
		t.Fatalf("invalid pause receipt: %v", err)
	}

	current, err := history.ClaimImageTask(ctx, "control")
	if err != nil || current == nil || current.OperationID != accepted.OperationID {
		t.Fatalf("new pause could not advance independently of the old operation: %v", err)
	}
	if err := history.MarkImageTaskSent(ctx, *current); err != nil {
		t.Fatal(err)
	}
	// Model an acknowledgement lost after the newer command reached the target.
	var calls, responseStatus atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/internal/accounts" || r.URL.Query().Get("source_instance") != "auth-test" {
			t.Error("superseded lane must use only an account point read")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if status := responseStatus.Load(); status != 0 {
			w.WriteHeader(int(status))
			return
		}
		_ = json.NewEncoder(w).Encode(imageRemotePoint{
			Target: "image-test", Row: &store.ImageRemoteAccount{
				SourceInstance: "auth-test", AccountID: old.AccountID, OperationID: accepted.OperationID,
				AcceptedRevision: current.ManagedRevision, ActiveRevision: current.ManagedRevision, DesiredState: "paused", State: "paused",
			},
		})
	}))
	defer target.Close()
	service := &imageSupplyService{store: history, ctx: ctx, client: &imageSupplyClient{
		base: target.URL, source: "auth-test", target: "image-test", http: target.Client(),
	}}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	makeDue := func() {
		t.Helper()
		if _, err := db.ExecContext(ctx, "UPDATE image_tasks SET next_retry_at=0 WHERE operation_id=?", old.OperationID); err != nil {
			t.Fatal(err)
		}
	}
	assertUnknown := func() {
		t.Helper()
		snapshot, err := history.GetImageOperationHistory(ctx, old.OperationID)
		if err != nil || snapshot == nil || snapshot.OperationOutcome != "unknown" || snapshot.TaskState != "superseded_pending" {
			t.Fatalf("failed point check produced operation evidence: %+v err=%v", snapshot, err)
		}
		if service.reconcileSuperseded() {
			t.Fatal("point failure was not deferred")
		}
	}
	service.client.http = &http.Client{Transport: recoveryConcurrencyTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Error("old operation attempted a write on timeout")
		}
		return nil, context.DeadlineExceeded
	})}
	if !service.reconcileSuperseded() {
		t.Fatal("transport failure was not deferred")
	}
	assertUnknown()

	makeDue()
	service.client.http = target.Client()
	responseStatus.Store(http.StatusUnauthorized)
	if !service.reconcileSuperseded() || calls.Load() != 1 {
		t.Fatal("authentication fault was not observed")
	}
	assertUnknown()
	cfg, err := history.ImageSupplySettings(ctx)
	if err != nil || cfg.PausedReason != "integration_auth" {
		t.Fatalf("integration failure did not pause: %+v err=%v", cfg, err)
	}

	makeDue()
	responseStatus.Store(0)
	if !service.reconcileSuperseded() || calls.Load() != 2 || service.storageFailed.Load() {
		t.Fatalf("superseded operation was not inspected: calls=%d", calls.Load())
	}
	operation, err := history.GetImageOperationHistory(ctx, old.OperationID)
	if err != nil || operation == nil || operation.OperationOutcome != "superseded_unconfirmed" || operation.TaskState != "superseded" {
		t.Fatalf("old operation history = %+v err=%v", operation, err)
	}
	if service.reconcileSuperseded() || calls.Load() != 2 {
		t.Fatal("finalized operation was queried again")
	}
	replayed := applyPause()
	if replayed.Code != http.StatusOK {
		t.Fatalf("replay HTTP status = %d", replayed.Code)
	}
	var replay store.ImageSupplyReceipt
	if err := json.Unmarshal(replayed.Body.Bytes(), &replay); err != nil || replay.Operation == nil || replay.Operation.OperationID != accepted.OperationID ||
		replay.Operation.OperationOutcome != "unknown" || replay.Operation.TaskState != "running" {
		t.Fatalf("read-only old operation affected current receipt: %+v err=%v", replay.Operation, err)
	}
}

func TestImageSupplyClientRejectsRedirectsAndInvalidPointReceipts(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirected":
			redirected.Store(true)
		case "/internal/accounts":
			if r.URL.Query().Get("account_id") == "1" {
				http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
				return
			}
			_, _ = w.Write([]byte(`{"target_instance":"image-test"}`))
		}
	}))
	defer target.Close()
	keyFile := filepath.Join(t.TempDir(), "image.key")
	if err := os.WriteFile(keyFile, []byte("fixture-only-management-key-01234567"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENAI_LOGIN_IMAGE_URL", target.URL)
	t.Setenv("OPENAI_LOGIN_IMAGE_SOURCE_INSTANCE", "auth-test")
	t.Setenv("OPENAI_LOGIN_IMAGE_TARGET_INSTANCE", "image-test")
	t.Setenv("OPENAI_LOGIN_IMAGE_KEY_FILE", keyFile)
	client, err := loadImageSupplyClient()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2} {
		_, err = client.point(context.Background(), id)
		var code *imageManagementError
		if !errors.As(err, &code) || code.code != "invalid_response" {
			t.Fatalf("bad response was mistakenly usable: %v", err)
		}
	}
	if redirected.Load() {
		t.Fatal("management client followed a redirect")
	}
}

func TestValidImageManagementURLAllowsExplicitPrivateBridge(t *testing.T) {
	t.Setenv("OPENAI_LOGIN_IMAGE_ALLOWED_HOST", "172.30.1.1")
	if !validImageManagementURL("http://172.30.1.1:18083") {
		t.Fatal("configured private bridge should be accepted")
	}
	t.Setenv("OPENAI_LOGIN_IMAGE_ALLOWED_HOST", "172.30.1.2")
	if validImageManagementURL("http://172.30.1.1:18083") {
		t.Fatal("unconfigured private bridge should be rejected")
	}
}

func TestImageSupplyAccountsSortQuery(t *testing.T) {
	handler := &imageSupplyService{store: newTestHistory(t)}
	for _, tc := range []struct {
		query  string
		status int
	}{
		{"?view=bindings&sort=last_used_desc", http.StatusOK},
		{"?view=bindings&sort=quota_desc", http.StatusOK},
		{"?view=bindings&sort=generated_desc", http.StatusOK},
		{"?sort=generated_asc", http.StatusOK},
		{"?sort=invalid", http.StatusBadRequest},
		{"?view=backfill&sort=quota_asc", http.StatusBadRequest},
		{"?view=backfill&sort=generated_desc", http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		handler.handleAccounts(w, httptest.NewRequest(http.MethodGet, "/api/image-supply/accounts"+tc.query, nil))
		if w.Code != tc.status {
			t.Fatalf("%s: got %d, want %d", tc.query, w.Code, tc.status)
		}
		if tc.status == http.StatusOK {
			var data store.ImageSupplyList
			if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || data.Overview == nil || data.Overview.FreeAvailable != 0 {
				t.Fatalf("overview: %s err=%v", w.Body, err)
			}
		}
	}
}
