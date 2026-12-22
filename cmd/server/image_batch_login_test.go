package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const (
	imageBatchURL = "/api/image-supply/login-requests"
	imageTestKey  = "image-login-91928c61-021c-45c4-94f1-f8e350df12a6"
	imageTestKey2 = "image-login-91928c61-021c-45c4-94f1-f8e350df12a7"
	imageTestBody = `{"request_key":"` + imageTestKey + `","email":" New@example.test ","password":" fixture-password ","totp_secret":""}`
)

type batchLoginHTTP struct {
	admin   *adminAuth
	handler http.Handler
	cookie  *http.Cookie
}

func newBatchLoginHTTP(t *testing.T, s *imageSupplyService) batchLoginHTTP {
	t.Helper()
	a := testAdmin(t)
	ticket, err := a.ticket("session", time.Now().Add(time.Minute).Unix())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerImageLoginRequests(mux, s)
	mux.HandleFunc("/api/image-supply/actions", corsMiddleware(s.handleActions))
	return batchLoginHTTP{a, a.wrap(mux), &http.Cookie{Name: a.cookieName, Value: ticket}}
}

func (h batchLoginHTTP) call(method, path, body string, modify ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, h.admin.config.Origin+path, strings.NewReader(body))
	r.Header.Set("Origin", h.admin.config.Origin)
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	if h.cookie != nil {
		r.AddCookie(h.cookie)
	}
	for _, f := range modify {
		f(r)
	}
	w := httptest.NewRecorder()
	h.handler.ServeHTTP(w, r)
	return w
}

func imageTestQuery(keys ...string) string {
	raw, _ := json.Marshal(map[string][]string{"request_keys": keys})
	return string(raw)
}

func checkBatchResponse(t *testing.T, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("response %d, want %d, body=%s", w.Code, status, w.Body.String())
	}
	for _, secret := range []string{"fixture-password", "fixture-web-access", "fixture-web-refresh", "fixture-raw-progress", "request_hash", "payload_cipher"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("response exposed a private field")
		}
	}
}

func batchQueryReceipt(t *testing.T, h batchLoginHTTP, key string) store.ImageLoginReceipt {
	t.Helper()
	w := h.call(http.MethodPost, imageBatchURL+"/query", imageTestQuery(key))
	checkBatchResponse(t, w, 200)
	var body struct {
		Success bool
		AsOf    time.Time `json:"as_of"`
		Items   []struct {
			Found   bool
			Receipt *store.ImageLoginReceipt
		}
	}
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || !body.Success || body.AsOf.IsZero() || len(body.Items) != 1 || !body.Items[0].Found || body.Items[0].Receipt == nil {
		t.Fatalf("invalid query result: %s", w.Body.String())
	}
	return *body.Items[0].Receipt
}

func batchQueryTimeline(t *testing.T, h batchLoginHTTP, key string) store.ImageLoginReceipt {
	t.Helper()
	// The missing key still owns its position, while only the selected key receives detail.
	w := h.call(http.MethodPost, imageBatchURL+"/query", fmt.Sprintf(`{"request_keys":[%q,%q],"timeline_request_key":%q}`, imageTestKey2, key, key))
	checkBatchResponse(t, w, 200)
	var body struct {
		ProgressVersion int `json:"progress_version"`
		Items           []struct {
			Key     string `json:"request_key"`
			Found   bool
			Receipt *store.ImageLoginReceipt
		}
	}
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || body.ProgressVersion != 1 || len(body.Items) != 2 ||
		body.Items[0].Key != imageTestKey2 || body.Items[0].Found || body.Items[0].Receipt != nil ||
		body.Items[1].Key != key || !body.Items[1].Found || body.Items[1].Receipt == nil || body.Items[1].Receipt.Timeline == nil {
		t.Fatalf("invalid selected timeline result: %s", w.Body.String())
	}
	return *body.Items[1].Receipt
}

func batchAdmit(t *testing.T, h batchLoginHTTP) store.ImageLoginReceipt {
	t.Helper()
	w := h.call(http.MethodPost, imageBatchURL, imageTestBody)
	checkBatchResponse(t, w, 202)
	var body struct {
		Success, Replayed bool
		Receipt           store.ImageLoginReceipt
	}
	if json.Unmarshal(w.Body.Bytes(), &body) != nil || !body.Success || body.Replayed || body.Receipt.Disposition != "accepted" || body.Receipt.AccountID <= 0 || body.Receipt.OperationID == "" {
		t.Fatalf("invalid admission: %s", w.Body.String())
	}
	return body.Receipt
}

