package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type vmFixture struct {
	*activationFixture
	refresh, bind, imports atomic.Int64
}

func newVMTest(t *testing.T) *vmFixture {
	f := &vmFixture{activationFixture: newActivationFixture(t)}
	s := f.svc
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("Sub2 write %s", r.URL.Path)
			w.WriteHeader(403)
			return
		}
		switch r.URL.Path {
		case "/admin/accounts/101":
			active := f.mode.Load() == "dual"
			status := "inactive"
			if active {
				status = "active"
			}
			writeRecoveryEnvelope(w, map[string]any{"id": 101, "status": status, "schedulable": active})
		case "/admin/egress-routes/assignable":
			writeRecoveryEnvelope(w, map[string]any{"items": []any{map[string]any{"id": 8, "state": "active", "kind": "proxy", "eligible": true, "proxy_id": 88, "protocol": "http"}}})
		case "/admin/proxies/88":
			writeRecoveryEnvelope(w, map[string]any{"host": "proxy.test", "port": 8080, "status": "active", "protocol": "http"})
		default:
			t.Errorf("unexpected source path %s", r.URL.Path)
		}
	}))
	t.Cleanup(src.Close)
	s.sub2.baseURL = src.URL
	cfg := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf(`{"key":"fixture","host":"vm.test","address":"10.1.1.2:8443","enablefile":%q,"proxies":{"px-a":109,"px-b":88},"targets":{"1":{"source":101,"operation":"fixture-0","baseline":1,"slot":"vm-01"}}}`, cfg)), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := loadVM2(cfg)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(f.panel))
	t.Cleanup(server.Close)
	v.client = server.Client()
	v.root = server.URL + "/"
	s.sub2.vm2 = v
	s.checkLoginProxy = func(_ context.Context, u string) (login.ProxyCheckResult, error) {
		if u != "http://proxy.test:8080" {
			t.Errorf("unexpected exit")
		}
		return login.ProxyCheckResult{Reachable: true}, nil
	}
	return f
}

