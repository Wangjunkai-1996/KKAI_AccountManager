package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func (s *sub2RecoveryService) activationBlockReason() string {
	switch {
	case s.activationBlocked.Load() || s.paused.Load():
		return "storage"
	case s.activationDenied.Load():
		return "permission"
	case !s.configured() || s.ctx == nil || s.ctx.Err() != nil:
		return "unconfigured"
	}
	return ""
}

func (s *sub2RecoveryService) handlePlusActivation(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, code, msg string) {
		respondJSONStatus(w, status, map[string]any{"success": false, "code": code, "message": msg})
	}
	bad := func() { fail(400, "invalid_request", "请检查操作、版本和账号范围。") }
	unavailable := func() { fail(503, "unavailable", "激活服务暂不可用。") }
	conflict := func() { fail(409, "revision_conflict", "配置已变更，请刷新后重新确认。") }
	if s.store == nil || s.sub2 == nil {
		unavailable()
		return
	}
	ctx, dest, now := r.Context(), s.sub2.destinationKey, s.activationTime()
	const root = "/api/plus-activation"
	if r.URL.Path == root {
		if r.Method != "GET" {
			fail(405, "method", "只允许查询")
			return
		}
		var ids []int64
		if r.URL.RawQuery != "" {
			var err error
			ids, err = parseRecentAccountCostIDs(r.URL.Query())
			if err != nil {
				bad()
				return
			}
		}
		result, err := s.store.PlusActivationSnapshot(ctx, dest, ids, now)
		if err != nil {
			unavailable()
			return
		}
		if s.sub2.vm2 != nil {
			items, _ := result["items"].([]map[string]any)
			for _, item := range items {
				id, _ := item["account_id"].(int64)
				if target, ok := s.sub2.vm2.Targets[id]; ok {
					item["vm2_slot"] = target.Slot
				}
			}
		}
		runtime := result["runtime"].(map[string]any)
		reason := s.activationBlockReason()
		runtime["running"] = reason == "" && result["settings"].(map[string]any)["enabled"] == true
		runtime["blocked_reason"] = nil
		if reason != "" {
			runtime["blocked_reason"] = reason
		}
		runtime["in_flight"] = s.activationInFlight.Load()
		respondJSON(w, result)
		return
	}
	if r.Method != "POST" {
		fail(405, "method", "仅允许 POST")
		return
	}
	if r.Header.Get("Origin") == "" {
		fail(403, "origin", "请求来源无效")
		return
	}
	if typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); typ != "application/json" {
		fail(415, "media_type", "需要 JSON")
		return
	}
	var input struct {
		Scope    string                   `json:"scope"`
		Action   string                   `json:"action"`
		Enabled  *bool                    `json:"enabled"`
		Revision *int64                   `json:"expected_revision"`
		Ack      bool                     `json:"acknowledge_usage"`
		Targets  []store.ActivationTarget `json:"targets"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(413, "too_large", "请求过大")
		} else {
			bad()
		}
		return
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(&struct{}{}) != io.EOF {
		bad()
		return
	}
	if input.Scope != store.PlusActivationScope(dest) {
		conflict()
		return
	}
	action := input.Action
	switch r.URL.Path {
	case root + "/settings":
		if input.Enabled == nil || action != "" || input.Targets != nil {
			bad()
			return
		}
		action = "stop"
		if *input.Enabled {
			action = "enable"
		}
	case root + "/accounts":
		if input.Enabled != nil || len(input.Targets) == 0 || len(input.Targets) > 100 {
			bad()
			return
		}
		switch action {
		case "include", "exclude", "allow_paused", "revoke_paused", "recheck":
		default:
			bad()
			return
		}
		seen := map[int64]bool{}
		for _, t := range input.Targets {
			if t.AccountID <= 0 || t.BindingVersion == "" || seen[t.AccountID] {
				bad()
				return
			}
			seen[t.AccountID] = true
		}
	default:
		http.NotFound(w, r)
		return
	}
	if (action == "enable" || action == "include" || action == "allow_paused") && !input.Ack {
		bad()
		return
	}
	var rev int64
	if action != "stop" {
		if input.Revision == nil || *input.Revision < 0 {
			bad()
			return
		}
		rev = *input.Revision
		if action != "exclude" && action != "revoke_paused" && s.activationBlockReason() != "" {
			unavailable()
			return
		}
	}
	s.activationMu.Lock()
	rev, changes, err := s.store.ChangePlusActivation(ctx, dest, action, rev, input.Targets, now)
	if err == nil && action == "stop" {
		s.activationDenied.Store(false)
	}
	s.activationMu.Unlock()
	if errors.Is(err, store.ErrActivationConflict) {
		conflict()
		return
	}
	if err != nil {
		unavailable()
		return
	}
	if action == "enable" || action == "include" || action == "allow_paused" || action == "recheck" {
		s.wakePlusActivation()
	}
	if input.Enabled != nil {
		respondJSON(w, map[string]any{"success": true, "revision": rev, "enabled": *input.Enabled})
		return
	}
	counts := map[string]int{}
	for _, item := range changes {
		counts[item.Result]++
	}
	respondJSON(w, map[string]any{"success": true, "revision": rev, "results": changes, "changed": counts["changed"], "unchanged": counts["unchanged"], "skipped": counts["skipped"]})
}