func newBatchLoginFixture(t *testing.T, remote http.Handler) (*imageSupplyService, batchLoginHTTP, *atomic.Int32) {
	t.Helper()
	history, err := store.Open(filepath.Join(t.TempDir(), "accounts.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = history.Close() })
	ctx := context.Background()
	if err = history.ConfigureImageSupply(ctx, "auth-test", "image-test"); err != nil {
		t.Fatal(err)
	}
	target := httptest.NewServer(remote)
	t.Cleanup(target.Close)
	logins := &atomic.Int32{}
	s := &imageSupplyService{store: history, ctx: ctx, client: &imageSupplyClient{base: target.URL, source: "auth-test", target: "image-test", http: target.Client()},
		checkProxy: func(context.Context, string) (login.ProxyCheckResult, error) {
			return login.ProxyCheckResult{Reachable: true}, nil
		},
		login: func(_ context.Context, email, password, totp, _, _ string) (*login.WebImageCredentials, error) {
			logins.Add(1)
			if email != "new@example.test" || password != " fixture-password " || totp != "" {
				t.Error("web login received different input")
			}
			return &login.WebImageCredentials{AccessToken: "fixture-web-access", RefreshToken: "fixture-web-refresh"}, nil
		}}
	return s, newBatchLoginHTTP(t, s), logins
}

func claimBatchWork(t *testing.T, s *imageSupplyService, lane string) store.ImageTask {
	t.Helper()
	task, err := s.store.ClaimImageTask(s.ctx, lane)
	if err != nil || task == nil {
		t.Fatalf("claim %s: %v", lane, err)
	}
	return *task
}

type imageChallengeWithRetryAfter struct {
	error
	delay time.Duration
}

func (e imageChallengeWithRetryAfter) Unwrap() error                     { return e.error }
func (e imageChallengeWithRetryAfter) RetryAfterDuration() time.Duration { return e.delay }

func TestImageDirectChallengeRetry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		delay   time.Duration
	}{
		{"default", login.ErrCloudflareChallenge, time.Minute},
		{"retry_after", imageChallengeWithRetryAfter{login.ErrCloudflareChallenge, 2*time.Minute + 500*time.Millisecond}, 2*time.Minute + 500*time.Millisecond},
		{"classified_retry_after", &recoveryOperationError{Code: "challenge", RetryAfterSeconds: 90}, 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h, _ := newBatchLoginFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Error("challenge must not reach the image target")
				http.NotFound(w, r)
			}))
			accepted := batchAdmit(t, h)
			accountID := accepted.AccountID
			s.login = func(context.Context, string, string, string, string, string) (*login.WebImageCredentials, error) {
				return nil, tc.failure
			}
			task := claimBatchWork(t, s, "login")
			start := time.Now().Truncate(time.Millisecond)
			s.executeLogin(task)
			end := time.Now()
			waiting := batchQueryReceipt(t, h, imageTestKey)
			if waiting.TaskState != "retry_wait" || waiting.TaskReason == nil || *waiting.TaskReason != "challenge" ||
				waiting.NextRetryAt == nil || waiting.NextRetryAt.Before(start.Add(tc.delay)) || waiting.NextRetryAt.After(end.Add(tc.delay)) {
				t.Fatalf("want %s retry delay, got %+v", tc.delay, waiting)
			}
			if next, err := s.store.ClaimImageTask(s.ctx, "login"); next != nil || err != nil {
				t.Fatalf("task ran before retry deadline: %+v %v", next, err)
			}
			if tc.name != "default" {
				return
			}
			if p := waiting.LoginProgress; p == nil || p.Outcome != "unknown" || p.ChallengeFailures == nil || *p.ChallengeFailures != 1 || p.Retirement != nil {
				t.Fatalf("initial challenge must be non-terminal: %+v", p)
			}
			// Advance through the existing retry action without waiting for the deadline.
			retryAction := store.ImageSupplyAction{
				RequestKey: "fixture-early-retry", Action: "retry", AccountID: accountID,
				ExpectedRevision: waiting.ControlRevision, ExpectedSourceVersion: 0,
			}
			_, _, err := s.store.ApplyImageSupplyAction(s.ctx, retryAction)
			if err != nil {
				t.Fatal(err)
			}
			retry := claimBatchWork(t, s, "login")
			if retry.ID != task.ID || retry.Attempts != 1 {
				t.Fatalf("want the same task after one attempt, got %+v", retry)
			}
			s.executeLogin(retry)
			r := batchQueryTimeline(t, h, imageTestKey)
			p := r.LoginProgress
			if r.TaskState != "review_required" || r.Relation != "current" || r.NextRetryAt != nil || r.RequiredAction != "none" || r.RetryAllowed ||
				p == nil || !p.Stopped || p.Outcome != "failed" || p.ChallengeFailures == nil || *p.ChallengeFailures != 2 || p.Retirement != nil ||
				r.Timeline.Steps["login"].State != "failed" || r.Timeline.Steps["apply"].State != "skipped" || r.Timeline.Steps["verify"].State != "skipped" {
				t.Fatalf("second challenge was not settled locally: %+v / %+v", p, r.Timeline)
			}
			replayed, replay, err := s.store.ApplyImageSupplyAction(s.ctx, retryAction)
			if err != nil || !replay || replayed.Operation == nil || !replayed.Operation.Stopped || replayed.Operation.OperationID != task.OperationID {
				t.Fatalf("action replay lost original stop: %+v %v", replayed.Operation, err)
			}
			account, err := s.store.GetAccountByID(s.ctx, accountID)
			if err != nil || account.IsTerminalUnavailable() {
				t.Fatalf("challenge retired the account: %v", err)
			}
			if task, err := s.store.ClaimImageTask(s.ctx, "control"); task != nil || err != nil {
				t.Fatalf("unexpected control task: %+v %v", task, err)
			}
		})
	}
}

