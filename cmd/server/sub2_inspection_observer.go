package main

import (
	"context"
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
	destination              string
	page, total, pages, size int
	ids, errors              []int64
	findings                 []store.InspectionFinding
}

type inspectionPage struct {
	Items []struct {
		ID       int64  `json:"id"`
		Status   string `json:"status"`
		Platform string `json:"platform"`
		Type     string `json:"type"`
	} `json:"items"`
	Page, Pages, Total *int
	PageSize           *int `json:"page_size"`
}

func (c *inspectionCursor) accept(page inspectionPage) (bool, error) {
	if page.Page == nil || *page.Page != c.page || page.Total == nil || *page.Total < 0 ||
		page.Pages == nil || *page.Pages < 0 || page.Items == nil {
		return false, errors.New("pagination_invalid")
	}
	total, pages, size := *page.Total, *page.Pages, 100
	if page.PageSize != nil {
		size = *page.PageSize
	}
	if size <= 0 || size > 100 || total == 0 && (c.page != 1 || pages > 1) ||
		total > 0 && (pages != 1+(total-1)/size || c.page > pages) {
		return false, errors.New("pagination_invalid")
	}
	if c.page != 1 && (c.total != total || c.pages != pages || c.size != size) {
		return false, errors.New("inventory_drift")
	}
	if len(c.ids) > total || len(page.Items) != min(size, total-len(c.ids)) {
		return false, errors.New("page_incomplete")
	}
	var prev int64
	if len(c.ids) > 0 {
		prev = c.ids[len(c.ids)-1]
	}
	for _, row := range page.Items {
		if row.ID <= prev || row.Platform != "openai" || row.Type != "oauth" || strings.TrimSpace(row.Status) == "" {
			return false, errors.New("inventory_drift")
		}
		prev = row.ID
	}
	c.total, c.pages, c.size = total, pages, size
	for _, row := range page.Items {
		c.ids = append(c.ids, row.ID)
		if strings.EqualFold(strings.TrimSpace(row.Status), "error") {
			c.errors = append(c.errors, row.ID)
		}
	}
	return c.page >= pages, nil
}

func (s *sub2RecoveryService) observeInspection(ctx context.Context) error {
	s.inspectionMu.Lock()
	defer s.inspectionMu.Unlock()
	dest := s.sub2.destinationKey
	c := s.inspectionCursor
	if c == nil || c.destination != dest {
		c = &inspectionCursor{destination: dest, page: 1}
		s.inspectionCursor = c
	}
	query := url.Values{"platform": {"openai"}, "type": {"oauth"}, "lite": {"1"}, "page_size": {"100"},
		"page": {strconv.Itoa(c.page)}, "sort_by": {"id"}, "sort_order": {"asc"}}
	var page inspectionPage
	complete, code := false, ""
	start := len(c.errors)
	pageStart := len(c.ids)
	if err := s.sub2.apiJSON(ctx, http.MethodGet, "/admin/accounts", query, &page); err != nil {
		code = "inventory_unavailable"
	} else {
		var err error
		complete, err = c.accept(page)
		if err != nil {
			code = err.Error()
		}
	}
	if start < len(c.errors) {
		findings := s.inspectErrorDetails(ctx, c.errors[start:])
		c.findings = append(c.findings, findings...)
	}
	// A healthy list row contains no write receipt. Read only those healthy
	// details whose earlier dispatch is still unresolved, including archived generations.
	if len(c.ids) > pageStart {
		pending, err := s.store.PendingInspectionApplies(ctx, dest, c.ids[pageStart:])
		if err != nil {
			s.inspectionCursor = nil
			s.inspectionStorageFailed.Store(true)
			return err
		}
		healthy := slices.DeleteFunc(pending, func(id int64) bool {
			_, found := slices.BinarySearch(c.errors[start:], id)
			return found
		})
		s.inspectErrorDetails(ctx, healthy)
	}
	s.monitorMu.Lock()
	instance := s.monitorState.MonitorInstance
	s.monitorMu.Unlock()
	snap := store.InspectionInventory{Destination: dest, Instance: instance, ObservedAt: time.Now().UTC(), RemoteIDs: c.ids, ErrorIDs: c.errors, Findings: c.findings, Complete: complete, FailureCode: code}
	if !complete && code == "" {
		snap.FailureCode = "pagination_in_progress"
	}
	// A timed-out GET is still an observation. Give SQLite a bounded chance
	// to publish the failed attempt without terminating the previous complete inventory.
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := s.store.RecordInspectionInventory(save, snap); err != nil {
		s.inspectionCursor = nil
		s.inspectionStorageFailed.Store(true)
		return err
	}
	s.inspectionStorageFailed.Store(false)
	if complete || code != "" {
		s.inspectionCursor = nil
	} else {
		c.page++
	}
	if code != "" {
		return errors.New(code)
	}
	return nil
}

func (s *sub2RecoveryService) inspectErrorDetails(ctx context.Context, ids []int64) []store.InspectionFinding {
	findings := make([]store.InspectionFinding, len(ids))
	var wg sync.WaitGroup
	jobs := make(chan int)
	for range min(8, len(ids)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pos := range jobs {
				findings[pos] = s.inspectErrorDetail(ctx, ids[pos])
			}
		}()
	}
	for i := range ids {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return findings
}

func (s *sub2RecoveryService) inspectErrorDetail(ctx context.Context, id int64) store.InspectionFinding {
	f := store.InspectionFinding{RemoteID: id, Category: "unverified", State: "unverified", Reason: "detail_unavailable"}
	var detail map[string]any
	if err := s.sub2.apiJSON(ctx, http.MethodGet, "/admin/accounts/"+strconv.FormatInt(id, 10), nil, &detail); err != nil {
		return f
	}
	if id != int64(toFloat(detail["id"])) || detail["platform"] != "openai" || detail["type"] != "oauth" {
		f.Reason = "detail_identity_invalid"
		return f
	}
	if err := s.confirmInspectionReceipt(ctx, id, detail); err != nil {
		f.Reason = "receipt_check_failed"
		return f
	}
	if status, _ := detail["status"].(string); !strings.EqualFold(strings.TrimSpace(status), "error") {
		f.Reason = "status_changed"
		return f
	}
	bindings, err := s.sub2.bindingsForRemoteID(ctx, id)
	if err != nil {
		f.Reason = "binding_read_failed"
		return f
	}
	if len(bindings) != 1 {
		f.Reason = "remote_unmapped"
		if len(bindings) > 1 {
			f.Reason = "binding_conflict"
		}
		return f
	}
	b := bindings[0]
	if !b.CreateAcknowledged {
		f.Reason = "binding_not_imported"
		return f
	}
	a, err := s.store.GetAccountByID(ctx, b.AccountID)
	if err != nil {
		f.Reason = "account_unavailable"
		return f
	}
	if verifyBoundRecoveryIdentity(detail, a, b) != nil {
		f.Reason = "identity_conflict"
		return f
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
		return f
	}
	if b.State != "imported" && !(a.IsFreeLocal() && b.State == "cleanup_pending") {
		f.Reason = "binding_not_imported"
		return f
	}
	plan, err := s.store.ObservedCredentialPlan(ctx, a.ID, a.CredentialVersion)
	if err != nil {
		f.Reason = "plan_read_failed"
		return f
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
	return f
}
