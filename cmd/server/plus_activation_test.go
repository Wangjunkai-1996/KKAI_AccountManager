package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const activationPath = "/api/plus-activation"

type activationFixture struct {
	t                                         *testing.T
	svc                                       *sub2RecoveryService
	id                                        int64
	now, reset, week, probes, quotas, details atomic.Int64
	mode                                      atomic.Value
	inventory                                 chan struct{}
	beforeProbe                               func()
	beforeQuota                               func()
}

func newActivationFixture(t *testing.T) *activationFixture {
	t.Helper()
	t.Setenv("AUTH_PLUS_ACTIVATION_MISSING_RESET_DISABLED", "false")
	history, ids := accountCheckFixture(t, 1)
	f := &activationFixture{t: t, id: ids[0]}
	f.mode.Store("")
	f.now.Store(time.Now().Unix() + 10)
	f.week.Store(16)
	remote := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(remote.Close)
	f.svc = &sub2RecoveryService{store: history, sub2: &sub2ImportService{store: history, baseURL: remote.URL, adminAPIKey: "fixture-key", destinationKey: "fixture", client: remote.Client()}}
	f.start()
	t.Cleanup(func() { f.svc.Stop() })
	return f
}

func (f *activationFixture) start() {
	// keep the database and upstream but discard the scheduler's in-memory state
	s := newSub2RecoveryService(f.svc.store, nil, f.svc.sub2)
	s.autoRecovery.Store(false)
	s.activationNow = func() time.Time { return time.Unix(f.now.Load(), 0).UTC() }
	f.svc = s
}

