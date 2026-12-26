package main

import (
	"context"
	"net/http"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// Only the list view reads these snapshots. They never replace a fresh check
// for a write, monitoring, or recovery. statusMu protects the per-service map.
type historyStatusSnapshot struct {
	version, remoteID                     int64
	operation, state, policy, localStatus string
	status                                sub2AccountStatus
}

func (v historyStatusSnapshot) matches(a store.Account, b store.Sub2Import) bool {
	return v.version == a.CredentialVersion && v.policy == a.Sub2Policy && v.localStatus == a.Status &&
		v.remoteID == b.Sub2AccountID && v.operation == b.OperationID && v.state == b.State
}

func (s *sub2ImportService) localHistoryStatuses(ctx context.Context, accounts []store.Account) ([]store.Sub2Import, map[int64]sub2AccountStatus, error) {
	all, err := s.store.ListSub2ImportStatuses(ctx)
	if err != nil {
		return nil, nil, err
	}
	bindings := make(map[int64]store.Sub2Import)
	imports := all[:0]
	for _, b := range all {
		if b.DestinationKey == s.destinationKey {
			bindings[b.AccountID] = b
			imports = append(imports, b)
		}
	}
	statuses := make(map[int64]sub2AccountStatus)
	now := time.Now()
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	for id, entry := range s.historyCache {
		if now.Sub(entry.status.CheckedAt) > 15*time.Minute {
			delete(s.historyCache, id)
		}
	}
	for _, a := range accounts {
		entry, ok := s.historyCache[a.ID]
		if !ok || !entry.matches(a, bindings[a.ID]) {
			continue
		}
		status := entry.status
		if now.Sub(status.CheckedAt) >= time.Minute {
			status.Stale, status.SchedulingVerified = true, false
		}
		statuses[a.ID] = status
	}
	return imports, statuses, nil
}

type historyStatusResponse struct {
	Success  bool                        `json:"success"`
	Statuses map[int64]sub2AccountStatus `json:"sub2_statuses"`
	Imports  []store.Sub2Import          `json:"imports"`
	Versions map[int64]int64             `json:"versions"`
}

func (s *sub2ImportService) handleHistoryStatuses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		respondJSONStatus(w, http.StatusMethodNotAllowed, LoginResponse{Message: "Method not allowed"})
		return
	}
	ids, err := parseRecentAccountCostIDs(r.URL.Query())
	if err != nil {
		respondJSONStatus(w, http.StatusBadRequest, LoginResponse{Message: err.Error()})
		return
	}
	if !s.configured() {
		respondJSONStatus(w, http.StatusServiceUnavailable, LoginResponse{Message: "Sub2 未配置"})
		return
	}
	accounts, err := s.store.ListAccounts(r.Context(), ids...)
	if err != nil {
		respondJSONStatus(w, http.StatusServiceUnavailable, LoginResponse{Message: "读取账号失败"})
		return
	}
	visible := r.URL.Query().Get("background") != "1"
	ctx := withSub2StatusCache(r.Context())
	verify := r.URL.Query().Get("verify_binding") == "1"
	if verify {
		ctx = withSub2StatusFresh(r.Context())
		visible = false
	}
	imports, statuses, err := s.syncHistoryAccounts(ctx, accounts, ids, visible, verify)
	if err != nil {
		respondJSONStatus(w, http.StatusServiceUnavailable, LoginResponse{Message: "读取 Sub2 状态失败"})
		return
	}
	bindings := make(map[int64]store.Sub2Import, len(imports))
	for _, b := range imports {
		bindings[b.AccountID] = b
	}
	// Never attest to a binding or credential that changed while Sub2 was being read.
	if verify {
		latest, accountErr := s.store.ListAccounts(ctx, ids...)
		current, bindingErr := s.store.ListSub2ImportStatuses(ctx, ids...)
		if accountErr != nil || bindingErr != nil {
			respondJSONStatus(w, http.StatusServiceUnavailable, LoginResponse{Message: "原绑定复核失败"})
			return
		}
		confirmed := make(map[int64]bool, len(current))
		for _, b := range current {
			if b.DestinationKey == s.destinationKey && b.CreateAcknowledged && sameCleanupBinding(b, bindings[b.AccountID]) {
				confirmed[b.AccountID] = true
			}
		}
		versions := make(map[int64]int64, len(latest))
		for _, a := range latest {
			if confirmed[a.ID] && !a.IsTerminalUnavailable() {
				versions[a.ID] = a.CredentialVersion
			}
		}
		for _, a := range accounts {
			if v, ok := versions[a.ID]; !ok || a.CredentialVersion != v {
				delete(statuses, a.ID)
			}
		}
	}
	versions := make(map[int64]int64, len(accounts))
	s.statusMu.Lock()
	if s.historyCache == nil {
		s.historyCache = make(map[int64]historyStatusSnapshot)
	}
	for _, a := range accounts {
		versions[a.ID] = a.CredentialVersion
		status, ok := statuses[a.ID]
		if !ok {
			continue
		}
		b := bindings[a.ID]
		prior, found := s.historyCache[a.ID]
		if found && prior.status.CheckedAt.After(status.CheckedAt) {
			if verify {
				delete(statuses, a.ID)
			} else if prior.matches(a, b) {
				statuses[a.ID] = prior.status
			}
			continue
		}
		if found && prior.matches(a, b) {
			if status.Stale && status.AssociationStatus != "conflict" && status.AssociationStatus != "ambiguous" {
				// Keep the original observation time. A failed read cannot
				// extend freshness or turn a previous value into live evidence.
				message := status.Error
				status = prior.status
				status.Stale, status.Unknown, status.Error = true, true, message
				status.SchedulingVerified = false
				status.UsageStale = true
			} else if status.Exists && (!visible || status.UsageUnknown) && prior.status.Quota != nil {
				status.Quota = prior.status.Quota
				status.UsageStale = true
			}
		}
		statuses[a.ID] = status
		status.tempCandidate = nil
		s.historyCache[a.ID] = historyStatusSnapshot{version: a.CredentialVersion, policy: a.Sub2Policy, localStatus: a.Status,
			remoteID: b.Sub2AccountID, operation: b.OperationID, state: b.State, status: status}
	}
	s.statusMu.Unlock()
	s.vm2.mergeHistory(accounts, statuses)
	respondJSON(w, historyStatusResponse{Success: true, Statuses: statuses, Imports: imports, Versions: versions})
}
