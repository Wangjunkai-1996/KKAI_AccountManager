package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// Persist only the sanitized projection. Remote DTOs and credentials never
// survive a page read. The cursor is reset on completion or pagination drift.
type inspectionCursor struct {
	destination string
	page        int
	progress    sub2PageProgress
	ids, errors []int64
	sequence    int64
}

type inspectionPage struct {
	Items []struct {
		ID       json.Number `json:"id"`
		Status   string      `json:"status"`
		Platform string      `json:"platform"`
		Type     string      `json:"type"`
	} `json:"items"`
	Page, Pages, Total *int
	PageSize           *int `json:"page_size"`
}

func (c *inspectionCursor) accept(page inspectionPage) (bool, error) {
	var ids []int64
	if page.Items != nil {
		ids = make([]int64, 0, len(page.Items))
	}
	for _, row := range page.Items {
		id, valid := sub2AccountID(row.ID)
		if !valid || row.Platform != "openai" || row.Type != "oauth" || strings.TrimSpace(row.Status) == "" {
			return false, errors.New("inventory_drift")
		}
		ids = append(ids, id)
	}
	next, complete, err := validateSub2Page(sub2PageMeta{Page: page.Page, Pages: page.Pages, Total: page.Total, PageSize: page.PageSize}, ids, c.page, c.progress, false)
	if err != nil {
		return false, err
	}
	c.progress = next
	c.ids = append(c.ids, ids...)
	for i, row := range page.Items {
		if strings.EqualFold(strings.TrimSpace(row.Status), "error") {
			c.errors = append(c.errors, ids[i])
		}
	}
	return complete, nil
}

// A fresh process must observe a successful local publication before its
// independent confirmation queue can dispatch inspection-owned OAuth.
func (s *sub2RecoveryService) inspectionDispatchAllowed() bool {
	return s != nil && s.inspectionStoreReady.Load() && !s.inspectionStorageFailed.Load()
}

// The confirmation worker holds this same mutex across its final health check
// and Begin transaction, giving each authorization a definite order.
func (s *sub2RecoveryService) setInspectionStorageHealthy(healthy bool) {
	s.inspectionHealthMu.Lock()
	defer s.inspectionHealthMu.Unlock()
	s.inspectionStorageFailed.Store(!healthy)
	if healthy {
		s.inspectionStoreReady.Store(true)
	}
}

const inspectionLocalTimeout = 2 * time.Second

func (s *sub2RecoveryService) observeInspection(ctx context.Context) error {
	return s.observeInspectionWithBudget(ctx, 30*time.Second)
}

