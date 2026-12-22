package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const PlusActivationModel = "gpt-6-luna"

func (s *Store) migratePlusActivation() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`
 CREATE INDEX IF NOT EXISTS plus_activation_workspace ON accounts(lower(trim(chatgpt_account_id)));
 CREATE TABLE IF NOT EXISTS plus_activation_settings(
 destination TEXT PRIMARY KEY, enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)), revision INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS plus_activation_overrides(
 destination TEXT NOT NULL,account_id INTEGER NOT NULL,mode TEXT NOT NULL CHECK(mode IN ('exclude','scheduled_only')),
 PRIMARY KEY(destination,account_id));
 CREATE TABLE IF NOT EXISTS plus_activation_targets(
 destination TEXT NOT NULL,account_id INTEGER NOT NULL,remote_id INTEGER NOT NULL,operation_id TEXT NOT NULL,
 identity_key TEXT NOT NULL,credential_version INTEGER NOT NULL,allow_paused INTEGER NOT NULL DEFAULT 0,
 paused INTEGER,phase TEXT NOT NULL DEFAULT 'due',reason TEXT NOT NULL DEFAULT '',egress TEXT NOT NULL DEFAULT 'unknown',
 observed_ms INTEGER NOT NULL DEFAULT 0,next_check_ms INTEGER NOT NULL,reset_ms INTEGER NOT NULL DEFAULT 0,
 sample BLOB,checks INTEGER NOT NULL DEFAULT 0,lease_owner TEXT NOT NULL DEFAULT '',lease_until_ms INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(destination,account_id));
 CREATE INDEX IF NOT EXISTS plus_activation_due ON plus_activation_targets(destination,next_check_ms,account_id);
 CREATE TABLE IF NOT EXISTS plus_activation_cycles(
 identity_key TEXT NOT NULL,cycle_key INTEGER NOT NULL,destination TEXT NOT NULL,account_id INTEGER NOT NULL,
 started_ms INTEGER NOT NULL,intent_ms INTEGER NOT NULL DEFAULT 0,probe_result TEXT NOT NULL DEFAULT '',
 outcome TEXT NOT NULL,confirmed_ms INTEGER NOT NULL DEFAULT 0,observed_reset_ms INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(identity_key,cycle_key));
 CREATE INDEX IF NOT EXISTS plus_activation_daily ON plus_activation_cycles(destination,started_ms);
 CREATE TABLE IF NOT EXISTS plus_activation_events(
 id INTEGER PRIMARY KEY AUTOINCREMENT,destination TEXT NOT NULL,at_ms INTEGER NOT NULL,kind TEXT NOT NULL,
 account_id INTEGER NOT NULL,actor TEXT NOT NULL,identity_key TEXT,cycle_key INTEGER,reason TEXT,day TEXT);
 CREATE UNIQUE INDEX IF NOT EXISTS plus_activation_skip ON plus_activation_events(destination,day,identity_key,cycle_key,reason) WHERE kind='skip';
 `)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// Targets are revocable. A cycle survives account removal, re-import and restart.
// cycle_key=0 represents the first window without a known preceding reset.
type PlusActivation struct {
	Destination, OperationID, Phase, Reason, Egress, Outcome, ProbeResult                           string
	AccountID, RemoteID, CredentialVersion, NextCheckMS, ResetMS, IntentMS, ConfirmedMS, ObservedMS int64
	AllowPaused                                                                                     bool
	Paused                                                                                          *bool
	Checks                                                                                          int
	Sample                                                                                          []byte
	identity, owner, bindingVersion                                                                 string
	cycle, revision, latestRecovery                                                                 int64
}

type activationBinding struct {
	account, remote, credential, importID int64
	operation, identity, version          string
	active, excluded                      bool
}