func (f *activationFixture) serve(w http.ResponseWriter, r *http.Request) {
	id := 100 + f.id
	path := "/admin/accounts/" + strconv.FormatInt(id, 10)
	now := f.now.Load()
	mode := f.mode.Load().(string)
	if r.Header.Get("x-api-key") != "fixture-key" {
		f.t.Error("missing Sub2 authentication")
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.Method + " " + r.URL.Path {
	case "GET /admin/accounts":
		if f.inventory == nil {
			f.t.Error("unexpected inventory request")
			return
		}
		close(f.inventory)
		<-r.Context().Done()
	case "GET " + path:
		f.details.Add(1)
		cred := map[string]any{"email": "fixture-0@example.test", "chatgpt_account_id": "fixture-0", "plan_type": "plus", "expires_at": now + 3600}
		extra := map[string]any{"kkai_auth_import": map[string]any{"source_account_id": f.id, "operation_id": "fixture-0"}, "auto_reset_credit_enabled": false}
		d := map[string]any{
			"id": id, "type": "oauth", "platform": "openai", "status": "active", "error_message": "", "schedulable": mode != "paused",
			"parent_account_id": nil, "quota_dimension": "global", "expires_at": nil, "auto_pause_on_expired": true,
			"rate_limit_reset_at": nil, "temp_unschedulable_until": nil, "overload_until": nil,
			"credentials": cred, "credentials_status": map[string]any{"has_access_token": true, "has_refresh_token": true},
			"extra": extra, "egress_mode": "legacy", "proxy_id": 1, "proxy": map[string]any{"id": 1, "status": "active"},
		}
		switch mode {
		case "missing_credentials":
			delete(d, "credentials_status")
		case "synthetic":
			extra["synthetic_ui_test"] = true
		case "credit_enabled":
			extra["auto_reset_credit_enabled"] = true
		case "credit_unknown":
			delete(extra, "auto_reset_credit_enabled")
		case "wrong_workspace":
			cred["chatgpt_account_id"] = "different"
		case "mapped":
			cred["model_mapping"] = map[string]any{"gpt-6-luna": "other"}
		case "disabled":
			d["status"] = "disabled"
		case "shadow":
			d["parent_account_id"] = 77
		case "limited":
			d["rate_limit_reset_at"] = time.Unix(now+300, 0).UTC().Format(time.RFC3339)
		case "missing_proxy":
			delete(d, "proxy_id")
			delete(d, "proxy")
		case "new_proxy":
			d["proxy_id"] = 2
			d["proxy"] = map[string]any{"id": 2, "status": "active"}
		}
		writeRecoveryEnvelope(w, d)
	case "GET /admin/openai/accounts/" + strconv.FormatInt(id, 10) + "/quota":
		f.quotas.Add(1)
		if f.beforeQuota != nil {
			f.beforeQuota()
		}
		if mode == "quota429" {
			w.WriteHeader(429)
			return
		}
		if mode == "quota401" || mode == "quota403" || mode == "mismatch" {
			status := http.StatusUnauthorized
			if mode == "quota403" {
				status = http.StatusForbidden
			}
			w.WriteHeader(status)
			if mode == "mismatch" {
				status = 403
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "reason": "OPENAI_QUOTA_UPSTREAM_ERROR"})
			return
		}
		if mode == "permission" {
			writeRecoveryError(w, 403, "denied", "private-error")
			return
		}
		reset := f.reset.Load()
		if reset <= now {
			reset = now + 18000
		}
		five := map[string]any{"limit_window_seconds": 18000, "reset_after_seconds": reset - now, "reset_at": reset, "used_percent": 0}
		week := map[string]any{"limit_window_seconds": 604800, "reset_after_seconds": 86400, "reset_at": now + 86400, "used_percent": f.week.Load()}
		plan := "plus"
		switch mode {
		case "swapped":
			five, week = week, five
		case "invalid":
			delete(five, "used_percent")
		case "clock_skew":
			five["reset_at"] = reset + 3600
		case "no_week":
			week = nil
		case "used":
			five["used_percent"] = 1
		case "team":
			plan = "team"
		}
		writeRecoveryEnvelope(w, map[string]any{"plan_type": plan, "fetched_at": now, "rate_limit": map[string]any{
			"allowed": true, "limit_reached": false, "primary_window": five, "secondary_window": week,
		}})
	case "POST " + path + "/probe":
		f.probes.Add(1)
		if f.beforeProbe != nil {
			f.beforeProbe()
		}
		var payload map[string]any
		if json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 1 || payload["model_id"] != "gpt-6-luna" {
			f.t.Errorf("unexpected activation payload: %v", payload)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if mode != "sliding" {
			f.reset.Store(now + 18000)
		}
		switch mode {
		case "dropped":
			io.WriteString(w, "data: [DONE]\n\n")
		case "error":
			io.WriteString(w, "data: {\"type\":\"error\",\"error\":\"private-error\"}\n\n")
		default:
			io.WriteString(w, "data: {\"type\":\"test_start\",\"model\":\"gpt-6-luna\"}\n\ndata: {\"type\":\"test_complete\",\"success\":true}\n\n")
		}
	default:
		f.t.Errorf("unexpected upstream call %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

type activationRead struct {
	Scope    string
	Settings struct {
		Enabled  bool
		Revision int64
		Model    string
	}
	Items []struct {
		Binding                        string `json:"binding_version"`
		Included                       bool
		AllowPaused                    bool `json:"allow_paused"`
		Phase, Outcome, Reason, Egress string
		ResetAt                        *time.Time `json:"reset_at"`
	}
}

func (f *activationFixture) request(path string, body any, want int) []byte {
	f.t.Helper()
	method, raw := "GET", ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		method, raw = "POST", string(b)
	}
	r := httptest.NewRequest(method, "https://auth.example.test"+activationPath+path, strings.NewReader(raw))
	r.Header.Set("Origin", "https://auth.example.test")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	corsMiddleware(f.svc.handlePlusActivation)(w, r)
	if w.Code != want {
		f.t.Fatalf("%s %s: want %d got %d: %s", method, path, want, w.Code, w.Body.String())
	}
	for _, secret := range []string{"private-error", "fixture-key", "fixture-at", "@example.test", "fixture-rt"} {
		if strings.Contains(w.Body.String(), secret) {
			f.t.Fatal("activation response leaked private values")
		}
	}
	return w.Body.Bytes()
}

func (f *activationFixture) read() activationRead {
	f.t.Helper()
	var v activationRead
	b := f.request(fmt.Sprintf("?account_ids=%d", f.id), nil, 200)
	if err := json.Unmarshal(b, &v); err != nil || v.Scope == "" || len(v.Items) != 1 || v.Items[0].Binding == "" {
		f.t.Fatalf("unexpected activation data: %s (%v)", b, err)
	}
	return v
}

func (f *activationFixture) action(action string) {
	f.t.Helper()
	v := f.read()
	b := f.request("/accounts", map[string]any{
		"scope": v.Scope, "action": action, "expected_revision": v.Settings.Revision,
		"acknowledge_usage": true, "targets": []map[string]any{{"account_id": f.id, "binding_version": v.Items[0].Binding}},
	}, 200)
	var result struct{ Changed int }
	if json.Unmarshal(b, &result) != nil || result.Changed != 1 {
		f.t.Fatalf("%s was not applied: %s", action, b)
	}
}

func (f *activationFixture) enable() {
	f.t.Helper()
	f.action("include")
	v := f.read()
	f.request("/settings", map[string]any{"scope": v.Scope, "enabled": true, "expected_revision": v.Settings.Revision, "acknowledge_usage": true}, 200)
}

func (f *activationFixture) tick(seconds int64) {
	f.now.Add(seconds)
	f.svc.processNextPlusActivation()
}

// A01: the admin reads and policy writes never issue model requests.
func TestPlusActivationAPI(t *testing.T) {
	f := newActivationFixture(t)
	v := f.read()
	if v.Settings.Enabled || v.Settings.Model != "gpt-6-luna" || v.Items[0].Included {
		t.Fatalf("unsafe defaults: %+v", v)
	}
	f.tick(0)
	settings := map[string]any{"enabled": true, "scope": v.Scope, "expected_revision": v.Settings.Revision}
	f.request("/settings", settings, 400)
	settings["acknowledge_usage"] = true
	settings["model"] = "override"
	f.request("/settings", settings, 400)
	delete(settings, "model")
	settings["scope"] = "unrelated"
	f.request("/settings", settings, 409)
	settings["scope"] = v.Scope
	f.request("?account_ids=0", nil, 400)
	target := map[string]any{"account_id": f.id, "binding_version": v.Items[0].Binding}
	body := map[string]any{"action": "include", "scope": v.Scope, "expected_revision": v.Settings.Revision, "acknowledge_usage": true}
	for _, n := range []int{0, 2, 101} {
		targets := make([]any, n)
		for i := range targets {
			targets[i] = target
			if n > 2 {
				targets[i] = map[string]any{"account_id": i + 1, "binding_version": "old"}
			}
		}
		body["targets"] = targets
		f.request("/accounts", body, 400)
	}
	body["targets"] = []any{map[string]any{"account_id": f.id, "binding_version": "replaced"}}
	f.request("/accounts", body, 200)
	if f.read().Items[0].Included {
		t.Fatal("invalid binding authorized")
	}
	f.action("include")
	f.request("/settings", settings, 409)
	f.tick(60)
	if f.details.Load()+f.quotas.Load()+f.probes.Load() != 0 {
		t.Fatal("disabled task performed upstream requests")
	}
	f.request("/settings", map[string]any{"scope": v.Scope, "enabled": false}, 200)
}

func TestPlusActivationAdminBoundary(t *testing.T) {
	f := newActivationFixture(t)
	a := testAdmin(t)
	handler := a.wrap(http.HandlerFunc(corsMiddleware(f.svc.handlePlusActivation)))
	token, err := a.ticket("session", time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		origin string
		auth   bool
		want   int
	}{
		{a.config.Origin, false, 401}, {"https://other.example.test", true, 403}, {"", true, 403},
	} {
		r := httptest.NewRequest("POST", a.config.Origin+activationPath+"/settings", strings.NewReader("{}"))
		r.Header.Set("Origin", tc.origin)
		r.Header.Set("Content-Type", "application/json")
		if tc.auth {
			r.AddCookie(&http.Cookie{Name: a.cookieName, Value: token})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("origin=%s auth=%t: got %d expected %d", tc.origin, tc.auth, w.Code, tc.want)
		}
	}
}

// A02, A04, A06, A08: no monitor, no auto recovery, no external page scan.
func TestPlusActivationRestartAndNextWindow(t *testing.T) {
	f := newActivationFixture(t)
	f.mode.Store("swapped")
	f.week.Store(94)
	f.enable()
	f.tick(0)
	if f.probes.Load() != 0 || f.quotas.Load() != 1 {
		t.Fatalf("single 0%% observation must wait: %+v", f.read())
	}
	f.tick(65)
	if f.probes.Load() != 1 {
		t.Fatalf("wanted 1 probe: %+v", f.read())
	}
	f.svc.Stop()
	f.start()
	f.tick(90)
	item := f.read().Items[0]
	if item.Phase != "waiting" || item.Outcome != "confirmed" || item.ResetAt == nil || item.ResetAt.Unix() != f.reset.Load() {
		t.Fatalf("0%% fixed reset not confirmed: %+v", item)
	}
	reads := f.quotas.Load()
	f.tick(60)
	if f.quotas.Load() != reads || f.probes.Load() != 1 {
		t.Fatal("not-yet-due target processed")
	}
	f.tick(18000)
	f.tick(65)
	if f.probes.Load() != 2 {
		t.Fatalf("new cycle not processed: %+v", f.read())
	}
}

// A05: the second sample is 0% but its reset time has stopped moving.
func TestPlusActivationNaturalWindow(t *testing.T) {
	f := newActivationFixture(t)
	f.enable()
	f.tick(0)
	f.reset.Store(f.now.Load() + 18000)
	f.tick(65)
	item := f.read().Items[0]
	if f.probes.Load() != 0 || item.Outcome != "already_active" || item.Phase != "waiting" {
		t.Fatalf("natural traffic not detected: %+v", item)
	}
}

// A07: even after a transport failure, let quota evidence settle the outcome.
func TestPlusActivationRestartAfterUnknown(t *testing.T) {
	for _, mode := range []string{"dropped", "error", "sliding"} {
		t.Run(mode, func(t *testing.T) {
			f := newActivationFixture(t)
			f.mode.Store(mode)
			f.enable()
			f.tick(0)
			f.tick(65)
			f.svc.Stop()
			f.start()
			for _, seconds := range []int64{80, 200, 620, 620} {
				f.tick(seconds)
			}
			item := f.read().Items[0]
			if mode == "sliding" {
				if item.Phase != "review" || item.Outcome == "confirmed" {
					t.Fatalf("sliding reset accepted: %+v", item)
				}
				f.action("recheck")
				f.tick(90)
			} else if item.Outcome != "uncertain_active" {
				t.Fatalf("unknown terminal result: %+v", item)
			}
			if f.probes.Load() != 1 {
				t.Fatalf("ambiguous probe replayed: %d", f.probes.Load())
			}
		})
	}
}

// A09, A10, A15: ineligible accounts and incomplete upstream evidence fail closed.
func TestPlusActivationGuards(t *testing.T) {
	for _, mode := range []string{"missing_credentials", "synthetic", "credit_enabled", "credit_unknown", "wrong_workspace", "mapped", "disabled", "shadow", "limited", "missing_proxy", "permission", "invalid", "clock_skew", "no_week", "team", "weekly", "busy", "paused"} {
		t.Run(mode, func(t *testing.T) {
			f := newActivationFixture(t)
			f.mode.Store(mode)
			if mode == "weekly" {
				f.week.Store(95)
			}
			f.enable()
			if mode == "paused" {
				f.action("revoke_paused")
			}
			if mode == "busy" {
				lease, err := f.svc.store.AcquireAccountRecovery(context.Background(), f.id)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
			}
			for _, sec := range []int64{0, 65, 300, 900} {
				f.tick(sec)
			}
			if f.probes.Load() != 0 {
				t.Fatalf("ineligible target sent probe: %+v", f.read())
			}
			if strings.HasPrefix(mode, "credit_") && f.quotas.Load() != 0 {
				t.Fatal("unsafe quota query can notify auto-reset")
			}
			if mode == "permission" && f.quotas.Load() == 0 {
				t.Fatal("permission branch not exercised")
			}
		})
	}
}

func TestPlusActivationPauseGrant(t *testing.T) {
	f := newActivationFixture(t)
	f.mode.Store("paused")
	f.enable()
	f.action("revoke_paused")
	f.tick(0)
	if f.quotas.Load() != 0 {
		t.Fatal("queried paused account before authorization")
	}
	f.action("allow_paused")
	f.tick(65)
	f.tick(65)
	if f.probes.Load() != 1 {
		t.Fatalf("authorized paused target not processed: %+v", f.read())
	}
	f.mode.Store("")
	f.tick(90)
	if !f.read().Items[0].AllowPaused {
		t.Fatal("default paused policy was lost after becoming schedulable")
	}
}

// A08, A11: race workers while the sole target is already sending.
func TestPlusActivationConcurrentDispatch(t *testing.T) {
	f := newActivationFixture(t)
	f.enable()
	f.tick(0)
	started, resume, done := make(chan struct{}, 2), make(chan struct{}), make(chan struct{})
	f.beforeProbe = func() {
		select {
		case started <- struct{}{}:
		default:
		}
		<-resume
	}
	f.now.Add(65)
	go func() { defer close(done); f.svc.processNextPlusActivation() }()
	select {
	case <-started:
	case <-done:
		close(resume)
		t.Fatalf("no active probe: %+v", f.read())
	case <-time.After(5 * time.Second):
		close(resume)
		t.Fatal("probe timeout")
	}
	var workers sync.WaitGroup
	for range 3 {
		workers.Add(1)
		go func() { defer workers.Done(); f.svc.processNextPlusActivation() }()
	}
	close(resume)
	workers.Wait()
	<-done
	if f.probes.Load() != 1 {
		t.Fatalf("racing dispatch count=%d", f.probes.Load())
	}
}

// A12: disabling must not wait on a quota HTTP read or authorize the stale task.
func TestPlusActivationStopDuringRead(t *testing.T) {
	f := newActivationFixture(t)
	f.enable()
	f.tick(0)
	scope := f.read().Scope
	started, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.beforeQuota = func() { once.Do(func() { close(started); <-resume }) }
	f.now.Add(65)
	go func() { defer close(done); f.svc.processNextPlusActivation() }()
	defer func() { close(resume); <-done }()
	select {
	case <-started:
	case <-done:
		t.Fatal("expected preflight quota query")
	case <-time.After(5 * time.Second):
		t.Fatal("quota query timeout")
	}
	f.request("/settings", map[string]any{"scope": scope, "enabled": false}, 200)
	if f.read().Settings.Enabled {
		t.Fatal("disable failed")
	}
}

// A13-15: only test routing evidence, never infer the IP of the real outbound connection.
func TestPlusActivationEgress(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct{ name, want string }{
		{"proxy", "configured"}, {"direct", "configured"}, {"missing", "unavailable"}, {"disabled", "unavailable"},
		{"same", "configured"}, {"different", "conflict"}, {"unknown", "conflict"}, {"stale", "conflict"}, {"multiple", "configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			one := map[string]any{"id": 10, "kind": "proxy", "eligible": true, "proxy_id": 1, "observed_ip": "192.0.2.1", "identity_status": "active", "verified_at": now}
			two := map[string]any{"id": 11, "kind": "proxy", "eligible": true, "proxy_id": 2, "observed_ip": "192.0.2.1", "identity_status": "active", "verified_at": now}
			d := map[string]any{"egress_mode": "pool", "egress_revision": float64(5), "proxy_id": float64(1), "proxy": map[string]any{"id": float64(1), "status": "active"},
				"egress_pool": map[string]any{"primary_route_id": 10, "route_ids": []int{10, 11}, "routes": []any{one, two}}}
			a, b := 0, 0
			switch tc.name {
			case "direct":
				d["proxy_id"] = nil
				delete(d, "proxy")
				one["kind"] = "direct"
				delete(one, "proxy_id")
			case "missing":
				delete(d, "proxy")
			case "disabled":
				one["eligible"] = false
			case "same":
				b = 1
			case "different":
				b = 1
				two["observed_ip"] = "192.0.2.2"
			case "unknown":
				b = 1
				delete(two, "observed_ip")
			case "stale":
				b = 1
				two["verified_at"] = now.Add(-time.Hour)
			case "multiple":
				a, b = 1, 1
				two["observed_ip"] = "192.0.2.2"
			}
			d["egress_summary"] = map[string]any{"bindings": []any{map[string]any{"route_id": 10, "current_concurrency": a}, map[string]any{"route_id": 11, "current_concurrency": b}}}
			e, reason := plusActivationEgress(d, now)
			if e != tc.want || (reason == "") != (tc.want == "configured") {
				t.Fatalf("egress=%s reason=%s", e, reason)
			}
		})
	}
}

func TestPlusActivationConcurrentMonitor(t *testing.T) {
	f := newActivationFixture(t)
	f.enable()
	f.tick(0)
	f.now.Add(65)
	// Discard the earlier configuration notification. Only the monitor can wake this worker.
	for len(f.svc.activationWake) > 0 {
		<-f.svc.activationWake
	}
	f.inventory = make(chan struct{})
	dispatched := make(chan struct{})
	f.beforeProbe = func() { close(dispatched) }
	f.svc.wg.Add(1 + plusActivationWorkers)
	for range plusActivationWorkers {
		go f.svc.plusActivationWorker()
	}
	go f.svc.monitor()
	for _, ch := range []chan struct{}{f.inventory, dispatched} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("activation waited for inventory")
		}
	}
	f.svc.Stop()
	if f.probes.Load() != 1 || f.svc.autoRecovery.Load() {
		t.Fatal("activation depends on recovery")
	}
}

