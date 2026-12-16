package main

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type imageRecoveryView struct {
	rows       map[int64]store.ImageRemoteAccount
	singlePage bool
	block      string
}

// Equal content hashes cannot rule out a change followed by a restore.
// The current protocol only provides a consistent view within one page.
func (v imageRecoveryView) evidence() (map[int64]store.ImageRemoteAccount, string) {
	if v.block != "" {
		return nil, v.block
	}
	if !v.singlePage {
		return nil, "snapshot_unavailable"
	}
	return v.rows, ""
}

func (c *imageSupplyClient) recoverySnapshot(ctx context.Context) (map[int64]store.ImageRemoteAccount, string) {
	return c.readRecoveryView(ctx).evidence()
}

// Keep traversal errors distinct from insufficient evidence for clearance.
func (c *imageSupplyClient) readRecoveryView(ctx context.Context) imageRecoveryView {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	first, next, revision, block := c.recoveryPage(ctx, 0)
	if block != "" {
		return imageRecoveryView{block: block}
	}
	if len(first) == 0 {
		return imageRecoveryView{block: "evidence_incomplete"}
	}
	accounts := make(map[int64]store.ImageRemoteAccount, len(first))
	for _, row := range first {
		accounts[row.AccountID] = row
	}
	if next == nil {
		return imageRecoveryView{rows: accounts, singlePage: true}
	}
	if revision == "" {
		return imageRecoveryView{block: "snapshot_unavailable"}
	}
	firstCursor := *next
	for next != nil {
		rows, cursor, version, block := c.recoveryPage(ctx, *next)
		if block != "" {
			return imageRecoveryView{block: block}
		}
		if version == "" {
			return imageRecoveryView{block: "snapshot_unavailable"}
		}
		if version != revision {
			return imageRecoveryView{block: "snapshot_changed"}
		}
		// listPage enforces strictly increasing IDs beyond the requested cursor.
		for _, row := range rows {
			accounts[row.AccountID] = row
		}
		next = cursor
	}
	again, cursor, version, block := c.recoveryPage(ctx, 0)
	if block != "" {
		return imageRecoveryView{block: block}
	}
	if version == "" {
		return imageRecoveryView{block: "snapshot_unavailable"}
	}
	if version != revision || cursor == nil || *cursor != firstCursor || !slices.EqualFunc(first, again, sameRecoveryReceipt) {
		return imageRecoveryView{block: "snapshot_changed"}
	}
	return imageRecoveryView{rows: accounts}
}

func sameRecoveryReceipt(a, b store.ImageRemoteAccount) bool {
	// Usage history and planned checks can advance independently of a receipt.
	a.ImageUsageSnapshot, b.ImageUsageSnapshot = store.ImageUsageSnapshot{}, store.ImageUsageSnapshot{}
	a.NextCheckAt, b.NextCheckAt = nil, nil
	a.QuotaRecheckNotBefore, b.QuotaRecheckNotBefore = nil, nil
	a.ProjectionAt, b.ProjectionAt = nil, nil
	return reflect.DeepEqual(a, b)
}

func (c *imageSupplyClient) recoveryPage(ctx context.Context, after int64) ([]store.ImageRemoteAccount, *int64, string, string) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return nil, nil, "", recoveryReadFailure(ctx.Err())
	}
	rows, next, version, err := c.listPage(ctx, after)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, nil, "", recoveryReadFailure(err)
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
		case remote.snapshotInvalid:
			return "snapshot_unavailable"
		}
	}
	return "evidence_incomplete"
}