func activationHash(parts ...any) string {
	h := sha256.New()
	for _, p := range parts {
		v := fmt.Sprint(p)
		fmt.Fprintf(h, "%d:%s", len(v), v)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func PlusActivationScope(dest string) string { return activationHash("activation", dest) }

// The scope and the local/remote identity must agree. Never infer Plus from
// the more permissive paid-plan predicate used by delivery.
const activationBindingSQL = `SELECT a.id,i.id,i.sub2_account_id,i.operation_id,lower(trim(a.chatgpt_account_id)),
 coalesce((SELECT max(l.id) FROM login_attempts l WHERE l.account_id=a.id AND l.status='success'),0),
 i.credential_version,coalesce(i.linked_remote_operation,''),a.status
 FROM sub2_imports i JOIN accounts a ON a.id=i.account_id
 WHERE i.destination_key=? AND i.state='imported' AND i.sub2_account_id>0 AND i.operation_id<>''
 AND a.sub2_policy='eligible' AND lower(trim(a.plan_type))='plus' AND trim(a.chatgpt_account_id)<>''
 AND a.status IN ('active','running')
 AND NOT EXISTS(SELECT 1 FROM accounts x CROSS JOIN sub2_imports y ON y.account_id=x.id
 WHERE lower(trim(x.chatgpt_account_id))=lower(trim(a.chatgpt_account_id)) AND x.id<>a.id AND y.destination_key=i.destination_key AND y.state='imported')
 AND NOT EXISTS(SELECT 1 FROM sub2_imports j WHERE j.destination_key=i.destination_key AND j.sub2_account_id=i.sub2_account_id AND j.id<>i.id AND j.state='imported')`

func scanActivationBinding(row scanner, dest string) (activationBinding, error) {
	var b activationBinding
	var workspace, marker, status string
	var importVersion int64
	if err := row.Scan(&b.account, &b.importID, &b.remote, &b.operation, &workspace, &b.credential, &importVersion, &marker, &status); err != nil {
		return b, err
	}
	b.identity = activationHash("plus-workspace", workspace)
	b.version = activationHash(dest, b.account, b.importID, b.remote, b.operation, b.identity, b.credential, importVersion, marker)
	b.active = status == "active"
	return b, nil
}
func activationBindingFor(ctx context.Context, tx *sql.Tx, dest string, id int64) (activationBinding, error) {
	return scanActivationBinding(tx.QueryRowContext(ctx, activationBindingSQL+" AND a.id=?", dest, id), dest)
}
func (t *PlusActivation) matches(b activationBinding) bool {
	return t.AccountID == b.account && t.RemoteID == b.remote && t.OperationID == b.operation && t.identity == b.identity
}

func activationEvent(ctx context.Context, tx *sql.Tx, dest string, now time.Time, kind string, id int64, actor string) error {
	r, err := tx.ExecContext(ctx, `INSERT INTO plus_activation_events(destination,at_ms,kind,account_id,actor) VALUES(?,?,?,?,?)`, dest, now.UnixMilli(), kind, id, actor)
	if err != nil {
		return err
	}
	rev, err := r.LastInsertId()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE plus_activation_settings SET revision=? WHERE destination=?", rev, dest)
	return err
}

func activationDay(now time.Time) string {
	return now.In(time.FixedZone("CST", 8*3600)).Format(time.DateOnly)
}

const activationColumns = `account_id,remote_id,operation_id,identity_key,credential_version,allow_paused,paused,phase,reason,egress,observed_ms,next_check_ms,reset_ms,sample,checks`

func (t *PlusActivation) scan(row scanner) error {
	return row.Scan(&t.AccountID, &t.RemoteID, &t.OperationID, &t.identity, &t.CredentialVersion, &t.AllowPaused, &t.Paused, &t.Phase, &t.Reason, &t.Egress, &t.ObservedMS, &t.NextCheckMS, &t.ResetMS, &t.Sample, &t.Checks)
}

const latestActivationRecovery = `COALESCE((SELECT MAX(latest.id) FROM account_recovery_tasks latest
 WHERE latest.account_id=?1` + latestRecheckDestination + `),0)`

func (s *Store) ClaimPlusActivation(ctx context.Context, dest string, now time.Time) (*PlusActivation, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for {
		t := &PlusActivation{Destination: dest, owner: rand.Text()}
		err = t.scan(tx.QueryRowContext(ctx, `UPDATE plus_activation_targets SET lease_owner=?,lease_until_ms=?
   WHERE rowid=(SELECT rowid FROM plus_activation_targets WHERE destination=? AND next_check_ms>0 AND next_check_ms<=? AND lease_until_ms<=?
   AND EXISTS(SELECT 1 FROM plus_activation_settings WHERE destination=? AND enabled=1)
   ORDER BY next_check_ms,account_id LIMIT 1) RETURNING `+activationColumns, t.owner, now.Add(5*time.Minute).UnixMilli(), dest, now.UnixMilli(), now.UnixMilli(), dest))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, tx.Commit()
		}
		if err != nil {
			return nil, err
		}
		b, e := activationBindingFor(ctx, tx, dest, t.AccountID)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
		if !t.matches(b) {
			if err = removeActivation(ctx, tx, dest, t.AccountID, now); err != nil {
				return nil, err
			}
			continue
		}
		if !b.active {
			_, err = tx.ExecContext(ctx, `UPDATE plus_activation_targets SET phase='blocked',reason='busy',lease_owner='',lease_until_ms=0,next_check_ms=? WHERE destination=? AND account_id=?`, now.Add(time.Minute).UnixMilli(), dest, t.AccountID)
			if err != nil {
				return nil, err
			}
			continue
		}
		if t.CredentialVersion != b.credential {
			t.CredentialVersion = b.credential
			t.Sample = nil
		}
		t.bindingVersion = b.version
		if err = tx.QueryRowContext(ctx, `SELECT revision,`+latestActivationRecovery+` FROM plus_activation_settings WHERE destination=?`, t.AccountID, dest, dest, dest).Scan(&t.revision, &t.latestRecovery); err != nil {
			return nil, err
		}
		var reset int64
		err = tx.QueryRowContext(ctx, `SELECT cycle_key,intent_ms,probe_result,outcome,observed_reset_ms FROM plus_activation_cycles WHERE identity_key=? ORDER BY cycle_key DESC LIMIT 1`, t.identity).Scan(&t.cycle, &t.IntentMS, &t.ProbeResult, &t.Outcome, &reset)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if reset > 0 {
			t.cycle = reset
			t.IntentMS = 0
			t.ProbeResult = ""
			t.Outcome = ""
			if reset > now.UnixMilli() {
				_, err = tx.ExecContext(ctx, `UPDATE plus_activation_targets SET phase='waiting',reason='',reset_ms=?,next_check_ms=?,lease_owner='',lease_until_ms=0,sample=NULL WHERE destination=? AND account_id=?`, reset, reset, dest, t.AccountID)
				if err != nil {
					return nil, err
				}
				continue
			}
		}
		if t.IntentMS > 0 {
			t.Phase = "verifying"
		}
		t.Paused = nil
		return t, tx.Commit()
	}
}

func removeActivation(ctx context.Context, tx *sql.Tx, dest string, id int64, now time.Time) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM plus_activation_targets WHERE destination=? AND account_id=?", dest, id); err != nil {
		return err
	}
	return activationEvent(ctx, tx, dest, now, "binding_changed", id, "system")
}

