package main

import (
	"context"
	"errors"
	"strings"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// The account ID is verified before storing an external operation. An absent
// marker has a distinct value from an unreadable DTO or historical NULL.
func observedImportOperation(detail map[string]any, accountID int64) (string, bool) {
	rawExtra, exists := detail["extra"]
	if !exists || rawExtra == nil {
		return "", true
	}
	extra, ok := rawExtra.(map[string]any)
	if !ok {
		return "", false
	}
	value, has := extra["kkai_auth_import"]
	if !has {
		return "", true
	}
	marker, ok := value.(map[string]any)
	operation, valid := marker["operation_id"].(string)
	return operation, ok && valid && strings.TrimSpace(operation) != "" && toFloat(marker["source_account_id"]) == float64(accountID)
}

func verifyBoundRecoveryIdentity(detail map[string]any, account store.Account, binding store.Sub2Import) error {
	if verifySub2RecoveryIdentity(detail, binding.Sub2AccountID, account.ID, account, binding) != nil {
		return store.ErrRecoveryBindingChanged
	}
	if binding.LinkedRemoteOperation == nil {
		return nil
	}
	observed, ok := observedImportOperation(detail, account.ID)
	if !ok || observed != *binding.LinkedRemoteOperation {
		return store.ErrRecoveryBindingChanged
	}
	return nil
}

func (s *sub2RecoveryService) verifyTaskBinding(ctx context.Context, task store.AccountRecoveryTask, account store.Account, binding store.Sub2Import, detail map[string]any) error {
	if err := s.inspectionBindingGate(ctx, binding); err != nil {
		return err
	}
	if err := verifyBoundRecoveryIdentity(detail, account, binding); err != nil {
		return err
	}
	observed, ok := observedImportOperation(detail, account.ID)
	if !ok {
		return store.ErrRecoveryBindingChanged
	}
	credentials, _ := detail["credentials"].(map[string]any)
	workspace, _ := credentials["chatgpt_account_id"].(string)
	return s.store.ValidateRecoveryBindingDetail(ctx, task, binding, workspace, observed)
}

func (s *sub2RecoveryService) checkedTaskDetail(ctx context.Context, task store.AccountRecoveryTask, account store.Account, binding store.Sub2Import) (map[string]any, error) {
	detail, err := s.sub2Account(withSub2StatusFresh(ctx), task.Sub2AccountID)
	if err != nil {
		return nil, err
	}
	if err = s.confirmInspectionReceipt(ctx, task.Sub2AccountID, detail); err != nil {
		return nil, &recoveryStorageReadError{err}
	}
	if err = s.verifyTaskBinding(ctx, task, account, binding, detail); err != nil {
		return nil, err
	}
	return detail, nil
}

// Distinguish an attempted local receipt write from unavailable read evidence.
type inspectionReceiptPersistenceError struct{ err error }

func (e *inspectionReceiptPersistenceError) Error() string { return e.err.Error() }
func (e *inspectionReceiptPersistenceError) Unwrap() error { return e.err }

// Only a fresh detail can acknowledge a dispatch. Its remote marker selects the
// original task even when a replacement binding now occupies the same remote ID.
func (s *sub2RecoveryService) confirmInspectionReceipt(ctx context.Context, remoteID int64, detail map[string]any) error {
	extra, _ := detail["extra"].(map[string]any)
	marker, _ := extra["kkai_auth_recovery"].(map[string]any)
	id := int64(toFloat(marker["task_id"]))
	if id <= 0 {
		return nil
	}
	task, err := s.store.GetAccountRecoveryTaskByIDForDestination(ctx, id, s.sub2.destinationKey)
	if errors.Is(err, store.ErrAccountRecoveryNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	snap := task.BindingSnapshot
	if task.Sub2AccountID != remoteID || task.DestinationKey != s.sub2.destinationKey || snap == nil ||
		snap.ApplyFindingID == 0 || snap.ExpectedWorkspace == "" || snap.RemoteOperation == nil ||
		task.ApplyDispatchedVersion != task.ResultCredentialAttemptID || !recoveryMarkerMatches(detail, task) {
		return nil
	}
	identity := store.Account{Email: task.AccountEmail, ChatGPTAccountID: snap.ExpectedWorkspace}
	if verifySub2AccountIdentity(detail, remoteID, task.AccountID, identity) != nil {
		return nil
	}
	operation, ok := observedImportOperation(detail, task.AccountID)
	if !ok || operation != *snap.RemoteOperation {
		return nil
	}
	if err := s.store.ConfirmInspectionRecoveryApply(ctx, task, snap.ExpectedWorkspace, operation); err != nil {
		return &inspectionReceiptPersistenceError{err: err}
	}
	return nil
}
