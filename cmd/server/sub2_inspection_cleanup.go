package main

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// The account lease drains a running login before the inspection retires its
// target. The importer subsequently processes this intention even after the
// account has disappeared from future inventories.
func (s *sub2RecoveryService) processInspectionCleanup(ctx context.Context, f store.InspectionFinding) error {
	if f.Binding == nil || f.Destination != s.sub2.destinationKey || !s.autoRecovery.Load() || s.paused.Load() {
		return store.ErrInspectionStale
	}
	lease, err := s.store.AcquireAccountRecovery(ctx, f.AccountID)
	if err != nil {
		return err
	}
	defer lease.Release()
	a, err := s.store.GetAccountByID(ctx, f.AccountID)
	if err != nil {
		return err
	}
	b, err := s.store.GetSub2Import(ctx, f.Destination, f.AccountID)
	if err != nil {
		return err
	}
	if !sameCleanupBinding(b, *f.Binding) || !b.CreateAcknowledged {
		return store.ErrInspectionStale
	}
	var d map[string]any
	if err = s.sub2.apiJSON(ctx, http.MethodGet, "/admin/accounts/"+strconv.FormatInt(f.RemoteID, 10), nil, &d); err != nil {
		return err
	}
	credentials, _ := d["credentials"].(map[string]any)
	workspace, _ := credentials["chatgpt_account_id"].(string)
	remotePlan, _ := credentials["plan_type"].(string)
	status, _ := d["status"].(string)
	if d["parent_account_id"] != nil || !strings.EqualFold(status, "error") || f.TargetWorkspace != "" && workspace != f.TargetWorkspace {
		return store.ErrInspectionStale
	}
	if f.Category == "free" && !store.IsSub2PaidPlan(remotePlan) {
		return store.ErrInspectionStale
	}
	a.ChatGPTAccountID = workspace
	if err = verifySub2AccountIdentity(d, b.Sub2AccountID, a.ID, a); err != nil {
		return store.ErrInspectionStale
	}
	marker, ok := observedImportOperation(d, a.ID)
	if !ok || b.LinkedRemoteOperation != nil && marker != *b.LinkedRemoteOperation || marker != "" && !strings.HasPrefix(b.OperationID, "linked-") && marker != b.OperationID {
		return store.ErrInspectionStale
	}
	if err = s.confirmInspectionReceipt(ctx, b.Sub2AccountID, d); err != nil {
		return err
	}
	return s.store.CreateInspectionRetirement(ctx, f, workspace, marker)
}