func activationCurrent(ctx context.Context, tx *sql.Tx, t *PlusActivation) (bool, error) {
	b, err := activationBindingFor(ctx, tx, t.Destination, t.AccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !b.active || !t.matches(b) || b.version != t.bindingVersion {
		return false, nil
	}
	// Respect existing ownership and pending inspection writes, independently
	// of whether the recovery scheduler itself is running.
	allowed, _, err := inspectionBindingActionAllowed(ctx, tx, Sub2Import{ID: b.importID, DestinationKey: t.Destination, Sub2AccountID: b.remote, AccountID: b.account, OperationID: b.operation})
	if !allowed || err != nil {
		return false, err
	}
	var ok bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plus_activation_targets t JOIN plus_activation_settings s USING(destination)
 WHERE t.destination=? AND t.account_id=? AND t.lease_owner=? AND s.enabled=1 AND s.revision=?
 AND NOT EXISTS(SELECT 1 FROM account_lifecycle_events e WHERE e.account_id=t.account_id AND e.source='workspace_issue' AND e.source_credential_version=?))`, t.Destination, t.AccountID, t.owner, t.revision, b.credential).Scan(&ok)
	return ok, err
}

func (s *Store) CurrentPlusActivation(ctx context.Context, t *PlusActivation) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	return activationCurrent(ctx, tx, t)
}

// A running check owns the account. A pending recheck owns it only while
// its parent is still the latest completed task for this destination.
func activationReady(ctx context.Context, tx *sql.Tx, t *PlusActivation, now time.Time, recovery bool) (bool, error) {
	ok, err := activationCurrent(ctx, tx, t)
	if !ok || err != nil {
		return false, err
	}
	var busy bool
	err = tx.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM account_deliveries WHERE account_id=?1 AND state IN ('queued','checking','importing','retry_wait')) OR
 EXISTS(SELECT 1 FROM account_checks WHERE account_id=?1 AND state IN ('queued','running')) OR
 EXISTS(SELECT 1 FROM account_recovery_tasks WHERE account_id=?1 AND state IN ('queued','validating','disabling_schedule','logging_in','login_succeeded','identity_verified','refreshing_credentials','applying_credentials','credentials_applied','enabling_schedule')) OR
 EXISTS(SELECT 1 FROM account_recovery_rechecks r JOIN account_recovery_tasks a ON a.id=r.task_id
 WHERE a.account_id=?1 AND (r.state='checking' OR (r.task_id=?2 AND a.state='completed' AND r.state='pending'))) OR
 NOT EXISTS(SELECT 1 FROM plus_activation_targets WHERE account_id=?1 AND destination=?3 AND lease_until_ms>?4) OR
 (?5 AND EXISTS(SELECT 1 FROM account_recovery_tasks a LEFT JOIN account_recovery_rechecks r ON r.task_id=a.id
 WHERE a.id=?2 AND (a.state<>'completed' OR a.retry_action<>'' OR r.state='requires_action'))) OR
 ?2<>`+latestActivationRecovery, t.AccountID, t.latestRecovery, t.Destination, now.UnixMilli(), recovery, t.Destination, t.Destination).Scan(&busy)
	return !busy, err
}