func TestImageDirectOfficialRemovalProof(t *testing.T) {
	for _, tc := range []string{"confirmed", "ordinary_404"} {
		t.Run(tc, func(t *testing.T) {
			var accountID int64
			var pointReads atomic.Int32
			s, h, _ := newBatchLoginFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc == "ordinary_404" {
					if r.Method != http.MethodGet {
						t.Error("a 404 on the point read must not issue a write")
					}
					pointReads.Add(1)
					http.NotFound(w, r)
					return
				}
				result := imageRemotePoint{Target: "image-test"}
				if r.Method == http.MethodPut {
					cmd := decodeBatchTargetCommand(t, r)
					result.Row = &store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: accountID, OperationID: cmd.OperationID,
						AcceptedRevision: cmd.Revision, ActiveRevision: cmd.Revision, DesiredState: cmd.Desired,
						State: "removed", Permanent: true, TerminalBlocked: true}
				}
				_ = json.NewEncoder(w).Encode(result)
			}))
			accepted := batchAdmit(t, h)
			accountID = accepted.AccountID
			task := claimBatchWork(t, s, "login")
			if err := s.store.MarkImageLoginStarted(s.ctx, task); err != nil {
				t.Fatal(err)
			}
			if err := s.store.RetireImageLoginAccount(s.ctx, task, *accepted.Email, "account_deactivated", 403); err != nil {
				t.Fatal(err)
			}
			removal := claimBatchWork(t, s, "control")
			if removal.AccountID != accountID || removal.DesiredState != "removed" || !removal.Permanent {
				t.Fatalf("expected permanent pool removal, got %+v", removal)
			}
			assertPending := func() {
				t.Helper()
				r := batchQueryTimeline(t, h, imageTestKey)
				p := r.LoginProgress
				if p == nil || p.Outcome != "failed" || p.Retirement == nil ||
					p.Retirement.RemovalState != "pending" || p.Retirement.RemovedAt != nil ||
					r.Timeline.Steps["apply"].State != "skipped" || r.Timeline.Steps["verify"].State != "skipped" {
					t.Fatalf("retired login must remain pending until the matching removal receipt: %+v / %+v", p, r.Timeline)
				}
			}
			assertPending()
			if tc == "ordinary_404" {
				s.executeControl(removal)
				if pointReads.Load() != 1 {
					t.Fatal("removal did not reach the 404 point read")
				}
				assertPending()
				return
			}
			if err := s.store.MarkImageTaskSent(s.ctx, removal); err != nil {
				t.Fatal(err)
			}
			candidate := store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: accountID,
				AcceptedRevision: removal.ManagedRevision, ActiveRevision: removal.ManagedRevision, DesiredState: "removed",
				State: "removed", Permanent: true, TerminalBlocked: true}
			for _, proof := range []struct {
				operation string
				revision  int64
			}{
				{accepted.OperationID, removal.ManagedRevision},
				{removal.OperationID, removal.ManagedRevision + 1},
				{removal.OperationID, removal.ManagedRevision - 1},
			} {
				candidate.OperationID = proof.operation
				candidate.AcceptedRevision, candidate.ActiveRevision = proof.revision, proof.revision
				if err := s.store.ReconcileImageAccount(s.ctx, "image-test", candidate); !errors.Is(err, store.ErrImageConflict) {
					t.Fatalf("operation %s revision %d was accepted as removal proof: %v", proof.operation, proof.revision, err)
				}
				assertPending()
			}
			s.executeControl(removal)
			result, err := s.store.GetImageOperationHistory(s.ctx, removal.OperationID)
			if err != nil || result == nil || result.OperationOutcome != "removed" {
				t.Fatalf("pool did not confirm removal: %+v %v", result, err)
			}
			confirmed := batchQueryTimeline(t, h, imageTestKey).LoginProgress
			if confirmed == nil || confirmed.Outcome != "failed" || confirmed.Retirement == nil ||
				confirmed.Retirement.RemovalState != "confirmed" || confirmed.Retirement.RemovedAt == nil {
				t.Fatalf("original login lost the verified retirement: %+v", confirmed)
			}
			list, err := s.store.ListImageSupplyAccounts(s.ctx, store.ImageSupplyFilter{View: "bindings"})
			if err != nil || list.Total != 0 {
				t.Fatalf("removed account is still in the pool: %+v %v", list, err)
			}
		})
	}
}

type batchTargetCommand struct {
	OperationID string            `json:"operation_id"`
	Revision    int64             `json:"managed_revision"`
	Desired     string            `json:"desired_state"`
	Reason      string            `json:"reason"`
	Credentials map[string]string `json:"credentials"`
}

func decodeBatchTargetCommand(t *testing.T, r *http.Request) batchTargetCommand {
	t.Helper()
	var command batchTargetCommand
	if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/internal/accounts/auth-test/") || json.NewDecoder(r.Body).Decode(&command) != nil {
		t.Error("invalid target command")
	}
	return command
}

