package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrActivationConflict = errors.New("activation settings changed")

type ActivationTarget struct {
	AccountID      int64  `json:"account_id"`
	BindingVersion string `json:"binding_version"`
}
type ActivationChange struct {
	AccountID int64  `json:"account_id"`
	Result    string `json:"result"`
	Reason    string `json:"reason,omitempty"`
}

func activationSettings(ctx context.Context, tx *sql.Tx, dest string) (bool, int64, error) {
	var enabled bool
	var rev int64
	err := tx.QueryRowContext(ctx, "SELECT enabled,revision FROM plus_activation_settings WHERE destination=?", dest).Scan(&enabled, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return enabled, rev, err
}

func activationBindings(ctx context.Context, tx *sql.Tx, dest string) (map[int64]activationBinding, error) {
	bindings := map[int64]activationBinding{}
	rows, err := tx.QueryContext(ctx, activationBindingSQL, dest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		b, err := scanActivationBinding(rows, dest)
		if err != nil {
			return nil, err
		}
		bindings[b.account] = b
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT account_id FROM plus_activation_overrides WHERE destination=? AND mode='exclude'`, dest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		if b, ok := bindings[id]; ok {
			b.excluded = true
			bindings[id] = b
		}
	}
	return bindings, rows.Err()
}

// SyncPlusActivation runs only on a configured monitor. A saved stop survives
// restart. Explicit exceptions are tied to the local account, not a transient
// remote binding. Re-enrolling never resets a workspace's dispatch history.
func (s *Store) SyncPlusActivation(ctx context.Context, dest string, now time.Time) error {
	if dest == "" {
		return ErrActivationConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO plus_activation_settings(destination,enabled) VALUES(?,1) ON CONFLICT DO NOTHING`, dest)
	if err != nil {
		return err
	}
	created, err := result.RowsAffected()
	if err != nil {
		return err
	}
	bindings, err := activationBindings(ctx, tx, dest)
	if err != nil {
		return err
	}
	existing := map[int64]PlusActivation{}
	rows, err := tx.QueryContext(ctx, `SELECT account_id,remote_id,operation_id,identity_key FROM plus_activation_targets WHERE destination=?`, dest)
	if err != nil {
		return err
	}
	for rows.Next() {
		var t PlusActivation
		if err = rows.Scan(&t.AccountID, &t.RemoteID, &t.OperationID, &t.identity); err != nil {
			rows.Close()
			return err
		}
		existing[t.AccountID] = t
	}
	if err = rows.Close(); err != nil {
		return err
	}
	if err = rows.Err(); err != nil {
		return err
	}
	// Upgrade existing participants to the new default once. A later user
	// choice of scheduled-only remains in the overrides table.
	result, err = tx.ExecContext(ctx, `UPDATE plus_activation_targets SET allow_paused=1,next_check_ms=CASE WHEN reason='paused' THEN ? ELSE next_check_ms END
 WHERE destination=? AND allow_paused=0 AND NOT EXISTS(SELECT 1 FROM plus_activation_overrides o
 WHERE o.destination=plus_activation_targets.destination AND o.account_id=plus_activation_targets.account_id)`, now.UnixMilli(), dest)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	for _, b := range bindings {
		if !b.active || b.excluded {
			continue
		}
		t := existing[b.account]
		if t.matches(b) {
			continue
		}
		if err = addActivationTarget(ctx, tx, dest, b, now); err != nil {
			return err
		}
		changed++
	}
	if created+changed > 0 {
		if err = activationEvent(ctx, tx, dest, now, "sync_defaults", 0, "system"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func addActivationTarget(ctx context.Context, tx *sql.Tx, dest string, b activationBinding, now time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO plus_activation_targets(destination,account_id,remote_id,operation_id,identity_key,credential_version,next_check_ms,allow_paused)
 VALUES(?1,?2,?3,?4,?5,?6,?7,NOT EXISTS(SELECT 1 FROM plus_activation_overrides WHERE destination=?1 AND account_id=?2))`, dest, b.account, b.remote, b.operation, b.identity, b.credential, now.UnixMilli())
	return err
}

// A global stop deliberately does not depend on a current preview. Reopening
// always requires a fresh revision. No network calls in management transactions.
func (s *Store) ChangePlusActivation(ctx context.Context, dest, action string, expected int64, targets []ActivationTarget, now time.Time) (int64, []ActivationChange, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "INSERT INTO plus_activation_settings(destination) VALUES(?) ON CONFLICT DO NOTHING", dest); err != nil {
		return 0, nil, err
	}
	enabled, rev, err := activationSettings(ctx, tx, dest)
	if err != nil {
		return 0, nil, err
	}
	if action != "stop" && expected != rev {
		return 0, nil, ErrActivationConflict
	}
	var changes []ActivationChange
	switch action {
	case "stop", "enable":
		if enabled != (action == "enable") {
			if _, err = tx.ExecContext(ctx, "UPDATE plus_activation_settings SET enabled=? WHERE destination=?", !enabled, dest); err != nil {
				return 0, nil, err
			}
			if err = activationEvent(ctx, tx, dest, now, action, 0, "admin"); err != nil {
				return 0, nil, err
			}
		}
	case "include", "exclude", "allow_paused", "revoke_paused", "recheck":
		for _, input := range targets {
			result, err := changeActivationTarget(ctx, tx, dest, action, enabled, input, now)
			if err != nil {
				return 0, nil, err
			}
			changes = append(changes, result)
		}
	default:
		return 0, nil, ErrActivationConflict
	}
	_, rev, err = activationSettings(ctx, tx, dest)
	if err != nil {
		return 0, nil, err
	}
	return rev, changes, tx.Commit()
}

func changeActivationTarget(ctx context.Context, tx *sql.Tx, dest, action string, enabled bool, input ActivationTarget, now time.Time) (ActivationChange, error) {
	id := input.AccountID
	result := ActivationChange{AccountID: id, Result: "skipped", Reason: "binding_changed"}
	b, err := activationBindingFor(ctx, tx, dest, id)
	if errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	if b.version != input.BindingVersion {
		return result, nil
	}
	t := PlusActivation{}
	err = t.scan(tx.QueryRowContext(ctx, "SELECT "+activationColumns+" FROM plus_activation_targets WHERE destination=? AND account_id=?", dest, id))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return result, err
	}
	included := t.matches(b)
	if action != "include" && action != "exclude" && !included {
		return result, nil
	}
	if !b.active && action != "exclude" && action != "revoke_paused" {
		result.Reason = "busy"
		return result, nil
	}
	result = ActivationChange{AccountID: id, Result: "unchanged"}
	switch action {
	case "include":
		if included {
			return result, nil
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM plus_activation_overrides WHERE destination=? AND account_id=?", dest, id); err == nil {
			err = addActivationTarget(ctx, tx, dest, b, now)
		}
	case "exclude":
		r, e := tx.ExecContext(ctx, `INSERT INTO plus_activation_overrides(destination,account_id,mode) VALUES(?,?,'exclude') ON CONFLICT(destination,account_id) DO UPDATE SET mode='exclude' WHERE mode<>'exclude'`, dest, id)
		if e != nil {
			return result, e
		}
		if n, e := r.RowsAffected(); e != nil || n == 0 {
			return result, e
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM plus_activation_targets WHERE destination=? AND account_id=?", dest, id)
	case "allow_paused", "revoke_paused":
		grant := action == "allow_paused"
		if grant == t.AllowPaused {
			return result, nil
		}
		if grant {
			_, err = tx.ExecContext(ctx, "DELETE FROM plus_activation_overrides WHERE destination=? AND account_id=?", dest, id)
		} else {
			_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO plus_activation_overrides(destination,account_id,mode) VALUES(?,?,'scheduled_only')`, dest, id)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE plus_activation_targets SET allow_paused=?,next_check_ms=?,lease_owner='',lease_until_ms=0,sample=NULL WHERE destination=? AND account_id=?`, grant, now.UnixMilli(), dest, id)
		}
	case "recheck":
		if !enabled || t.Phase != "review" {
			result.Result = "skipped"
			result.Reason = "unconfirmed"
			return result, nil
		}
		r, e := tx.ExecContext(ctx, `UPDATE plus_activation_targets SET phase='verifying',next_check_ms=?,checks=0
   WHERE destination=? AND account_id=? AND EXISTS(SELECT 1 FROM plus_activation_cycles WHERE identity_key=? AND intent_ms>0 AND observed_reset_ms=0)`, now.UnixMilli(), dest, id, b.identity)
		if e != nil {
			return result, e
		}
		n, e := r.RowsAffected()
		if e != nil || n == 0 {
			return result, e
		}
	}
	if err != nil {
		return result, err
	}
	result.Result = "changed"
	return result, activationEvent(ctx, tx, dest, now, action, id, "admin")
}

func activationAt(ms int64) *time.Time {
	if ms <= 0 {
		return nil
	}
	v := time.UnixMilli(ms).UTC()
	return &v
}
func optionalActivation(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// Only allowlisted fields leave the store. In particular, do not serialize
// account details, the destination URL, the workspace key or quota samples.
func (s *Store) PlusActivationSnapshot(ctx context.Context, dest string, ids []int64, now time.Time) (map[string]any, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	enabled, rev, err := activationSettings(ctx, tx, dest)
	if err != nil {
		return nil, err
	}
	bindings, err := activationBindings(ctx, tx, dest)
	if err != nil {
		return nil, err
	}
	coverage := map[string]int{"bound_plus": len(bindings), "included": 0, "eligible": 0, "blocked": 0, "unknown": 0, "paused_without_grant": 0}
	items := make([]map[string]any, 0, len(ids))
	selected := make(map[int64]map[string]any, len(ids))
	for _, id := range ids {
		b := bindings[id]
		item := map[string]any{"account_id": id, "binding_version": optionalActivation(b.version), "included": false, "manually_excluded": b.excluded, "allow_paused": false, "phase": "excluded", "reason": nil, "egress": "unknown", "outcome": nil, "observed_at": nil, "reset_at": nil, "next_check_at": nil, "last_probe_at": nil, "confirmed_at": nil}
		if b.version == "" {
			item["reason"] = "binding_changed"
		}
		selected[id] = item
		items = append(items, item)
	}
	var oldest int64
	due := 0
	rows, err := tx.QueryContext(ctx, `SELECT t.account_id,t.remote_id,t.operation_id,t.identity_key,t.allow_paused,t.phase,t.reason,t.egress,t.observed_ms,t.next_check_ms,t.reset_ms,t.lease_until_ms,
 coalesce(c.outcome,''),coalesce(c.intent_ms,0),coalesce(c.confirmed_ms,0)
 FROM plus_activation_targets t LEFT JOIN plus_activation_cycles c ON c.rowid=(SELECT rowid FROM plus_activation_cycles WHERE identity_key=t.identity_key ORDER BY cycle_key DESC LIMIT 1)
 WHERE t.destination=?`, dest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t PlusActivation
		var leaseMS int64
		if err = rows.Scan(&t.AccountID, &t.RemoteID, &t.OperationID, &t.identity, &t.AllowPaused, &t.Phase, &t.Reason, &t.Egress, &t.ObservedMS, &t.NextCheckMS, &t.ResetMS, &leaseMS, &t.Outcome, &t.IntentMS, &t.ConfirmedMS); err != nil {
			return nil, err
		}
		b := bindings[t.AccountID]
		if !t.matches(b) {
			continue
		}
		coverage["included"]++
		switch {
		case !b.active:
			coverage["blocked"]++
		case t.Reason == "paused" && !t.AllowPaused:
			coverage["paused_without_grant"]++
		case t.Phase == "blocked":
			coverage["blocked"]++
		case t.ObservedMS == 0 || t.Phase == "review":
			coverage["unknown"]++
		default:
			coverage["eligible"]++
		}
		if enabled && t.NextCheckMS > 0 && t.NextCheckMS <= now.UnixMilli() && leaseMS <= now.UnixMilli() {
			due++
			if oldest == 0 || t.NextCheckMS < oldest {
				oldest = t.NextCheckMS
			}
			if t.Phase == "waiting" {
				t.Phase = "due"
			}
		}
		if item := selected[t.AccountID]; item != nil {
			item["included"] = true
			item["allow_paused"] = t.AllowPaused
			item["phase"] = t.Phase
			item["reason"] = optionalActivation(t.Reason)
			item["egress"] = t.Egress
			item["outcome"] = optionalActivation(t.Outcome)
			item["observed_at"] = activationAt(t.ObservedMS)
			item["reset_at"] = activationAt(t.ResetMS)
			item["next_check_at"] = activationAt(t.NextCheckMS)
			item["last_probe_at"] = activationAt(t.IntentMS)
			item["confirmed_at"] = activationAt(t.ConfirmedMS)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	runtime := map[string]any{"due": due, "oldest_due_seconds": nil}
	if oldest > 0 {
		runtime["oldest_due_seconds"] = (now.UnixMilli() - oldest) / 1000
	}
	today, err := activationStats(ctx, tx, dest, now)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"success": true, "as_of": now.UTC(), "scope": PlusActivationScope(dest),
		"settings": map[string]any{"enabled": enabled, "revision": rev, "model": PlusActivationModel, "weekly_stop_percent": 95, "auto_include": true, "default_allow_paused": true},
		"coverage": coverage, "today": today, "runtime": runtime}
	if len(ids) > 0 {
		result["items"] = items
	}
	return result, nil
}

func activationStats(ctx context.Context, tx *sql.Tx, dest string, now time.Time) (map[string]any, error) {
	day := activationDay(now)
	start, _ := time.Parse(time.DateOnly, day)
	start = start.Add(-8 * time.Hour)
	counts := map[string]int{"sent": 0, "confirmed": 0, "pending": 0, "failed": 0, "uncertain_active": 0, "already_active": 0}
	rows, err := tx.QueryContext(ctx, `SELECT outcome,COUNT(*) FROM plus_activation_cycles WHERE destination=? AND started_ms>=? AND started_ms<? GROUP BY outcome`, dest, start.UnixMilli(), start.Add(24*time.Hour).UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var outcome string
		var n int
		if err = rows.Scan(&outcome, &n); err != nil {
			return nil, err
		}
		counts[outcome] = n
		if outcome != "already_active" {
			counts["sent"] += n
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	skipped := map[string]int{}
	rows, err = tx.QueryContext(ctx, `SELECT reason,COUNT(*) FROM plus_activation_events WHERE destination=? AND day=? AND kind='skip' GROUP BY reason`, dest, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var reason string
		var n int
		if err = rows.Scan(&reason, &n); err != nil {
			return nil, err
		}
		skipped[reason] = n
	}
	result := map[string]any{"day": day, "skipped_by_reason": skipped}
	for k, v := range counts {
		result[k] = v
	}
	return result, rows.Err()
}
