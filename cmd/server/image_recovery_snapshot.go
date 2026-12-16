package main

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type imageRecoveryView struct {
	rows  map[int64]store.ImageRemoteAccount
	block string
}

func (v imageRecoveryView) evidence() (map[int64]store.ImageRemoteAccount, string) {
	if v.block != "" {
		return nil, v.block
	}
	return v.rows, ""
}

func (c *imageSupplyClient) recoverySnapshot(ctx context.Context, baseline map[int64]store.ImageRemoteAccount, revision string) (map[int64]store.ImageRemoteAccount, string) {
	return c.readRecoveryView(ctx, baseline, revision).evidence()
}

// The completed regular sync supplies the first full read. This independent
// read confirms that the recovery-relevant identities and operation state still
// match. Quota and usage can advance without blocking recovery.
func (c *imageSupplyClient) readRecoveryView(ctx context.Context, baseline map[int64]store.ImageRemoteAccount, baselineRevision string) imageRecoveryView {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	rows, revision, pages, block := c.readRecoveryPass(ctx, baselineRevision)
	if block != "" {
		return imageRecoveryView{block: block}
	}
	if pages > 1 && (baselineRevision == "" || revision == "") {
		return imageRecoveryView{block: "snapshot_unavailable"}
	}
	if revision != baselineRevision || !sameRecoveryInventory(baseline, rows) {
		return imageRecoveryView{block: "snapshot_changed"}
	}
	return imageRecoveryView{rows: rows}
}

func (c *imageSupplyClient) readRecoveryPass(ctx context.Context, requiredRevision string) (map[int64]store.ImageRemoteAccount, string, int, string) {
	accounts := make(map[int64]store.ImageRemoteAccount)
	after := int64(0)
	revision := requiredRevision
	pages := 0
	for {
		rows, next, version, block := c.recoveryPage(ctx, after)
		if block != "" {
			return nil, revision, pages, block
		}
		pages++
		if version.inventory == "" {
			if pages > 1 || requiredRevision != "" || next != nil {
				return nil, revision, pages, "snapshot_unavailable"
			}
		} else {
			if revision == "" {
				revision = version.inventory
			} else if version.inventory != revision {
				return nil, revision, pages, "snapshot_changed"
			}
		}
		for _, row := range rows {
			if _, exists := accounts[row.AccountID]; exists {
				return nil, revision, pages, "evidence_incomplete"
			}
			accounts[row.AccountID] = row
		}
		if next == nil {
			break
		}
		after = *next
	}
	if len(accounts) == 0 {
		return nil, revision, pages, "evidence_incomplete"
	}
	return accounts, revision, pages, ""
}

func sameRecoveryInventory(a, b map[int64]store.ImageRemoteAccount) bool {
	if len(a) != len(b) {
		return false
	}
	for id, before := range a {
		after, ok := b[id]
		if !ok || !sameRecoveryReceipt(before, after) {
			return false
		}
	}
	return true
}

// inventory_revision fences membership, identity, and lifecycle changes. Compare
// only fields used by FinishImageRecoveryCheck so quota and usage updates do not
// keep a valid recovery pause in place.
func sameRecoveryReceipt(a, b store.ImageRemoteAccount) bool {
	return a.SourceInstance == b.SourceInstance && a.AccountID == b.AccountID &&
		a.OperationID == b.OperationID && recoveryState(a.State) == recoveryState(b.State) &&
		a.DesiredState == b.DesiredState && a.AcceptedRevision == b.AcceptedRevision &&
		a.ActiveRevision == b.ActiveRevision && a.CredentialRevision == b.CredentialRevision &&
		a.Permanent == b.Permanent && a.TerminalBlocked == b.TerminalBlocked &&
		a.InventoryEpoch == b.InventoryEpoch &&
		imageRecoveryIdentityEqual(a.WebUserID, b.WebUserID) &&
		imageRecoveryIdentityEqual(a.WorkspaceID, b.WorkspaceID) &&
		imageRecoveryIdentityEqual(a.PlanType, b.PlanType)
}

func recoveryState(state string) string {
	if state == "ready" || state == "quota_wait" {
		return "active"
	}
	return state
}

func imageRecoveryIdentityEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (c *imageSupplyClient) recoveryPage(ctx context.Context, after int64) ([]store.ImageRemoteAccount, *int64, imageResponseVersion, string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return nil, nil, imageResponseVersion{}, recoveryReadFailure(ctx.Err())
	}
	rows, next, version, err := c.inventoryPage(ctx, after)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, nil, imageResponseVersion{}, recoveryReadFailure(err)
	}
	return rows, next, version, ""
}

func recoveryReadFailure(err error) string {
	var remote *imageManagementError
	if errors.Is(err, context.DeadlineExceeded) {
		return "check_timeout"
	}
	if errors.As(err, &remote) {
		switch {
		case remote.timedOut:
			return "check_timeout"
		case remote.cursorInvalid:
			return "cursor_invalid"
		case remote.snapshotInvalid || remote.inventoryInvalid:
			return "snapshot_unavailable"
		}
	}
	return "evidence_incomplete"
}