func TestPlusActivationEvidence(t *testing.T) {
	baseline := activationSample{At: 1000, Remaining: 18000, Reset: 19000}
	for _, tc := range []struct {
		elapsed, shift int64
		want           string
	}{
		{19, 19, "unknown"}, {20, 20, "idle"}, {20, 17, "idle"}, {20, 16, "unknown"}, {20, 0, "running"}, {20, 3, "running"}, {20, 4, "unknown"}, {-1, -1, "unknown"}, {18000, 18000, "unknown"},
	} {
		n := activationSample{At: 1000 + tc.elapsed, Reset: 19000 + tc.shift, Remaining: 18000 + tc.shift - tc.elapsed}
		if got := n.classify(baseline); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
	}
}

func TestPlusActivationChangedExit(t *testing.T) {
	for _, after := range []bool{false, true} {
		f := newActivationFixture(t)
		f.enable()
		f.tick(0)
		change := func() { f.mode.Store("new_proxy") }
		if after {
			f.beforeProbe = change
		} else {
			f.beforeQuota = change
		}
		f.tick(65)
		if item := f.read().Items[0]; item.Egress != "changed" || (f.probes.Load() == 1) != after {
			t.Fatalf("after=%v %+v", after, item)
		}
	}
}

// The missing-field compatibility flag cannot override an explicit true.
func TestPlusActivationResetCapability(t *testing.T) {
	for _, mode := range []string{"credit_unknown", "credit_enabled"} {
		f := newActivationFixture(t)
		t.Setenv("AUTH_PLUS_ACTIVATION_MISSING_RESET_DISABLED", "true")
		f.mode.Store(mode)
		f.enable()
		f.tick(0)
		f.tick(65)
		if (f.probes.Load() == 1) != (mode == "credit_unknown") || mode == "credit_enabled" && f.quotas.Load() != 0 {
			t.Fatalf("%s: %d probes, %d quota reads", mode, f.probes.Load(), f.quotas.Load())
		}
	}
}

