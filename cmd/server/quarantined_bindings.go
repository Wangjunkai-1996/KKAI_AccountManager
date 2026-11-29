package main

import (
	"context"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// Explicit reconciliation of an isolated original binding only reads Sub2.
// Any resulting retirement still passes the existing independent cleanup gates.
// It never creates a delivery or resumes scheduling.
func (s *sub2ImportService) reconcileQuarantinedBinding(ctx context.Context, frozen store.Sub2Import) (store.Sub2Import, error) {
	account, err := s.store.GetAccountByID(ctx, frozen.AccountID)
	if err != nil {
		return store.Sub2Import{}, err
	}
	version, err := s.store.GetAccountCredentialVersion(ctx, frozen.AccountID)
	if err != nil {
		return store.Sub2Import{}, err
	}
	var detail map[string]any
	_, err = s.apiJSONStatus(ctx, "GET", "/admin/accounts/"+strconv.FormatInt(frozen.Sub2AccountID, 10), nil, &detail)
	if isSub2NotFound(err) {
		return s.store.ResolveQuarantinedBinding(ctx, frozen, version, "missing", "")
	}
	if err != nil {
		return store.Sub2Import{}, &recoveryOperationError{Code: "checkpoint_unconfirmed", RequiresAction: true}
	}
	workspace, err := s.store.Sub2CleanupWorkspace(ctx, frozen, false)
	if err != nil {
		return store.Sub2Import{}, err
	}
	account.ChatGPTAccountID = workspace
	if workspace == "" || verifySub2AccountIdentity(detail, frozen.Sub2AccountID, frozen.AccountID, account) != nil || !boundImportMarkerMatches(detail, frozen) || detail["parent_account_id"] != nil {
		return store.Sub2Import{}, store.ErrAccountRecoveryStale
	}
	if _, ok := boolField(detail, "schedulable"); !ok {
		return store.Sub2Import{}, store.ErrAccountRecoveryStale
	}
	stamp, _ := detail["updated_at"].(string)
	if _, err = time.Parse(time.RFC3339Nano, stamp); err != nil {
		return store.Sub2Import{}, store.ErrAccountRecoveryStale
	}
	outcome := "official"
	if !account.IsOfficialUnavailable() {
		plan, err := s.store.ObservedCredentialPlan(ctx, frozen.AccountID, version)
		if err != nil {
			return store.Sub2Import{}, err
		}
		switch {
		case store.IsFreePlan(plan):
			outcome = "free"
		case store.IsSub2PaidPlan(plan):
			outcome = "paid"
		default:
			return store.Sub2Import{}, store.ErrSub2PlanIneligible
		}
	}
	return s.store.ResolveQuarantinedBinding(ctx, frozen, version, outcome, workspace)
}
