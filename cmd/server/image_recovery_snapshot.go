package main

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

// recoverySnapshot only establishes a consistent remote view. The caller must
// still match its receipts against the local bindings and pending writes.
func (c *imageSupplyClient) recoverySnapshot(ctx context.Context) (map[int64]store.ImageRemoteAccount, string) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	first, next, revision, block := c.recoveryPage(ctx, 0)
	if block != "" {
		return nil, block
	}
	if len(first) == 0 {
		return nil, "evidence_incomplete"
	}
	accounts := make(map[int64]store.ImageRemoteAccount, len(first))
	for _, row := range first {
		accounts[row.AccountID] = row
	}
	if next == nil {
		return accounts, ""
	}
	if revision == "" {
		return nil, "snapshot_unavailable"
	}
	firstCursor := *next
	for next != nil {
		rows, cursor, version, block := c.recoveryPage(ctx, *next)
		if block != "" {
			return nil, block
		}
		if version == "" {
			return nil, "snapshot_unavailable"
		}
		if version != revision {
			return nil, "snapshot_changed"
		}
		// listPage enforces strictly increasing IDs beyond the requested cursor.
		for _, row := range rows {
			accounts[row.AccountID] = row
		}
		next = cursor
	}
	again, cursor, version, block := c.recoveryPage(ctx, 0)
	if block != "" {
		return nil, block
	}
	if version == "" {
		return nil, "snapshot_unavailable"
	}
	if version != revision || cursor == nil || *cursor != firstCursor || !slices.EqualFunc(first, again, sameRecoveryReceipt) {
		return nil, "snapshot_changed"
	}
	return accounts, ""
}

func sameRecoveryReceipt(a, b store.ImageRemoteAccount) bool {
	// Usage history and planned checks can advance independently of a receipt.
	a.ImageUsageSnapshot, b.ImageUsageSnapshot = store.ImageUsageSnapshot{}, store.ImageUsageSnapshot{}
	a.NextCheckAt, b.NextCheckAt = nil, nil
	a.QuotaRecheckNotBefore, b.QuotaRecheckNotBefore = nil, nil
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