func (f *vmFixture) panel(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer fixture" {
		f.t.Error("auth")
	}
	mode := f.mode.Load().(string)
	now := f.now.Load()
	result := func(data any) { json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data}) }
	p := map[string]any{"id": "px-a", "label": "sub2-109", "scheme": "http", "enabled": true, "status": "ok", "last_probe_at": time.Now()}
	q := map[string]any{"id": "px-b", "label": "sub2-88", "scheme": "http", "host": "proxy.test", "port": 8080, "enabled": true, "status": "ok", "last_probe_at": time.Now(), "bind_limit_codex": 21}
	if mode == "dead" || mode == "transient" {
		p["status"] = "dead"
		p["consecutive_failures"] = 3
		if mode == "transient" {
			p["consecutive_failures"] = 1
		}
	}
	if strings.HasPrefix(mode, "hold") {
		p["status"] = "dead"
		p["enabled"] = false
		p["last_probe_at"] = time.Now().Add(-time.Hour)
	}
	if f.bind.Load() > 0 {
		p = q
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /vms", "GET /vms/vm-01":
		x := map[string]any{"id": "vm-01", "name": "SUB2-101", "org_uuid": "fixture-0", "email": "fixture-0@example.test", "status": "running", "platform": "openai", "family": "codex", "plan_type": "plus", "credential_mode": "oauth", "proxy_id": p["id"], "proxy": p, "schedulable": true, "proxy_configured": true, "has_token": true, "has_refresh": true, "availability": map[string]any{"key": "ready", "accept": true, "usable": true}, "credential_lifecycle": map[string]any{"lifecycle_id": fmt.Sprint("grant", f.imports.Load())}}
		if strings.HasPrefix(mode, "hold") && f.bind.Load() == 0 {
			tag := "px-a"
			if mode == "hold-other" {
				tag = "px-z"
			}
			x["schedulable"] = false
			x["schedule_manual"] = mode == "hold-manual"
			x["schedule_off"] = mode == "hold-off"
			x["schedule_disabled_reason"] = "proxy_cooldown"
			x["schedule_hold"] = map[string]any{"reason": "proxy_cooldown", "detail": map[string]any{"tag": tag}}
		}
		switch mode {
		case "wrong":
			x["org_uuid"] = "foreign"
		case "pause":
			x["schedule_off"] = true
		case "quota":
			x["restricted"] = true
			x["cooldown_until"] = time.Now().Add(time.Hour).UnixMilli()
			x["availability"] = map[string]string{"key": "quota"}
		case "revoked":
			x["revoked_at"] = 1
		case "no_refresh":
			x["expires_at"] = 1
			x["has_refresh"] = false
			x["proxy"] = q
			x["proxy_id"] = "px-b"
		case "expired":
			if f.refresh.Load() == 0 {
				x["expires_at"] = 1
			} else {
				x["expires_at"] = time.Now().Add(time.Hour).UnixMilli()
			}
		}
		if r.URL.Path == "/vms" {
			result(map[string]any{"items": []any{x}})
		} else {
			result(map[string]any{"vm": x})
		}
	case "GET /proxies":
		result(map[string]any{"proxies": []any{p, q}})
	case "POST /proxies/px-b/bind":
		var m map[string]string
		json.NewDecoder(r.Body).Decode(&m)
		if m["vm_id"] != "vm-01" {
			f.t.Error("slot")
		}
		f.bind.Add(1)
		result(map[string]bool{"ok": true})
	case "POST /vms/vm-01/oauth/refresh":
		f.refresh.Add(1)
		result(map[string]bool{"ok": true})
	case "POST /vms/import":
		var m map[string]string
		json.NewDecoder(r.Body).Decode(&m)
		if m["vm_id"] != "vm-01" || !strings.Contains(m["auth_json"], "fresh-rt") {
			f.t.Error("wrong grant")
		}
		f.imports.Add(1)
		result(map[string]bool{"ok": true})
	case "POST /vms/vm-01/openai-quota/refresh":
		f.quotas.Add(1)
		reset := f.reset.Load()
		if reset == 0 {
			reset = now + 18000
		}
		window := func(minutes, until, used int64) any {
			return map[string]any{"window_minutes": minutes, "reset_at": time.Unix(until, 0), "reset_after_seconds": until - now, "used_percent": used}
		}
		result(map[string]any{"vm_id": "vm-01", "source": "openai-wham-usage", "plan_type": "plus", "fetched_at": time.Unix(now, 0), "windows": []any{window(300, reset, 0), window(10080, now+80000, f.week.Load())}})
	case "POST /vms/vm-01/test-chat":
		f.probes.Add(1)
		f.reset.Store(now + 18000)
		result(map[string]bool{"ok": true})
	default:
		f.t.Errorf("unexpected destination %s", r.URL.Path)
		w.WriteHeader(404)
	}
}

func TestVM2Activation(t *testing.T) {
	f := newVMTest(t)
	f.enable()
	f.tick(0)
	if f.probes.Load() != 0 || f.quotas.Load() != 1 {
		t.Fatalf("first observation %v", f.read())
	}
	f.tick(65)
	f.tick(90)
	if f.probes.Load() != 1 || f.read().Items[0].Outcome != "confirmed" {
		t.Fatalf("activation %v", f.read())
	}
}
func TestVM2Guard(t *testing.T) {
	for _, mode := range []string{"quota", "wrong", "pause", "dual", "dead", "revoked", "weekly"} {
		t.Run(mode, func(t *testing.T) {
			f := newVMTest(t)
			f.mode.Store(mode)
			f.enable()
			if mode == "weekly" {
				f.week.Store(95)
			}
			f.tick(0)
			f.tick(90)
			if f.probes.Load() != 0 || mode != "weekly" && f.quotas.Load() != 0 || f.svc.activationDenied.Load() {
				t.Fatal("guard")
			}
		})
	}
}
func TestVM2Inspection(t *testing.T) {
	for _, mode := range []string{"expired", "hold", "hold-manual", "hold-off", "hold-other", "dead", "transient", "wrong", "pause", "quota", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			f := newVMTest(t)
			f.mode.Store(mode)
			s := f.svc
			ctx := context.Background()
			s.autoRecovery.Store(true)
			retries := map[int64]time.Time{}
			s.scanVM2(ctx, retries)
			if f.refresh.Load()+f.bind.Load() != 0 {
				t.Fatal("observe mutated")
			}
			if err := s.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
				t.Fatal(err)
			}
			s.scanVM2(ctx, retries)
			s.scanVM2(ctx, retries)
			snap := s.sub2.vm2.snapshot()
			if (f.refresh.Load() == 1) != (mode == "expired") || (f.bind.Load() == 1) != (mode == "dead" || mode == "hold") || f.refresh.Load()+f.bind.Load() > 1 {
				t.Fatalf("refresh=%d bind=%d state=%v", f.refresh.Load(), f.bind.Load(), snap[f.id])
			}
			if (mode == "expired" || mode == "dead" || mode == "hold") && snap[f.id].VM2State != "ready" {
				t.Fatal("missing readback")
			}
			raw, _ := json.Marshal(snap)
			if strings.Contains(string(raw), "fixture") || strings.Contains(string(raw), "proxy.test") {
				t.Fatal("leak")
			}
			if _, _, err := s.enqueue(ctx, f.id); err != errVM2 {
				t.Fatal("old task allowed")
			}
		})
	}
}