func (s *sub2RecoveryService) observeInspectionWithBudget(ctx context.Context, remoteBudget time.Duration) error {
	// Both caller and service cancellation end local processing; only the
	// separate remote deadline permits bounded SQLite work afterwards.
	parent, cancelParent := context.WithCancel(ctx)
	stopServiceCancel := context.AfterFunc(s.ctx, cancelParent)
	if s.ctx.Err() != nil {
		cancelParent()
	}
	defer stopServiceCancel()
	defer cancelParent()
	s.inspectionMu.Lock()
	defer s.inspectionMu.Unlock()
	if err := parent.Err(); err != nil {
		s.inspectionCursor = nil
		return err
	}
	dest := s.sub2.destinationKey
	c := s.inspectionCursor
	if c == nil || c.destination != dest {
		c = &inspectionCursor{destination: dest, page: 1}
		s.inspectionCursor = c
	}
	localFailure := func(err error) error {
		s.inspectionCursor = nil
		if parent.Err() != nil {
			return parent.Err()
		}
		if !errors.Is(err, store.ErrInspectionStale) {
			s.setInspectionStorageHealthy(false)
		}
		return err
	}
	read, cancelRead := context.WithTimeout(parent, inspectionLocalTimeout)
	sequence, err := s.store.InspectionInventorySequence(read, dest)
	cancelRead()
	if err != nil {
		return localFailure(err)
	}
	if c.page == 1 {
		c.sequence = sequence
	} else if c.sequence != sequence {
		return localFailure(store.ErrInspectionStale)
	}
	remote, cancelRemote := context.WithTimeout(parent, remoteBudget)
	defer cancelRemote()
	query := url.Values{"platform": {"openai"}, "type": {"oauth"}, "lite": {"1"}, "page_size": {"100"},
		"page": {strconv.Itoa(c.page)}, "sort_by": {"id"}, "sort_order": {"asc"}}
	var page inspectionPage
	complete, code := false, ""
	start, pageStart := len(c.errors), len(c.ids)
	if err := s.sub2.apiJSON(remote, http.MethodGet, "/admin/accounts", query, &page); err != nil {
		code = "inventory_unavailable"
	} else {
		complete, err = c.accept(page)
		if err != nil {
			code = err.Error()
		}
	}
	if err := parent.Err(); err != nil {
		return localFailure(err)
	}
	var findings []store.InspectionFinding
	var receiptErr error
	if len(c.ids) > pageStart {
		read, cancelRead := context.WithTimeout(parent, inspectionLocalTimeout)
		pending, err := s.store.PendingInspectionApplies(read, dest, c.ids[pageStart:])
		cancelRead()
		if err != nil {
			return localFailure(err)
		}
		healthy := slices.DeleteFunc(pending, func(id int64) bool {
			_, found := slices.BinarySearch(c.errors[start:], id)
			return found
		})
		findings, receiptErr = s.inspectInspectionPageDetails(remote, parent, c.errors[start:])
		_, healthyErr := s.inspectInspectionPageDetails(remote, parent, healthy)
		receiptErr = errors.Join(receiptErr, healthyErr)
	}
	if err := parent.Err(); err != nil {
		return localFailure(err)
	}
	if receiptErr != nil {
		complete, code = false, "receipt_persist_failed"
	}
	s.monitorMu.Lock()
	instance := s.monitorState.MonitorInstance
	s.monitorMu.Unlock()
	snap := store.InspectionInventory{Destination: dest, Instance: instance, ObservedAt: time.Now().UTC(), RemoteIDs: c.ids, ErrorIDs: c.errors, Findings: findings, Complete: complete, FailureCode: code}
	if !complete && code == "" {
		snap.FailureCode = "pagination_in_progress"
	}
	save, cancelSave := context.WithTimeout(parent, inspectionLocalTimeout)
	committed, err := s.store.RecordInspectionPage(save, snap, c.errors[start:], c.sequence)
	cancelSave()
	if err != nil {
		return errors.Join(receiptErr, localFailure(err))
	}
	if receiptErr != nil {
		s.inspectionCursor = nil
		return receiptErr
	}
	if err := parent.Err(); err != nil {
		return localFailure(err)
	}
	s.setInspectionStorageHealthy(true)
	if complete || code != "" {
		s.inspectionCursor = nil
	} else {
		c.sequence = committed
		c.page++
	}
	if code != "" {
		return errors.New(code)
	}
	return nil
}

func (s *sub2RecoveryService) inspectInspectionPageDetails(remote, parent context.Context, ids []int64) ([]store.InspectionFinding, error) {
	findings := make([]store.InspectionFinding, len(ids))
	failures := make([]error, len(ids))
	for i, id := range ids {
		findings[i] = unavailableInspectionFinding(id)
	}
	var wg sync.WaitGroup
	jobs := make(chan int)
	for range min(8, len(ids)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pos := range jobs {
				if remote.Err() != nil {
					continue
				}
				findings[pos], failures[pos] = s.inspectErrorDetailWithContexts(remote, parent, ids[pos], true)
				if failures[pos] != nil && parent.Err() == nil {
					s.setInspectionStorageHealthy(false)
				}
			}
		}()
	}
dispatch:
	for i := range ids {
		if remote.Err() != nil {
			break
		}
		select {
		case <-remote.Done():
			break dispatch
		case jobs <- i:
		}
	}
	close(jobs)
	wg.Wait()
	return findings, errors.Join(failures...)
}

func unavailableInspectionFinding(id int64) store.InspectionFinding {
	return store.InspectionFinding{RemoteID: id, Category: "unverified", State: "unverified", Reason: "detail_unavailable"}
}

func (s *sub2RecoveryService) inspectErrorDetail(ctx context.Context, id int64) store.InspectionFinding {
	f, _ := s.inspectErrorDetailWithContexts(ctx, ctx, id, false)
	return f
}