// QueuePlusActivationRecovery hands a confirmed pre-dispatch 401 to the
// existing recovery worker. The quota read is evidence, not a model check.
func (s *Store) QueuePlusActivationRecovery(ctx context.Context, t *PlusActivation, b Sub2Import, now time.Time) (bool, error) {
	if t.IntentMS != 0 || t.Paused == nil || *t.Paused || t.CredentialVersion <= 0 || b.ObservedRemoteOperation == nil {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if ok, err := activationReady(ctx, tx, t, now, true); !ok || err != nil {
		return false, err
	}
	snapshot, err := freezeRecoveryBinding(ctx, tx, t.AccountID, t.RemoteID, t.Destination, &b)
	if err != nil {
		return false, err
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO account_recovery_tasks
 (account_id,source_credential_attempt_id,sub2_account_id,original_schedulable,destination_key,state,created_at,updated_at,binding_snapshot)
 VALUES(?,?,?,1,?,'queued',?,?,?) RETURNING id`, t.AccountID, t.CredentialVersion, t.RemoteID, t.Destination, now.UnixMilli(), now.UnixMilli(), snapshot).Scan(&id)
	if err != nil {
		return false, err
	}
	if err = attachInspectionRecoveryTx(ctx, tx, id); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) BeginPlusActivation(ctx context.Context, t *PlusActivation, now time.Time) (bool, error) {
	if t.IntentMS > 0 {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if ok, err := activationReady(ctx, tx, t, now, false); !ok || err != nil {
		return false, err
	}
	r, err := tx.ExecContext(ctx, `INSERT INTO plus_activation_cycles(identity_key,cycle_key,destination,account_id,started_ms,intent_ms,outcome)
 SELECT ?,?,?,?,?,?,'pending' WHERE NOT EXISTS(SELECT 1 FROM plus_activation_cycles WHERE identity_key=? AND (cycle_key>=? OR observed_reset_ms>?))
 ON CONFLICT DO NOTHING`, t.identity, t.cycle, t.Destination, t.AccountID, now.UnixMilli(), now.UnixMilli(), t.identity, t.cycle, t.cycle)
	if err != nil {
		return false, err
	}
	if n, err := r.RowsAffected(); n != 1 || err != nil {
		return false, err
	}
	r, err = tx.ExecContext(ctx, `UPDATE plus_activation_targets SET phase='sending',sample=NULL,checks=0,reason='' WHERE destination=? AND account_id=? AND lease_owner=? AND lease_until_ms>?`, t.Destination, t.AccountID, t.owner, now.UnixMilli())
	if err != nil {
		return false, err
	}
	if n, err := r.RowsAffected(); n != 1 || err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	t.IntentMS = now.UnixMilli()
	t.Phase = "sending"
	t.Outcome = "pending"
	t.Sample = nil
	t.Checks = 0
	return true, nil
}

// Finish updates only the owner of this lease. An abandoned sending record
// has a durable intent and will be verified, never submitted a second time.
func (s *Store) FinishPlusActivation(ctx context.Context, t *PlusActivation, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owned bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plus_activation_targets WHERE destination=? AND account_id=? AND lease_owner=?)`, t.Destination, t.AccountID, t.owner).Scan(&owned)
	if err != nil || !owned {
		return err
	}
	b, err := activationBindingFor(ctx, tx, t.Destination, t.AccountID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !t.matches(b) {
		if err = removeActivation(ctx, tx, t.Destination, t.AccountID, now); err != nil {
			return err
		}
		return tx.Commit()
	}
	if b.version != t.bindingVersion {
		_, err = tx.ExecContext(ctx, `UPDATE plus_activation_targets SET lease_owner='',lease_until_ms=0,sample=NULL,next_check_ms=? WHERE destination=? AND account_id=?`, now.Add(time.Minute).UnixMilli(), t.Destination, t.AccountID)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	// A remote mismatch is never eligible. Keep the diagnostic and back off
	// so automatic enrollment does not recreate this target on every scan.
	if t.Phase == "excluded" {
		t.Phase = "blocked"
		t.Sample = nil
		t.NextCheckMS = now.Add(5 * time.Minute).UnixMilli()
	}
	reset := int64(0)
	if t.Phase == "waiting" && t.ResetMS > now.UnixMilli() {
		reset = t.ResetMS
		t.NextCheckMS = reset
		t.Sample = nil
		t.Checks = 0
	}
	if t.IntentMS > 0 {
		switch t.Outcome {
		case "confirmed", "uncertain_active", "failed":
		default:
			t.Outcome = "pending"
		}
		_, err = tx.ExecContext(ctx, `UPDATE plus_activation_cycles SET outcome=?,probe_result=?,confirmed_ms=?,observed_reset_ms=?
   WHERE identity_key=? AND cycle_key=? AND intent_ms=? AND observed_reset_ms=0`, t.Outcome, t.ProbeResult, t.ConfirmedMS, reset, t.identity, t.cycle, t.IntentMS)
	} else if reset > 0 {
		_, err = tx.ExecContext(ctx, `INSERT INTO plus_activation_cycles(identity_key,cycle_key,destination,account_id,started_ms,outcome,observed_reset_ms)
   VALUES(?,?,?,?,?,'already_active',?) ON CONFLICT DO NOTHING`, t.identity, t.cycle, t.Destination, t.AccountID, now.UnixMilli(), reset)
	}
	if err != nil {
		return err
	}
	if t.Phase == "review" {
		t.NextCheckMS = 0
	} else if t.NextCheckMS <= now.UnixMilli() {
		t.NextCheckMS = now.Add(time.Minute).UnixMilli()
	}
	if t.Phase == "blocked" && t.Reason != "" {
		_, err = tx.ExecContext(ctx, `INSERT INTO plus_activation_events(destination,at_ms,kind,account_id,actor,identity_key,cycle_key,reason,day)
   VALUES(?,?,'skip',?,'system',?,?,?,?) ON CONFLICT DO NOTHING`, t.Destination, now.UnixMilli(), t.AccountID, t.identity, t.cycle, t.Reason, activationDay(now))
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE plus_activation_targets SET credential_version=?,phase=?,reason=?,egress=?,observed_ms=?,next_check_ms=?,
  reset_ms=?,sample=?,checks=?,paused=coalesce(?,paused),lease_owner='',lease_until_ms=0
  WHERE destination=? AND account_id=? AND lease_owner=?`, t.CredentialVersion, t.Phase, t.Reason, t.Egress, t.ObservedMS, t.NextCheckMS,
		reset, t.Sample, t.Checks, t.Paused, t.Destination, t.AccountID, t.owner)
	if err != nil {
		return err
	}
	return tx.Commit()
}