func TestImageBatchLoginFreshAccountEndToEnd(t *testing.T) {
	var snapshot atomic.Pointer[store.ImageRemoteAccount]
	var writes, reads atomic.Int32
	var accepted store.ImageLoginReceipt
	target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			reads.Add(1)
			if r.URL.Query().Has("account_id") {
				_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: snapshot.Load()})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"target_instance": "image-test", "rows": []*store.ImageRemoteAccount{snapshot.Load()}, "next_after_account_id": nil})
			}
			return
		}
		writes.Add(1)
		command := decodeBatchTargetCommand(t, r)
		if command.OperationID != accepted.OperationID || command.Revision != accepted.ManagedRevision || command.Desired != "active" || command.Reason != "enroll" || len(command.Credentials) != 3 ||
			command.Credentials["access_token"] != "fixture-web-access" || command.Credentials["refresh_token"] != "fixture-web-refresh" || command.Credentials["expected_email"] != "new@example.test" {
			t.Error("unexpected target command or credential fields")
		}
		pending := &store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: accepted.AccountID, OperationID: command.OperationID,
			AcceptedRevision: command.Revision, DesiredState: "active", State: "pending_validation"}
		snapshot.Store(pending)
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: pending})
	})
	s, h, logins := newBatchLoginFixture(t, target)
	accepted = batchAdmit(t, h)
	if accepted.EnrollmentSource != "direct_image" || accepted.OperationOutcome != "unknown" || accepted.TaskState != "queued" {
		t.Fatalf("admission confused with completion: %+v", accepted)
	}
	fixtureLogin := s.login
	s.login = func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.WebImageCredentials, error) {
		login.ReportProgress(ctx, "browser", "fixture-raw-progress")
		login.ReportProgress(ctx, "oauth", "fixture-raw-progress")
		login.ReportProgress(ctx, "fixture-raw-progress", "fixture-raw-progress")
		login.ReportProgress(ctx, "complete", "fixture-raw-progress")
		r := batchQueryTimeline(t, h, imageTestKey)
		if p := r.LoginProgress; p == nil || p.Outcome != "unknown" || p.BrowserAttempt == nil || *p.BrowserAttempt != 1 ||
			r.Timeline.Steps["login"].State != "running" || len(r.Timeline.BrowserSteps) != 2 ||
			r.Timeline.BrowserSteps[0].Stage != "browser" || r.Timeline.BrowserSteps[1].Stage != "oauth" {
			t.Fatalf("browser completion must not produce success before persistence: %+v / %+v", p, r.Timeline)
		}
		return fixtureLogin(ctx, email, password, totp, proxy, upstream)
	}
	s.executeLogin(claimBatchWork(t, s, "login"))
	loggedIn := batchQueryTimeline(t, h, imageTestKey)
	if loggedIn.LoginProgress == nil || loggedIn.LoginProgress.Outcome != "succeeded" || loggedIn.OperationOutcome != "unknown" ||
		loggedIn.Timeline.Steps["login"].State != "done" || loggedIn.Timeline.Steps["apply"].State == "done" {
		t.Fatalf("persisted login and image delivery must remain distinct: %+v / %+v", loggedIn.LoginProgress, loggedIn.Timeline)
	}
	s.executeControl(claimBatchWork(t, s, "control"))
	before := reads.Load()
	pending := batchQueryReceipt(t, h, imageTestKey)
	if reads.Load() != before || pending.OperationOutcome != "unknown" || pending.AcceptedRevision != accepted.ManagedRevision || pending.ActiveRevision != 0 {
		t.Fatalf("query made a network request or marked pending as complete: %+v", pending)
	}
	if pending.Timeline != nil {
		t.Fatal("default receipt query returned unsolicited step detail")
	}
	verified := *snapshot.Load()
	user, workspace, plan, quota, now := "fixture-user", "fixture-personal-workspace", "free", 6, time.Now().UTC()
	verified.State, verified.ActiveRevision, verified.CredentialRevision = "ready", verified.AcceptedRevision, 1
	verified.WebUserID, verified.WorkspaceID, verified.PlanType, verified.QuotaRemaining, verified.CheckedAt = &user, &workspace, &plan, &quota, &now
	snapshot.Store(&verified)
	s.reconcile()
	complete := batchQueryReceipt(t, h, imageTestKey)
	if complete.OperationOutcome != "installed" || complete.TaskState != "done" || complete.ActiveRevision != accepted.ManagedRevision || complete.QuotaRemaining == nil || *complete.QuotaRemaining != quota || logins.Load() != 1 || writes.Load() != 1 {
		t.Fatalf("unexpected closed loop: %+v (web logins=%d, target writes=%d)", complete, logins.Load(), writes.Load())
	}
	attempts, err := s.store.ListAttempts(s.ctx, "new@example.test", 10)
	if err != nil || len(attempts) != 0 {
		t.Fatalf("direct login entered the ordinary login workflow: count=%d, err=%v", len(attempts), err)
	}
	imports, err := s.store.ListSub2ImportStatuses(s.ctx)
	if err != nil || len(imports) != 0 {
		t.Fatalf("direct login entered the Sub2 delivery workflow: count=%d, err=%v", len(imports), err)
	}
	w := h.call(http.MethodPost, imageBatchURL, imageTestBody)
	checkBatchResponse(t, w, 200)
	if !strings.Contains(w.Body.String(), `"replayed":true`) || !strings.Contains(w.Body.String(), accepted.OperationID) {
		t.Fatal("replay lost the original operation")
	}
}