func (s *sub2RecoveryService) inspectErrorDetailWithContexts(remote, parent context.Context, id int64, localBudget bool) (store.InspectionFinding, error) {
	f := unavailableInspectionFinding(id)
	var detail map[string]any
	if err := s.sub2.apiJSON(remote, http.MethodGet, "/admin/accounts/"+strconv.FormatInt(id, 10), nil, &detail); err != nil {
		return f, nil
	}
	if actual, ok := sub2AccountID(detail["id"]); !ok || actual != id || detail["platform"] != "openai" || detail["type"] != "oauth" {
		f.Reason = "detail_identity_invalid"
		return f, nil
	}
	ctx := parent
	if localBudget {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, inspectionLocalTimeout)
		defer cancel()
	}
	if err := s.confirmInspectionReceipt(ctx, id, detail); err != nil {
		f.Reason = "receipt_check_failed"
		var persistence *inspectionReceiptPersistenceError
		if errors.As(err, &persistence) {
			return f, err
		}
		return f, nil
	}
	if status, _ := detail["status"].(string); !strings.EqualFold(strings.TrimSpace(status), "error") {
		f.Reason = "status_changed"
		return f, nil
	}
	bindings, err := s.sub2.bindingsForRemoteID(ctx, id)
	if err != nil {
		f.Reason = "binding_read_failed"
		return f, nil
	}
	if len(bindings) != 1 {
		f.Reason = "remote_unmapped"
		if len(bindings) > 1 {
			f.Reason = "binding_conflict"
		}
		return f, nil
	}
	b := bindings[0]
	if !b.CreateAcknowledged {
		f.Reason = "binding_not_imported"
		return f, nil
	}
	a, err := s.store.GetAccountByID(ctx, b.AccountID)
	if err != nil {
		f.Reason = "account_unavailable"
		return f, nil
	}
	if verifyBoundRecoveryIdentity(detail, a, b) != nil {
		f.Reason = "identity_conflict"
		return f, nil
	}
	credentials, _ := detail["credentials"].(map[string]any)
	workspace, _ := credentials["chatgpt_account_id"].(string)
	remotePlan, _ := credentials["plan_type"].(string)
	f.AccountID, f.SourceVersion, f.Binding = a.ID, a.CredentialVersion, &b
	if a.IsTerminalUnavailable() {
		f.TargetWorkspace = workspace
		f.Category, f.State, f.Reason = "retire", "pending", "local_discarded"
		if a.IsOfficialUnavailable() {
			f.Reason = "official_unavailable"
		}
		return f, nil
	}
	if b.State != "imported" && !(a.IsFreeLocal() && b.State == "cleanup_pending") {
		f.Reason = "binding_not_imported"
		return f, nil
	}
	plan, err := s.store.ObservedCredentialPlan(ctx, a.ID, a.CredentialVersion)
	if err != nil {
		f.Reason = "plan_read_failed"
		return f, nil
	}
	switch {
	case a.IsFreeLocal() && store.IsFreePlan(plan) && strings.TrimSpace(a.ChatGPTAccountID) != "" && store.IsSub2PaidPlan(remotePlan):
		f.Category, f.State, f.Reason = "free", "pending", "personal_free"
		f.TargetWorkspace, f.Independent = workspace, strings.TrimSpace(workspace) != ""
	case strings.TrimSpace(workspace) == "" || strings.TrimSpace(a.ChatGPTAccountID) == "":
		f.Reason = "workspace_unconfirmed"
	case a.Sub2Policy == store.Sub2PolicyUnknown && store.IsSub2PaidPlan(plan) && store.IsSub2PaidPlan(remotePlan) && workspace == a.ChatGPTAccountID:
		f.Category, f.State, f.Reason, f.TargetWorkspace = "plus", "pending", "current_paid_workspace", workspace
	case a.Sub2EligibilityError() == nil && store.IsSub2PaidPlan(plan) && workspace == a.ChatGPTAccountID:
		f.Category, f.State, f.Reason, f.TargetWorkspace = "normal", "observed", "normal_recovery", workspace
	default:
		f.Reason = "workspace_or_plan_unconfirmed"
	}
	return f, nil
}
