package main

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func (s *sub2ImportService) validateHistoryGroup(ctx context.Context, id int64) error {
	groups, err := s.groups(ctx)
	if err != nil {
		return err
	}
	for _, group := range groups {
		if group.ID == id && id > 0 {
			return nil
		}
	}
	return &recoveryOperationError{Code: "group_unavailable", RequiresAction: true}
}

func matchesBoundDeliveryGroup(detail map[string]any, id int64) bool {
	if id == 0 {
		return true
	}
	groups, ok := sub2GroupIDs(detail)
	return ok && len(groups) == 1 && groups[0] == id
}

// The explicit group selection belongs to the durable delivery receipt, not
// global defaults. Apply only after its original account's credential probe.
func (s *sub2ImportService) applyBoundDeliveryGroup(ctx context.Context, task store.AccountRecoveryTask, binding store.Sub2Import, delivery store.AccountDelivery) error {
	id := delivery.Options.BoundGroupID
	conflict := &recoveryOperationError{Code: "group_conflict", RequiresAction: true}
	if id <= 0 || delivery.AllowCreate || delivery.OriginalRemoteID != task.Sub2AccountID ||
		delivery.RecoveryTaskID != task.ID || !delivery.MatchesOriginalBinding(binding) {
		return conflict
	}
	if err := s.validateHistoryGroup(ctx, id); err != nil {
		return err
	}
	account, err := s.store.GetAccountByID(ctx, task.AccountID)
	if err != nil {
		return err
	}
	endpoint := "/admin/accounts/" + strconv.FormatInt(task.Sub2AccountID, 10)
	var detail map[string]any
	read := func() error {
		detail = nil
		if err := s.apiJSON(withSub2StatusFresh(ctx), http.MethodGet, endpoint, nil, &detail); err != nil {
			return err
		}
		if verifyBoundRecoveryIdentity(detail, account, binding) != nil || !recoveryMarkerMatches(detail, task) || recoveryAccountDisabled(detail) {
			return conflict
		}
		return nil
	}
	if err := read(); err != nil {
		return err
	}
	if matchesBoundDeliveryGroup(detail, id) {
		return nil
	}
	if err := recoveryVersionError(s.store.ValidateAccountRecoveryVersion(ctx, task.ID)); err != nil {
		return err
	}
	writer := sub2RecoveryService{sub2: s}
	if err := writer.sub2JSONBody(ctx, http.MethodPut, endpoint, map[string]any{"group_ids": []int64{id}}, nil); err != nil {
		return conflict // Do not replay an uncertain configuration write automatically.
	}
	if err := read(); err != nil {
		return conflict
	}
	if !matchesBoundDeliveryGroup(detail, id) {
		return conflict
	}
	return nil
}
