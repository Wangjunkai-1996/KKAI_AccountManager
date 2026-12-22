package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// Old Sub2 ids remain immutable provenance, never vm2 routing addresses.
type vm2Target struct {
	Source    int64
	Slot      string
	Operation string
	Baseline  int64
}

type vm2Pool struct {
	Targets      map[int64]vm2Target
	Proxies      map[string]int64
	Key          string
	Host         string
	Address      string
	EnableFile   string
	root         string
	client       *http.Client
	mu           sync.RWMutex
	observations map[int64]sub2AccountStatus
	renewal      sync.Mutex
}

var errVM2 = errors.New("vm2 状态无法确认")
var vm2SlotID = regexp.MustCompile("^vm-[0-9]+$")
var vm2ProxyID = regexp.MustCompile("^px-[a-zA-Z0-9_-]+$")

func loadVM2(path string) (*vm2Pool, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errVM2
	}
	v := new(vm2Pool)
	if json.Unmarshal(data, v) != nil || len(v.Targets) == 0 || len(v.Proxies) == 0 || v.Key == "" || v.EnableFile == "" || strings.ContainsAny(v.Host, "/@?#: ") || v.Host == "" {
		return nil, errVM2
	}
	ip, port, err := net.SplitHostPort(v.Address)
	if err != nil || !net.ParseIP(ip).IsPrivate() || port == "" {
		return nil, errVM2
	}
	slots := map[string]bool{}
	sources := map[int64]bool{}
	for id, t := range v.Targets {
		if id <= 0 || t.Source <= 0 || t.Baseline <= 0 || t.Operation == "" || !vm2SlotID.MatchString(t.Slot) || slots[t.Slot] || sources[t.Source] {
			return nil, errVM2
		}
		slots[t.Slot], sources[t.Source] = true, true
	}
	for id, proxy := range v.Proxies {
		if proxy <= 0 || id == "px-local" || !vm2ProxyID.MatchString(id) {
			return nil, errVM2
		}
	}
	v.root = "https://" + v.Host + "/api/panel/"
	// Stay on the internal edge, including after DNS/proxy environment changes.
	v.client = &http.Client{Timeout: 40 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{IdleConnTimeout: 30 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", v.Address)
		}}}
	return v, nil
}

func (v *vm2Pool) managed(id int64) bool { return v != nil && v.Targets[id].Slot != "" }
func (v *vm2Pool) enabled() bool {
	if v == nil {
		return false
	}
	info, err := os.Stat(v.EnableFile)
	return err == nil && info.Mode().IsRegular()
}

// Never log the token, DTOs or upstream errors. A failed mutation is not retried by the HTTP client.
func (v *vm2Pool) call(ctx context.Context, path string, body, out any) error {
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		if !v.enabled() {
			return errVM2
		}
		data, err := json.Marshal(body)
		if err != nil {
			return errVM2
		}
		reader = bytes.NewReader(data)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, v.root+path, reader)
	if err != nil {
		return errVM2
	}
	req.Header.Set("Authorization", "Bearer "+v.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.client.Do(req)
	if err != nil {
		return errVM2
	}
	defer resp.Body.Close()
	var envelope struct {
		OK   bool
		Data json.RawMessage
	}
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&envelope) != nil || !envelope.OK || len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return errVM2
	}
	if out != nil && json.Unmarshal(envelope.Data, out) != nil {
		return errVM2
	}
	return nil
}

type vm2Proxy struct {
	ID, Label, Status, Scheme, Host string
	Port                            int
	Enabled                         bool
	Failures                        int       `json:"consecutive_failures"`
	At                              time.Time `json:"last_probe_at"`
	Bound                           int       `json:"bound_codex_count"`
	Limit                           int       `json:"bind_limit_codex"`
}

type vm2Slot struct {
	ID, Name, Email, Platform, Family, Status string
	Workspace                                 string `json:"org_uuid"`
	Mode                                      string `json:"credential_mode"`
	Plan                                      string `json:"plan_type"`
	ProxyID                                   string `json:"proxy_id"`
	Configured                                bool   `json:"proxy_configured"`
	Proxy                                     vm2Proxy
	Schedulable                               bool
	Off                                       bool   `json:"schedule_off"`
	Manual                                    bool   `json:"schedule_manual"`
	DisabledReason                            string `json:"schedule_disabled_reason"`
	Hold                                      struct {
		Reason string
		Detail struct{ Tag string }
	} `json:"schedule_hold"`
	Inflight   int
	HasToken   bool `json:"has_token"`
	HasRefresh bool `json:"has_refresh"`
	Lifecycle  struct {
		ID string `json:"lifecycle_id"`
	} `json:"credential_lifecycle"`
	Revoked      json.RawMessage `json:"revoked_at"`
	Expires      int64           `json:"expires_at"`
	Restricted   bool
	Cooldown     int64 `json:"cooldown_until"`
	Availability struct {
		Key, Reason, Window string
		Accept, Usable      bool
	}
	Health struct {
		Credential  struct{ Kind, Action string }
		Quarantined bool
		Path        struct{ Kind string }
	} `json:"health_verdict"`
	Five      *float64 `json:"utilization_5h"`
	Week      *float64 `json:"utilization_7d"`
	ResetFive string   `json:"reset_5h"`
	ResetWeek string   `json:"reset_7d"`
}