func TestImageBatchLoginCompletedBrowserCannotPublishSupersededCredentials(t *testing.T) {
	s, h, _ := newBatchLoginFixture(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("no target request belongs to a superseded browser claim")
	}))
	accepted := batchAdmit(t, h)
	fixtureLogin := s.login
	s.login = func(ctx context.Context, email, password, totp, proxy, upstream string) (*login.WebImageCredentials, error) {
		login.ReportProgress(ctx, "complete", "fixture-raw-progress")
		_, _, err := s.store.ApplyImageSupplyAction(ctx, store.ImageSupplyAction{
			RequestKey: "fixture-pause-during-login", Action: "pause", AccountID: accepted.AccountID,
			ExpectedRevision: accepted.ControlRevision, ExpectedSourceVersion: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		return fixtureLogin(ctx, email, password, totp, proxy, upstream)
	}
	s.executeLogin(claimBatchWork(t, s, "login"))
	r := batchQueryTimeline(t, h, imageTestKey)
	if r.Relation != "superseded" || r.LoginProgress != nil && r.LoginProgress.Outcome == "succeeded" || r.Timeline.Steps["login"].State == "done" {
		t.Fatalf("a superseded browser claim must not publish login success: relation=%s progress=%+v timeline=%+v", r.Relation, r.LoginProgress, r.Timeline)
	}
}

func TestImageBatchLoginHTTPBoundary(t *testing.T) {
	s, h, _ := newBatchLoginFixture(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("HTTP boundary test must only use local storage")
	}))
	withoutCookie := h
	withoutCookie.cookie = nil
	for _, path := range []string{imageBatchURL, imageBatchURL + "/query"} {
		checkBatchResponse(t, withoutCookie.call(http.MethodPost, path, `{}`), 401)
		checkBatchResponse(t, h.call(http.MethodPost, path, `{}`, func(r *http.Request) { r.Header.Set("Origin", "https://other.example.test") }), 403)
		checkBatchResponse(t, h.call(http.MethodGet, path, ""), 405)
	}
	for _, body := range []string{`null`, `[]`, imageTestBody + `{}`, `{"before":"fixture-password"}`,
		strings.Replace(imageTestBody, `"password":`, `"password":null,"password":`, 1),
		strings.Replace(imageTestBody, `"totp_secret":""`, `"totp_secret":null`, 1),
		strings.Replace(imageTestBody, `"totp_secret":""`, `"totp_secret":"", "expected_revision":1`, 1),
		strings.TrimSuffix(imageTestBody, "}") + `,"expected_operation_id":"91928c61-021c-45c4-94f1-f8e350df12a6","expected_revision":1e0}`} {
		checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, body), 400)
	}
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, strings.Repeat(" ", 32<<10)+imageTestBody), 413)
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, imageTestBody, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }), 415)
	for _, body := range []string{`{"request_keys":null}`, `{"request_keys":[]}`, `{"request_keys":[null]}`, imageTestQuery(imageTestKey, imageTestKey)} {
		checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL+"/query", body), 400)
	}
	for _, selection := range []string{`null`, `"bad-key"`, fmt.Sprintf("%q", imageTestKey2)} {
		body := fmt.Sprintf(`{"request_keys":[%q],"timeline_request_key":%s}`, imageTestKey, selection)
		checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL+"/query", body), 400)
	}
	accepted := batchAdmit(t, h)
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL,
		strings.Replace(imageTestBody, "fixture-password", "different-password", 1)), 409)
	s.storageFailed.Store(true)
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, imageTestBody), 200)
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL,
		strings.ReplaceAll(imageTestBody, imageTestKey, imageTestKey2)), 503)
	if r := batchQueryReceipt(t, h, imageTestKey); r.OperationID != accepted.OperationID || r.RetryAllowed || r.RequiredAction != "repair_configuration" {
		t.Fatal("local query lost known request during a system pause")
	}
	w := h.call(http.MethodPost, imageBatchURL+"/query", imageTestQuery(imageTestKey2, imageTestKey))
	checkBatchResponse(t, w, 200)
	var items struct {
		Items []struct {
			Key     string `json:"request_key"`
			Found   bool
			Receipt *store.ImageLoginReceipt
		}
	}
	if json.Unmarshal(w.Body.Bytes(), &items) != nil || len(items.Items) != 2 || items.Items[0].Key != imageTestKey2 || items.Items[0].Found || items.Items[0].Receipt != nil ||
		items.Items[1].Key != imageTestKey || !items.Items[1].Found || items.Items[1].Receipt == nil {
		t.Fatalf("query did not preserve both absent entry and input ordering: %s", w.Body.String())
	}
	if err := s.store.Close(); err != nil {
		t.Fatal(err)
	}
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL+"/query", imageTestQuery(imageTestKey)), 503)
}

func TestImageBatchLoginSupplier(t *testing.T) {
	_, h, logins := newBatchLoginFixture(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("supplier metadata must only use local storage")
	}))
	withSupplier := func(body, value string) string {
		return strings.TrimSuffix(body, "}") + `,"supplier":` + value + "}"
	}
	for _, invalid := range []string{`null`, `123`, fmt.Sprintf("%q", strings.Repeat("供", 65)), `"样例\t供应商"`} {
		checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, withSupplier(imageTestBody, invalid)), 400)
	}
	request := withSupplier(imageTestBody, `"  样例供应商  "`)
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, request), 202)
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, withSupplier(imageTestBody, `"样例供应商"`)), 200)
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, imageTestBody), 409)
	second := strings.Replace(imageTestBody, imageTestKey, imageTestKey2, 1)
	checkBatchResponse(t, h.call(http.MethodPost, imageBatchURL, withSupplier(second, `"另一供应商"`)), 200)
	firstReceipt := batchQueryReceipt(t, h, imageTestKey)
	secondReceipt := batchQueryReceipt(t, h, imageTestKey2)
	if firstReceipt.Supplier != "样例供应商" || secondReceipt.Supplier != "另一供应商" ||
		firstReceipt.OperationID != secondReceipt.OperationID || logins.Load() != 0 {
		t.Fatalf("supplier labels should be stored per receipt: first=%q second=%q", firstReceipt.Supplier, secondReceipt.Supplier)
	}
}

func TestImageDirectValidationOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name string
		qty  *int
	}{
		{"positive", new(int)}, {"zero", new(int)}, {"unknown", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "positive" {
				*tc.qty = 4
			}
			var receipt store.ImageLoginReceipt
			target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var snapshot *store.ImageRemoteAccount
				if r.Method == http.MethodPut {
					cmd := decodeBatchTargetCommand(t, r)
					checked, user, workspace, plan := time.Now().UTC(), "fixture-user", "fixture-workspace", "free"
					snapshot = &store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: receipt.AccountID, OperationID: cmd.OperationID,
						AcceptedRevision: cmd.Revision, ActiveRevision: cmd.Revision, CredentialRevision: 1, State: "ready", DesiredState: "active",
						WebUserID: &user, WorkspaceID: &workspace, PlanType: &plan, QuotaRemaining: tc.qty, CheckedAt: &checked}
					switch tc.name {
					case "zero":
						snapshot.State = "quota_wait"
					case "unknown":
						snapshot.State, snapshot.ActiveRevision, snapshot.CredentialRevision = "review_required", 0, 0
						snapshot.Observation = &store.ImageObservation{ID: "fixture-unknown", Kind: "review", Stage: "validation", Code: "quota_unknown", ManagedRevision: receipt.ManagedRevision, CheckedAt: checked}
					}
				}
				_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: snapshot})
			})
			s, h, _ := newBatchLoginFixture(t, target)
			receipt = batchAdmit(t, h)
			s.executeLogin(claimBatchWork(t, s, "login"))
			s.executeControl(claimBatchWork(t, s, "control"))
			got := batchQueryReceipt(t, h, imageTestKey)
			if tc.qty == nil {
				if got.QuotaRemaining != nil || got.OperationOutcome != "validation_failed" {
					t.Fatalf("unknown quota was treated as installed: %+v", got)
				}
			} else if got.QuotaRemaining == nil || *got.QuotaRemaining != *tc.qty || got.OperationOutcome != "installed" {
				t.Fatalf("verified quota was not preserved: %+v", got)
			}
		})
	}
}