func TestPlusActivationLateWindow(t *testing.T) {
	f := newActivationFixture(t)
	f.mode.Store("sliding")
	f.enable()
	f.tick(0)
	f.tick(65)
	f.reset.Store(f.now.Load() + 20000 + 18000)
	f.tick(20000)
	f.tick(65)
	if item := f.read().Items[0]; item.Outcome != "uncertain_active" || f.probes.Load() != 1 {
		t.Fatalf("wrong attribution: %+v", item)
	}
}

func TestPlusActivationDefaultPaused(t *testing.T) {
	f := newActivationFixture(t)
	f.mode.Store("paused")
	syncDefaults := func() {
		if err := f.svc.store.SyncPlusActivation(t.Context(), f.svc.sub2.destinationKey, f.svc.activationTime()); err != nil {
			t.Fatal(err)
		}
	}
	syncDefaults()
	d := f.read()
	if !d.Settings.Enabled || !d.Items[0].AllowPaused || !d.Items[0].Included {
		t.Fatal(d)
	}
	f.tick(0)
	syncDefaults()
	f.tick(65)
	f.tick(90)
	if f.probes.Load() != 1 || f.read().Items[0].Outcome != "confirmed" {
		t.Fatal(f.read())
	}
	f.action("exclude")
	syncDefaults()
	f.tick(19000)
	if f.probes.Load() != 1 || f.read().Items[0].Included {
		t.Fatal("excluded account returned")
	}
}