func (v *vm2Pool) proxyKnown(p vm2Proxy) bool {
	id := v.Proxies[p.ID]
	return id > 0 && p.Label == "sub2-"+strconv.FormatInt(id, 10) && p.Scheme == "http"
}

func (v *vm2Pool) matches(x vm2Slot, a store.Account, b store.Sub2Import) bool {
	t := v.Targets[a.ID]
	return t.Slot != "" && b.AccountID == a.ID && b.OperationID == t.Operation && b.State == "imported" && b.Sub2AccountID == t.Source &&
		a.Sub2EligibilityError() == nil && a.ChatGPTAccountID != "" && a.Email != "" && a.CredentialVersion >= t.Baseline &&
		x.ID == t.Slot && x.Name == "SUB2-"+strconv.FormatInt(t.Source, 10) && x.Platform == "openai" && x.Family == "codex" && x.Mode == "oauth" &&
		x.Workspace == a.ChatGPTAccountID && strings.EqualFold(x.Email, a.Email) && x.Proxy.ID == x.ProxyID && v.proxyKnown(x.Proxy)
}

func (s *sub2ImportService) vm2Detail(ctx context.Context, a store.Account, b store.Sub2Import) (vm2Slot, error) {
	v := s.vm2
	var d struct{ VM vm2Slot }
	if !v.managed(a.ID) || b.DestinationKey != s.destinationKey || v.call(ctx, "vms/"+v.Targets[a.ID].Slot, nil, &d) != nil || !v.matches(d.VM, a, b) {
		return vm2Slot{}, errVM2
	}
	return d.VM, nil
}

// Validate both ends again under the account lease before any mutation.
func (s *sub2ImportService) vm2Ready(ctx context.Context, a store.Account, b store.Sub2Import) (vm2Slot, error) {
	var source struct {
		ID          int64
		Status      string
		Schedulable *bool
	}
	if !s.vm2.enabled() || s.apiJSON(ctx, http.MethodGet, "/admin/accounts/"+strconv.FormatInt(b.Sub2AccountID, 10), nil, &source) != nil || source.ID != b.Sub2AccountID || source.Status != "inactive" || source.Schedulable == nil || *source.Schedulable {
		return vm2Slot{}, errVM2
	}
	return s.vm2Detail(ctx, a, b)
}

func (x vm2Slot) routed() bool  { return x.Configured && x.Proxy.Enabled && x.Proxy.Status == "ok" }
func (x vm2Slot) running() bool { return x.Status == "running" && x.Schedulable && !x.Off }
func (x vm2Slot) limited() bool {
	return x.Restricted || x.Cooldown > time.Now().UnixMilli() || x.Availability.Key == "quota" || x.Availability.Key == "rate_limited"
}
func (x vm2Slot) blocked() bool {
	k := x.Health.Credential.Kind
	return x.Availability.Reason == "oauth_revoked" || x.Health.Quarantined || k != "" && k != "valid" && k != "unknown" || len(x.Revoked) > 0 && string(x.Revoked) != "null" && string(x.Revoked) != "0"
}

// A disabled synchronized proxy sets a reversible hold, not an operator pause.
// Only accept a hold naming the current exit, never one left by another binding.
func (x vm2Slot) proxyHold() bool {
	return x.Status == "running" && !x.Schedulable && !x.Off && !x.Manual && x.DisabledReason == "proxy_cooldown" && x.Hold.Reason == "proxy_cooldown" && x.Hold.Detail.Tag == x.ProxyID && x.ProxyID != "" && !x.routed()
}

func (x vm2Slot) state() string {
	switch {
	case x.proxyHold() && !x.blocked():
		return "proxy"
	case !x.running():
		return "paused"
	case x.blocked():
		return "review"
	case !x.routed():
		return "proxy"
	case x.limited():
		return "limited"
	case !x.HasRefresh && x.Expires > 0 && x.Expires <= time.Now().UnixMilli() && (x.Availability.Reason == "" || x.Availability.Reason == "access_token_expired"):
		return "expired"
	case x.Availability.Reason == "credential_refresh_failed" || !x.HasToken || !x.HasRefresh || x.Expires > 0 && x.Expires <= time.Now().UnixMilli():
		return "credential"
	case !x.Availability.Accept || !x.Availability.Usable:
		return "unavailable"
	default:
		return "ready"
	}
}

