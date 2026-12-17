package store

import (
	"context"
	"database/sql"
	"errors"
)

// ErrQueueDeferred proves that no claim transaction started. It must never
// label a failed write/commit, whose persisted outcome needs reconciliation.
var ErrQueueDeferred = errors.New("queue claim deferred before transaction")

// ErrStorageNotStarted proves that no statement in this operation ran. It is
// only attached to a failed BeginTx or an Exec that never entered the driver.
// An executed statement or a failed commit must never carry this marker.
var ErrStorageNotStarted = errors.New("storage operation not started")

func (s *Store) beginQueueTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errors.Join(ErrQueueDeferred, err, ctx.Err())
	}
	return tx, err
}