func TestVM2BoundDelivery(t *testing.T) {
	f := newVMTest(t)
	s := f.svc
	ctx := context.Background()
	attempt, err := s.store.StartAttempt(ctx, "fixture-0@example.test")
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.store.FinishAttemptAndQueueDelivery(ctx, attempt.ID, &store.Result{AccessToken: "fresh-at", RefreshToken: "fresh-rt", ChatGPTAccountID: "fixture-0", PlanType: "plus", ExpiresAt: 2100000000}, "fixture", store.DeliveryOptions{Priority: 1, Concurrency: 3, Merchant: "test", Deadline: "2026-12-31"})
	attempt.Release()
	if err != nil {
		t.Fatal(err)
	}
	worker := newAccountDeliveryService(s.store, s.sub2, s)
	defer worker.Stop()
	worker.process(ctx, d)
	worker.process(ctx, d)
	got, err := s.store.GetAccountDelivery(ctx, d.ID)
	if err != nil || got.State != "completed" || f.imports.Load() != 1 {
		t.Fatalf("state=%s msg=%s count=%d err=%v", got.State, got.LastError, f.imports.Load(), err)
	}
}

func TestVM2ExpiredNoRefresh(t *testing.T) {
	f := newVMTest(t)
	f.mode.Store("no_refresh")
	s := f.svc
	ctx := context.Background()
	oldDB, oldImporter := loginHistory, sub2Importer
	loginHistory, sub2Importer = s.store, s.sub2
	defer func() { loginHistory, sub2Importer = oldDB, oldImporter }()
	s.autoRecovery.Store(true)
	if err := s.store.SetInspectionScope(ctx, "fixture", store.InspectionScope{Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	var count atomic.Int64
	s.loginWithProxies = func(c context.Context, email, p, otp, proxy, upstream string) (*login.LoginResult, error) {
		if !login.IsSingleAttempt(c) || proxy != "http://proxy.test:8080" || upstream != "" {
			t.Error("login policy")
		}
		count.Add(1)
		return &login.LoginResult{AccessToken: "fresh-at", RefreshToken: "fresh-rt", Email: email, ChatGPTAccountID: "fixture-0", PlanType: "plus", ExpiresAt: 2100000000}, nil
	}
	s.scanVM2(ctx, map[int64]time.Time{})
	s.wg.Wait()
	d, err := s.store.GetLatestAccountDelivery(ctx, f.id, "fixture")
	if err != nil || count.Load() != 1 || d.State != "queued" || d.OriginalRemoteID != 101 {
		t.Fatalf("login=%d receipt=%s err=%v", count.Load(), d.State, err)
	}
	s.scanVM2(ctx, map[int64]time.Time{})
	s.wg.Wait()
	if count.Load() != 1 {
		t.Fatal("duplicate renewal")
	}
}

func TestVM2DisabledAndUnknown(t *testing.T) {
	f := newVMTest(t)
	s := f.svc
	v := s.sub2.vm2
	if err := os.Remove(v.EnableFile); err != nil {
		t.Fatal(err)
	}
	if v.enabled() || v.managed(999) || v.call(context.Background(), "vms/import", struct{}{}, nil) == nil {
		t.Fatal("unarmed writes allowed")
	}
	f.enable()
	f.tick(0)
	if f.quotas.Load() != 0 || f.probes.Load() != 0 {
		t.Fatal("unarmed activation")
	}
	if v.snapshot()[1].VM2State != "unknown" {
		t.Fatal("expected unknown")
	}
}