func TestPlusActivationQuotaAuth(t *testing.T) {
	for _, mode := range []string{"quota401", "quota403", "permission", "mismatch"} {
		t.Run(mode, func(t *testing.T) {
			f := newActivationFixture(t)
			f.enable()
			f.tick(0)
			f.mode.Store(mode)
			f.tick(65)
			if f.probes.Load() != 0 {
				t.Fatal("sent despite quota rejection")
			}
			if mode == "permission" || mode == "mismatch" {
				if f.svc.activationBlockReason() != "permission" {
					t.Fatal("unverified denial must stop the pool")
				}
				return
			}
			if f.read().Items[0].Reason != "quota_auth" || !f.svc.activationAvailable() {
				t.Fatal("account rejection must only defer that account")
			}
			f.mode.Store("")
			f.tick(299)
			if f.quotas.Load() != 2 {
				t.Fatal("did not respect backoff")
			}
			f.tick(2)
			if f.probes.Load() != 0 || f.quotas.Load() != 3 {
				t.Fatal("expected a fresh first sample after recovery")
			}
			f.tick(65)
			if f.probes.Load() != 1 {
				t.Fatal("eligible account did not resume")
			}
		})
	}
}

func TestPlusActivationRecovery(t *testing.T) {
	for _, mode := range []string{"quota401", "quota403", "quota429", "mismatch", "permission", "paused", "limited", "wrong_workspace", "new_proxy", "stop", "disable", "post_send"} {
		t.Run(mode, func(t *testing.T) {
			f := newActivationFixture(t)
			f.enable()
			f.svc.autoRecovery.Store(true)
			f.mode.Store("quota401")
			switch mode {
			case "quota403", "quota429", "mismatch", "permission":
				f.mode.Store(mode)
			case "paused", "limited", "wrong_workspace", "new_proxy":
				f.beforeQuota = func() { f.mode.Store(mode) }
			case "stop":
				scope := f.read().Scope
				f.beforeQuota = func() { f.request("/settings", map[string]any{"scope": scope, "enabled": false}, 200) }
			case "disable":
				f.beforeQuota = func() { f.svc.autoRecovery.Store(false) }
			case "post_send":
				f.mode.Store("")
				f.tick(0)
				f.beforeProbe = func() { f.mode.Store("quota401") }
				f.now.Add(65)
			}
			f.tick(0)
			task, found, err := f.svc.store.GetActiveAccountRecoveryTaskForDestination(t.Context(), f.id, "fixture")
			if err != nil || found != (mode == "quota401") {
				t.Fatalf("queued=%v error=%v", found, err)
			}
			if mode == "post_send" {
				if f.probes.Load() != 1 || f.quotas.Load() != 3 {
					t.Fatal("missing post-dispatch observation")
				}
			} else if f.probes.Load() != 0 {
				t.Fatal("unexpected model request")
			}
			if found {
				if task.State != "queued" || task.Purpose != "recovery" || !task.OriginalSchedulable || task.CheckID != 0 || task.SourceCredentialAttemptID <= 0 || task.BindingSnapshot == nil || task.BindingSnapshot.RemoteOperation == nil || *task.BindingSnapshot.RemoteOperation != "fixture-0" {
					t.Fatal("invalid recovery handoff")
				}
				f.tick(310)
				if f.quotas.Load() != 1 || !f.svc.activationAvailable() {
					t.Fatal("active recovery failed to exclude further reads")
				}
			}
		})
	}
}