func TestImageDirectPendingQuotaDuringControlAndPagedSync(t *testing.T) {
	for _, usePoint := range []bool{false, true} {
		name := "put"
		if usePoint {
			name = "point"
		}
		t.Run(name, func(t *testing.T) {
			var candidate atomic.Pointer[store.ImageRemoteAccount]
			var installed atomic.Pointer[store.ImageRemoteAccount]
			var wantPagination atomic.Bool
			var pageTwo atomic.Int32
			var puts atomic.Int32
			var failLastPage atomic.Bool
			var candidateID atomic.Int64
			makeCandidate := func(operation string, revision int64) *store.ImageRemoteAccount {
				user, workspace, plan := "fixture-user", "fixture-workspace", "free"
				recheck := time.Now().UTC().Add(time.Minute)
				rowRevision, usageRevision := int64(1), int64(0)
				return &store.ImageRemoteAccount{RowRevision: &rowRevision,
					ImageUsageSnapshot: store.ImageUsageSnapshot{UsageRevision: &usageRevision}, SourceInstance: "auth-test", AccountID: candidateID.Load(), OperationID: operation,
					AcceptedRevision: revision, ActiveRevision: revision, CredentialRevision: 1, State: "quota_wait", DesiredState: "active",
					WebUserID: &user, WorkspaceID: &workspace, PlanType: &plan, DispatchBlockReason: "quota_unknown", QuotaRecheckNotBefore: &recheck}
			}
			respond := func(w http.ResponseWriter, fields map[string]any) {
				fields["target_instance"] = "image-test"
				fields["inventory_revision"] = imageSyncTestEpoch + ":1"
				fields["snapshot_revision"] = "content"
				fields["as_of"] = time.Now().UTC()
				_ = json.NewEncoder(w).Encode(fields)
			}
			target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut {
					puts.Add(1)
					cmd := decodeBatchTargetCommand(t, r)
					candidate.Store(makeCandidate(cmd.OperationID, cmd.Revision))
				}
				if r.Method == http.MethodPut || r.URL.Query().Has("account_id") {
					respond(w, map[string]any{"row": candidate.Load()})
					return
				}
				if r.URL.Query().Get("limit") != "25" || !wantPagination.Load() {
					t.Error("unexpected page request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				cursor := r.URL.Query().Get("after_account_id")
				if cursor == "0" {
					row := candidate.Load()
					respond(w, map[string]any{"rows": []*store.ImageRemoteAccount{row}, "next_after_account_id": row.AccountID})
					return
				}
				if cursor == fmt.Sprint(candidateID.Load()) {
					pageTwo.Add(1)
					row := installed.Load()
					var next *int64
					if failLastPage.Load() {
						next = &row.AccountID
					}
					respond(w, map[string]any{"rows": []*store.ImageRemoteAccount{row}, "next_after_account_id": next})
					return
				}
				if !failLastPage.Load() {
					t.Error("unexpected request after final page")
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			})
			s, h, _ := newBatchLoginFixture(t, target)
			establishImageSyncTestEpoch(t, s)
			candidateID.Store(batchAdmit(t, h).AccountID)
			s.executeLogin(claimBatchWork(t, s, "login"))
			control := claimBatchWork(t, s, "control")
			if usePoint {
				if err := s.store.MarkImageTaskSent(s.ctx, control); err != nil {
					t.Fatal(err)
				}
				control.Sent = true
				candidate.Store(makeCandidate(control.OperationID, control.ManagedRevision))
			}
			s.executeControl(control)
			if usePoint && puts.Load() != 0 || !usePoint && puts.Load() != 1 {
				t.Fatalf("PUT requests = %d in %s case", puts.Load(), name)
			}
			checkPending := func() {
				t.Helper()
				got := batchQueryReceipt(t, h, imageTestKey)
				if got.TaskState != "retry_wait" || got.OperationOutcome != "unknown" || got.QuotaRemaining != nil || got.NextRetryAt == nil ||
					time.Until(*got.NextRetryAt) > 10*time.Second {
					t.Fatalf("pending verification = %+v", got)
				}
			}
			checkPending()

			bound, _, err := s.store.SubmitImageLoginRequest(s.ctx, store.ImageLoginRequest{
				RequestKey: imageTestKey2, Email: "second@example.test", Password: "fixture-password",
			})
			if err != nil || bound.AccountID <= candidateID.Load() {
				t.Fatalf("second account = %+v, err = %v", bound, err)
			}
			login := claimBatchWork(t, s, "login")
			if err := s.store.SaveImageLoginResult(s.ctx, login, store.ImageCredentials{
				AccessToken: "fixture-second-access", RefreshToken: "fixture-second-refresh", ExpectedEmail: "second@example.test",
			}); err != nil {
				t.Fatal(err)
			}
			second := claimBatchWork(t, s, "control")
			if err := s.store.MarkImageTaskSent(s.ctx, second); err != nil {
				t.Fatal(err)
			}
			secondReceipt := *makeCandidate(second.OperationID, second.ManagedRevision)
			quota, checked := 7, time.Now().UTC()
			secondReceipt.AccountID = second.AccountID
			secondReceipt.State, secondReceipt.QuotaRemaining = "ready", &quota
			secondReceipt.DispatchBlockReason, secondReceipt.QuotaCheckedAt, secondReceipt.QuotaRecheckNotBefore = "", nil, nil
			installed.Store(&secondReceipt)
			checkQuota := func(ready int, quota int64, state string) {
				t.Helper()
				list, err := s.store.ListImageSupplyAccounts(s.ctx, store.ImageSupplyFilter{Q: "second@example.test", Sort: "quota_desc"})
				if err != nil || list.Overview == nil || list.Overview.Ready != ready || list.Overview.QuotaRemaining != quota ||
					list.Overview.Bindings != 2 || len(list.Rows) != 1 || list.Rows[0].ImageSupply == nil ||
					list.Rows[0].ImageSupply.State != state {
					t.Fatalf("filtered supply = %+v, overview = %+v, err = %v", list, list.Overview, err)
				}
				balance := list.Rows[0].ImageSupply.QuotaRemaining
				if ready == 0 && balance != nil || ready == 1 && (balance == nil || int64(*balance) != quota) {
					t.Fatalf("filtered balance=%v, overview quota=%d", balance, quota)
				}
			}
			wantPagination.Store(true)
			s.reconcile()
			settings, err := s.store.ImageSupplySettings(s.ctx)
			if err != nil || settings.LastReconciledAt == nil || pageTwo.Load() != 1 {
				t.Fatalf("complete paged sync = %+v, second pages = %d, err = %v", settings, pageTwo.Load(), err)
			}
			checkQuota(1, 7, "ready")
			checkPending()

			blocked := secondReceipt
			blockedRevision, blockedUsage := int64(2), int64(1)
			blocked.RowRevision, blocked.UsageRevision = &blockedRevision, &blockedUsage
			blocked.State, blocked.QuotaRemaining = "quota_wait", nil
			blocked.DispatchBlockReason, blocked.QuotaCheckedAt = "quota_unknown", &checked
			installed.Store(&blocked)
			failLastPage.Store(true)
			s.reconcile()
			after, err := s.store.ImageSupplySettings(s.ctx)
			if err != nil || after.LastReconciledAt == nil || !after.LastReconciledAt.Equal(*settings.LastReconciledAt) || pageTwo.Load() != 2 {
				t.Fatalf("partial paged sync = %+v, second pages = %d, err = %v", after, pageTwo.Load(), err)
			}
			checkQuota(0, 0, "quota_wait")
			checkPending()

			failLastPage.Store(false)
			restoredRevision, restoredUsage := int64(3), int64(2)
			secondReceipt.RowRevision, secondReceipt.UsageRevision = &restoredRevision, &restoredUsage
			installed.Store(&secondReceipt)
			s.reconcile()
			after, err = s.store.ImageSupplySettings(s.ctx)
			if err != nil || after.LastReconciledAt == nil || !after.LastReconciledAt.After(*settings.LastReconciledAt) || pageTwo.Load() != 3 {
				t.Fatalf("recovered paged sync = %+v, second pages = %d, err = %v", after, pageTwo.Load(), err)
			}
			checkQuota(1, 7, "ready")
			checkPending()
		})
	}
}

func TestImageDirectSupersededUnknownWrite(t *testing.T) {
	var remote atomic.Pointer[store.ImageRemoteAccount]
	started, resume := make(chan struct{}), make(chan struct{})
	var resumeOnce sync.Once
	resumeWrite := func() { resumeOnce.Do(func() { close(resume) }) }
	var oldRejected atomic.Bool
	var accountID int64
	target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: remote.Load()})
			return
		}
		cmd := decodeBatchTargetCommand(t, r)
		if cmd.Desired == "active" {
			close(started)
			select {
			case <-resume:
			case <-r.Context().Done():
				return
			}
		}
		if row := remote.Load(); row != nil && row.AcceptedRevision > cmd.Revision {
			oldRejected.Store(true)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"stale_revision"}`))
			return
		}
		row := &store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: accountID,
			OperationID: cmd.OperationID, AcceptedRevision: cmd.Revision, ActiveRevision: cmd.Revision,
			DesiredState: cmd.Desired, State: cmd.Desired}
		remote.Store(row)
		_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: row})
	})
	s, h, _ := newBatchLoginFixture(t, target)
	t.Cleanup(resumeWrite)
	receipt := batchAdmit(t, h)
	accountID = receipt.AccountID
	s.executeLogin(claimBatchWork(t, s, "login"))
	old := claimBatchWork(t, s, "control")
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		s.executeControl(old)
	}()
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("old PUT did not reach its send checkpoint")
	}
	request := fmt.Sprintf(`{"request_key":"fixture-pause","account_id":%d,"action":"pause","expected_revision":%d,"expected_source_version":0}`, accountID, receipt.ControlRevision)
	checkBatchResponse(t, h.call(http.MethodPost, "/api/image-supply/actions", request), 202)
	if pending := batchQueryReceipt(t, h, imageTestKey); pending.TaskState != "superseded_pending" || pending.OperationOutcome != "unknown" {
		t.Fatalf("lost the uncertain operation: %+v", pending)
	}
	s.executeControl(claimBatchWork(t, s, "control"))
	resumeWrite()
	select {
	case <-returned:
	case <-time.After(4 * time.Second):
		t.Fatal("old PUT did not complete")
	}
	if !oldRejected.Load() || !s.reconcileSuperseded() {
		t.Fatal("replacement did not fence off the old PUT")
	}
	if got := batchQueryReceipt(t, h, imageTestKey); got.OperationOutcome != "superseded_unconfirmed" || got.Relation != "superseded" || got.BindingState == nil || *got.BindingState != "paused" {
		t.Fatalf("wrong historical/current split: %+v", got)
	} else if got.LoginProgress == nil || got.LoginProgress.Outcome != "succeeded" || got.LoginProgress.Retirement != nil {
		t.Fatalf("later control must not rewrite the original login outcome: %+v", got.LoginProgress)
	}
}

func TestImageDirectPauseDuringValidation(t *testing.T) {
	var current atomic.Pointer[store.ImageRemoteAccount]
	var accountID int64
	target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: current.Load()})
			return
		}
		cmd := decodeBatchTargetCommand(t, r)
		row := &store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: accountID, OperationID: cmd.OperationID,
			AcceptedRevision: cmd.Revision, DesiredState: cmd.Desired, State: "pending_validation"}
		if cmd.Desired != "active" {
			if len(cmd.Credentials) != 0 {
				t.Error("binding controls must not carry credentials")
			}
			row.ActiveRevision, row.State = cmd.Revision, cmd.Desired
		}
		current.Store(row)
		w.WriteHeader(202)
		_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: row})
	})
	s, h, _ := newBatchLoginFixture(t, target)
	admitted := batchAdmit(t, h)
	accountID = admitted.AccountID
	s.executeLogin(claimBatchWork(t, s, "login"))
	s.executeControl(claimBatchWork(t, s, "control"))
	pending := batchQueryReceipt(t, h, imageTestKey)
	if pending.OperationOutcome != "unknown" || pending.BindingState == nil || *pending.BindingState != "pending_validation" {
		t.Fatalf("missing pending validation checkpoint: %+v", pending)
	}
	for _, step := range []struct{ action, state string }{{"pause", "paused"}, {"remove", "removed"}} {
		request := fmt.Sprintf(`{"request_key":"fixture-%s","account_id":%d,"action":"%s","expected_revision":%d,"expected_source_version":0}`,
			step.action, accountID, step.action, pending.ControlRevision)
		checkBatchResponse(t, h.call(http.MethodPost, "/api/image-supply/actions", request), 202)
		task := claimBatchWork(t, s, "control")
		s.executeControl(task)
		op, err := s.store.GetImageOperationHistory(s.ctx, task.OperationID)
		if err != nil || op == nil || op.OperationOutcome != step.state {
			t.Fatalf("%s did not settle its own receipt: %+v %v", step.action, op, err)
		}
		pending = batchQueryReceipt(t, h, imageTestKey)
		if pending.Relation != "superseded" || pending.BindingState == nil || *pending.BindingState != step.state || pending.OperationOutcome == "installed" {
			t.Fatalf("%s changed the old installation result: %+v", step.action, pending)
		}
	}
}

func TestImageDirectReviewDoesNotCreateOrdinaryLogin(t *testing.T) {
	for _, state := range []string{"target_observation", "account_unavailable"} {
		t.Run(state, func(t *testing.T) {
			var accepted store.ImageLoginReceipt
			s, h, _ := newBatchLoginFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test"})
					return
				}
				cmd := decodeBatchTargetCommand(t, r)
				now := time.Now().UTC()
				row := &store.ImageRemoteAccount{SourceInstance: "auth-test", AccountID: accepted.AccountID, OperationID: cmd.OperationID,
					AcceptedRevision: cmd.Revision, DesiredState: "active", State: "review_required",
					Observation: &store.ImageObservation{ID: "fixture-plan-review", Kind: "plan_unconfirmed", Stage: "validation",
						Code: "plan_conflict", ManagedRevision: cmd.Revision, CheckedAt: now}}
				_ = json.NewEncoder(w).Encode(imageRemotePoint{Target: "image-test", Row: row})
			}))
			if _, err := s.store.SetImageSupplyEnabled(s.ctx, true, 0); err != nil {
				t.Fatal(err)
			}
			accepted = batchAdmit(t, h)
			task := claimBatchWork(t, s, "login")
			if state == "account_unavailable" {
				if err := s.store.MarkImageLoginStarted(s.ctx, task); err != nil {
					t.Fatal(err)
				}
				if err := s.store.SettleImageTask(s.ctx, task, "review_required", state, nil); err != nil {
					t.Fatal(err)
				}
			} else {
				s.executeLogin(task)
				s.executeControl(claimBatchWork(t, s, "control"))
			}
			// A successful background scan runs the fallback account-review sweep.
			now := time.Now().UTC()
			if err := s.store.SetImageSupplyStatus(s.ctx, "", &now); err != nil {
				t.Fatal(err)
			}
			if got := batchQueryReceipt(t, h, imageTestKey); got.TaskState != "review_required" || got.Relation != "current" ||
				got.RetryAllowed != (state == "target_observation") {
				t.Fatalf("direct result was silently remapped: %+v", got)
			}
			if work, err := s.store.ClaimImageTask(s.ctx, "control"); err != nil || work != nil {
				t.Fatalf("direct issue produced follow-up control work: %+v %v", work, err)
			}
			task.Phase = "review"
			if _, err := s.store.CreateImagePlanConfirmation(s.ctx, task); !errors.Is(err, store.ErrImageInvalid) {
				t.Fatalf("direct source entered the ordinary review lane: %v", err)
			}
			batches, err := s.store.ListActivePlanConfirmations(s.ctx)
			if err != nil || len(batches) != 0 {
				t.Fatalf("ordinary review was created: %+v %v", batches, err)
			}
		})
	}
}
