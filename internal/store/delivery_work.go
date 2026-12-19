package store

import (
	"context"
	"time"
)

// Persistent IDs provide a stable bounded cursor, including when every account
// in a page is busy. New arrivals cannot keep older pages unreachable.
func (s *Store) ListDueAccountDeliveriesAfter(ctx context.Context, now time.Time, destination string, after, ceiling int64, limit int) ([]AccountDelivery, error) {
	if limit < 1 || limit > 100 {
		limit = 32
	}
	// Check the latest intent through the account history index for each
	// candidate instead of rebuilding a destination-wide group on every turn.
	// Even a newer receipt beyond the cursor ceiling supersedes an older one.
	return s.listAccountDeliveries(ctx, accountDeliverySelect+` AS d WHERE d.destination_key=?1 AND d.id>?2 AND d.id<=?5
 AND d.recovery_task_id=0 AND d.state IN ('queued','checking','importing','retry_wait') AND d.manual_action=''
 AND (d.next_retry_at IS NULL OR d.next_retry_at<=?3)
 AND NOT EXISTS (SELECT 1 FROM account_deliveries newer
   WHERE newer.account_id=d.account_id AND newer.id>d.id AND newer.destination_key=d.destination_key)
 ORDER BY d.id LIMIT ?4`, destination, after, now.UnixMilli(), limit, ceiling)
}

func (s *Store) ListLegacyDeliveryWork(ctx context.Context, destination string, cleanup bool, after, ceiling int64, limit int) ([]Sub2Import, error) {
	if limit < 1 || limit > 100 {
		limit = 32
	}
	condition := `i.state='queued' AND NOT EXISTS(SELECT 1 FROM account_deliveries d WHERE d.account_id=i.account_id AND d.destination_key=i.destination_key)`
	if cleanup {
		condition = `i.state='cleanup_pending' AND i.updated_at<=?5`
	}
	args := []any{destination, after, limit, ceiling}
	if cleanup {
		args = append(args, time.Now().Add(-30*time.Second).Unix())
	}
	rows, err := s.db.QueryContext(ctx, sub2ImportSelect+` WHERE i.destination_key=?1 AND i.id>?2 AND i.id<=?4 AND `+condition+` ORDER BY i.id LIMIT ?3`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Sub2Import, 0)
	for rows.Next() {
		item, err := scanSub2Import(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) DeliveryWorkHighWatermark(ctx context.Context, destination string, delivery bool) (int64, error) {
	query := `SELECT COALESCE(MAX(id),0) FROM sub2_imports WHERE destination_key=?`
	if delivery {
		query = `SELECT COALESCE(MAX(id),0) FROM account_deliveries WHERE destination_key=?`
	}
	var id int64
	err := s.db.QueryRowContext(ctx, query, destination).Scan(&id)
	return id, err
}
