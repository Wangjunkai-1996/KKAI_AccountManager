package main

import (
	"context"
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
	if err := verifyBoundRecoveryIdentity(detail, account, binding); err != nil {
		return err
	}
	observed, ok := observedImportOperation(detail, account.ID)
	if !ok {
		return store.ErrRecoveryBindingChanged
	}
	return s.store.ValidateRecoveryBinding(ctx, task, binding, observed)
}

func (s *sub2RecoveryService) checkedTaskDetail(ctx context.Context, task store.AccountRecoveryTask, account store.Account, binding store.Sub2Import) (map[string]any, error) {
	detail, err := s.sub2Account(withSub2StatusFresh(ctx), task.Sub2AccountID)
	if err != nil {
		return nil, err
	}
	if err = s.verifyTaskBinding(ctx, task, account, binding, detail); err != nil {
		return nil, err
	}
	return detail, nil
}
