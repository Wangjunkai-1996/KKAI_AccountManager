package main

import (
	"encoding/json"
	"net/netip"
	"time"
)

// Keep this projection limited to routing evidence. None of the addresses or
// proxy DTOs leave this function, including on failure.
type activationRoute struct {
	ID             int64      `json:"id"`
	Kind           string     `json:"kind"`
	ProxyID        *int64     `json:"proxy_id"`
	Eligible       bool       `json:"eligible"`
	State          string     `json:"state"`
	IdentityStatus string     `json:"identity_status"`
	ObservedIP     string     `json:"observed_ip"`
	PublicIP       string     `json:"public_ip"`
	VerifiedAt     *time.Time `json:"verified_at"`
	ExpiresAt      *time.Time `json:"expires_at"`
}

func (r activationRoute) valid(now time.Time) bool {
	return r.ID > 0 && r.Eligible && (r.State == "" || r.State == "active") &&
		(r.ExpiresAt == nil || now.Before(*r.ExpiresAt)) &&
		(r.IdentityStatus == "" || r.IdentityStatus == "active")
}

func (r activationRoute) observed(now time.Time) netip.Addr {
	if !r.valid(now) || r.IdentityStatus != "active" || r.VerifiedAt == nil || r.VerifiedAt.After(now) || now.Sub(*r.VerifiedAt) > 5*time.Minute {
		return netip.Addr{}
	}
	ip, err := netip.ParseAddr(r.ObservedIP)
	if err != nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return netip.Addr{}
	}
	return ip.Unmap()
}

func plusActivationEgress(detail map[string]any, now time.Time) (string, string) {
	const unavailable = "egress_unavailable"
	proxyID, present := detail["proxy_id"]
	if !present {
		return "unavailable", unavailable
	}
	id, hasID := sub2AccountID(proxyID)
	if proxyID != nil {
		// /probe constructs its proxy URL only when both ProxyID and Proxy exist.
		// A dangling ID alone could inadvertently route the probe directly.
		p, _ := detail["proxy"].(map[string]any)
		loaded, ok := sub2AccountID(p["id"])
		if !hasID || !ok || loaded != id || p["status"] != "active" {
			return "unavailable", unavailable
		}
		if p["expires_at"] != nil {
			until, err := schedulingTime(p, "expires_at")
			if err != nil || until == nil || !now.Before(*until) {
				return "unavailable", unavailable
			}
		}
	} else if detail["proxy"] != nil {
		return "unavailable", unavailable
	}
	if detail["egress_mode"] == "legacy" && hasID && detail["egress_pool"] == nil {
		return "configured", ""
	}
	if _, ok := sub2AccountID(detail["egress_revision"]); !ok || detail["egress_mode"] != "pool" {
		return "unavailable", unavailable
	}

	var pool struct {
		IDs     []int64           `json:"route_ids"`
		Primary int64             `json:"primary_route_id"`
		Routes  []activationRoute `json:"routes"`
	}
	var summary struct {
		Bindings []struct {
			RouteID int64 `json:"route_id"`
			Current int   `json:"current_concurrency"`
		} `json:"bindings"`
	}
	raw, err := json.Marshal(detail["egress_pool"])
	if err != nil || json.Unmarshal(raw, &pool) != nil || pool.Primary <= 0 {
		return "unavailable", unavailable
	}
	raw, err = json.Marshal(detail["egress_summary"])
	if err != nil || json.Unmarshal(raw, &summary) != nil {
		return "unavailable", unavailable
	}
	routes := make(map[int64]activationRoute, len(pool.Routes))
	for _, r := range pool.Routes {
		if _, exists := routes[r.ID]; exists {
			return "unavailable", unavailable
		}
		routes[r.ID] = r
	}
	if len(pool.IDs) != len(routes) {
		return "unavailable", unavailable
	}
	seen := make(map[int64]bool, len(pool.IDs))
	for _, id := range pool.IDs {
		if id <= 0 || seen[id] || routes[id].ID != id {
			return "unavailable", unavailable
		}
		seen[id] = true
	}
	primary := routes[pool.Primary]
	if !primary.valid(now) {
		return "unavailable", unavailable
	}
	switch primary.Kind {
	case "proxy":
		if !hasID || primary.ProxyID == nil || *primary.ProxyID != id {
			return "unavailable", unavailable
		}
	case "direct":
		if proxyID != nil || primary.ProxyID != nil {
			return "unavailable", unavailable
		}
	default:
		return "unavailable", unavailable
	}
	if primary.PublicIP != "" && primary.ObservedIP != "" {
		ip, err := netip.ParseAddr(primary.PublicIP)
		observed, observedErr := netip.ParseAddr(primary.ObservedIP)
		if err != nil || observedErr != nil || ip.Unmap() != observed.Unmap() {
			return "conflict", "egress_conflict"
		}
	}
	used := false
	for _, binding := range summary.Bindings {
		if binding.Current <= 0 {
			continue
		}
		if binding.RouteID == pool.Primary {
			return "configured", ""
		}
		used = true
	}
	if used {
		ip := primary.observed(now)
		for _, binding := range summary.Bindings {
			if binding.Current > 0 && (!ip.IsValid() || routes[binding.RouteID].observed(now) != ip) {
				return "conflict", "egress_conflict"
			}
		}
	}
	// Same configured public identity is not per-request proof.
	return "configured", ""
}