func vm2Status(t vm2Target, x vm2Slot, state string) sub2AccountStatus {
	status := sub2AccountStatus{VM2Slot: t.Slot, VM2State: state, Sub2AccountID: t.Source, CheckedAt: time.Now(), Imported: true, Exists: true, Status: "active", Schedulable: &x.Schedulable, EffectiveSchedulable: new(bool)}
	if state == "unknown" || state == "mismatch" {
		status.Status = "unknown"
		status.Unknown = true
		status.Stale = true
		return status
	}
	*status.EffectiveSchedulable = state == "ready"
	if state == "limited" && x.Cooldown > 0 {
		status.RateLimitResetAt = time.UnixMilli(x.Cooldown)
	}
	window := func(used *float64, reset string) *sub2UsageWindow {
		if used == nil || *used < 0 || *used > 1 {
			return nil
		}
		percent := *used * 100
		return &sub2UsageWindow{UsedPercent: &percent, ResetAt: reset}
	}
	status.Quota = &sub2Quota{FiveHour: window(x.Five, x.ResetFive), SevenDay: window(x.Week, x.ResetWeek)}
	return status
}

func (v *vm2Pool) snapshot() map[int64]sub2AccountStatus {
	if v == nil {
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	result := make(map[int64]sub2AccountStatus, len(v.Targets))
	for id, t := range v.Targets {
		st, ok := v.observations[id]
		if !ok || time.Since(st.CheckedAt) > 3*time.Minute {
			st = vm2Status(t, vm2Slot{}, "unknown")
		}
		result[id] = st
	}
	return result
}

func (v *vm2Pool) mergeHistory(accounts []store.Account, statuses map[int64]sub2AccountStatus) {
	if v == nil || statuses == nil {
		return
	}
	snapshot := v.snapshot()
	for _, a := range accounts {
		if st, ok := snapshot[a.ID]; ok {
			statuses[a.ID] = st
		}
	}
}

// Only a fresh, explicitly bound AUTH delivery can replace a slot grant.
// Keep the old Sub2 row inactive and never replay its credential snapshot.
func (s *accountDeliveryService) deliverVM2(ctx context.Context, d store.AccountDelivery, a store.Account, b store.Sub2Import) {
	v := s.importer.vm2
	review := func(reason string) { s.update(d, "requires_action", reason, reason, nil, 0) }
	if d.CredentialVersion <= v.Targets[a.ID].Baseline || a.CredentialVersion != d.CredentialVersion || d.OriginalBindingID <= 0 || d.AllowCreate || d.ReconcileOnly || !d.MatchesOriginalBinding(b) || d.BoundApplyStarted {
		review("vm2 需要核对原绑定和新授权版本")
		return
	}
	if !s.update(d, "checking", "", "", nil, 0) {
		return
	}
	email, token, err := s.store.GetOAuthResultByID(ctx, a.ID)
	if err != nil || email != a.Email || token.ChatGPTAccountID != a.ChatGPTAccountID || token.PlanType != "plus" {
		review("vm2 新授权身份或套餐不匹配")
		return
	}
	x, err := s.importer.vm2Ready(ctx, a, b)
	if err != nil || a.Status != "active" || !x.running() || !x.routed() || x.Inflight != 0 || x.Health.Quarantined || x.Health.Credential.Kind == "banned" || x.Health.Credential.Kind == "suspected_ban" || x.Lifecycle.ID == "" {
		review("vm2 暂不满足更新授权的条件")
		return
	}
	blob, err := json.Marshal(map[string]any{"tokens": map[string]string{"access_token": token.AccessToken, "refresh_token": token.RefreshToken, "account_id": a.ChatGPTAccountID}, "last_refresh": time.Now().UTC()})
	if err != nil || s.store.StartVM2Delivery(ctx, d) != nil {
		review("vm2 交付意图无法确认")
		return
	}
	err = v.call(ctx, "vms/import", map[string]string{"vm_id": x.ID, "type": "codex", "mode": "json", "auth_json": string(blob)}, nil)
	after, readErr := s.importer.vm2Detail(ctx, a, b)
	if err != nil || readErr != nil || after.Lifecycle.ID == "" || after.Lifecycle.ID == x.Lifecycle.ID || !after.HasToken || !after.HasRefresh || after.ProxyID != x.ProxyID || !after.routed() || !after.running() || after.blocked() {
		review("vm2 导入结果待核对，已停止重复提交")
		return
	}
	s.update(d, "completed", "", "", nil, 0)
}
