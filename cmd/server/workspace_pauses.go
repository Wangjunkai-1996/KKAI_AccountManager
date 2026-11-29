package main

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

func (s *planConfirmationService) pauseWorkspaceBindings() error {
	if s.recovery == nil || s.recovery.sub2 == nil || !s.recovery.sub2.configured() {
		return nil
	}
	pending, err := s.store.PendingWorkspacePauses(s.ctx, s.recovery.sub2.destinationKey)
	if err != nil {
		return err
	}
	for _, p := range pending {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		if err = s.pauseWorkspaceBinding(p); err != nil {
			return err
		}
	}
	return nil
}
func (s *planConfirmationService) pauseWorkspaceBinding(p store.WorkspacePause) error {
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	lease, err := s.store.AcquireAccountRecovery(ctx, p.AccountID)
	if errors.Is(err, store.ErrAccountBusy) || errors.Is(err, store.ErrAccountOfficialUnavailable) || errors.Is(err, store.ErrAccountDiscarded) || errors.Is(err, store.ErrAccountNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lease.Release()
	started, err := s.store.BeginWorkspacePause(ctx, p)
	if err != nil || !started {
		return err
	}
	result := "pause_unconfirmed"
	defer func() {
		finishCtx, finishCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer finishCancel()
		if s.store.FinishWorkspacePause(finishCtx, p.EventID, result) != nil {
			s.pause()
		}
	}()
	account, err := s.store.GetAccountByID(ctx, p.AccountID)
	if err != nil {
		return err
	}
	detail, err := s.recovery.sub2Account(ctx, p.Binding.Sub2AccountID)
	if err != nil {
		return nil
	}
	if verifySub2RecoveryIdentity(detail, p.Binding.Sub2AccountID, p.AccountID, account, p.Binding) != nil {
		result = "identity_changed"
		return nil
	}
	scheduled, ok := boolField(detail, "schedulable")
	if !ok {
		return nil
	}
	if !scheduled {
		result = "already_paused"
		return nil
	}
	current, err := s.store.WorkspacePauseCurrent(ctx, p)
	if err != nil {
		return err
	}
	if !current {
		result = "version_changed"
		return nil
	}
	if s.recovery.setSchedulable(ctx, p.Binding.Sub2AccountID, false) != nil {
		return nil
	}
	after, err := s.recovery.sub2Account(withSub2StatusFresh(ctx), p.Binding.Sub2AccountID)
	if err != nil {
		return nil
	}
	if verifySub2RecoveryIdentity(after, p.Binding.Sub2AccountID, p.AccountID, account, p.Binding) != nil {
		result = "identity_changed"
		return nil
	}
	if scheduled, ok = boolField(after, "schedulable"); ok && !scheduled {
		result = "paused"
	}
	return nil
}
