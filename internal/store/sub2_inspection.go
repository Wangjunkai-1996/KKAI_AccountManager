package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// InspectionInventory contains only administrator-visible IDs and classifications.
// The most recent attempt and the most recent complete inventory have distinct clocks.
type InspectionInventory struct {
	Destination                           string
	Instance                              string
	ObservedAt                            time.Time
	Complete                              bool
	RemoteIDs, ErrorIDs                   []int64
	Findings                              []InspectionFinding
	UnresolvedWrites                      []InspectionFinding
	RetirementHistory                     []InspectionFinding
	RecoveryHistory                       []InspectionFinding
	FailureCode                           string
	AttemptSeq, CompleteSeq               int64
	LastCompleteAt                        *time.Time
	LastCompleteInstance                  string
	LastCompleteIDs, LastCompleteErrorIDs []int64
}

type InspectionFinding struct {
	ID, AccountID, RemoteID, SourceVersion, Generation int64
	Destination, Category                              string
	NextRetryAt                                        *time.Time
	RetryCount                                         int
	OwnerTaskID, ClaimVersion                          int64
	OperationState, TaskState                          string
	Binding                                            *Sub2Import
	TargetWorkspace, State, Reason                     string
	ObservationReason, CleanupState, CleanupReason     string
	ImageState, ImageReason                            string
	Current                                            bool
	RecoveryVerified                                   bool
	Independent                                        bool
	FirstSeen, LastSeen                                time.Time
}

var ErrInspectionStale = errors.New("inspection observation was superseded")
var inspectionCode = regexp.MustCompile("^[a-z][a-z0-9_]{0,63}$")

func (s *Store) migrateSub2Inspection() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(inspectionSchema + inspectionRetirementSchema); err != nil {
		return err
	}
	var schema string
	if err = tx.QueryRow("SELECT sql FROM sqlite_schema WHERE name='sub2_inspection_scope'").Scan(&schema); err != nil {
		return err
	}
	if !strings.Contains(schema, "'auto'") {
		if _, err = tx.Exec(`ALTER TABLE sub2_inspection_scope RENAME TO sub2_inspection_scope_previous;` + inspectionScopeSchema + `
 INSERT INTO sub2_inspection_scope(destination,mode,category,remote_id)
 SELECT destination,mode,category,remote_id FROM sub2_inspection_scope_previous;
 DROP TABLE sub2_inspection_scope_previous;`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const inspectionScopeSchema = `CREATE TABLE IF NOT EXISTS sub2_inspection_scope (
 destination TEXT PRIMARY KEY, mode TEXT NOT NULL CHECK(mode IN ('observe','pilot','category','auto')), category TEXT NOT NULL, remote_id INTEGER NOT NULL
);`

const inspectionSchema = `
CREATE TABLE IF NOT EXISTS recovery_settings (id INTEGER PRIMARY KEY CHECK(id=1), enabled INTEGER NOT NULL CHECK(enabled IN (0,1)));
CREATE TABLE IF NOT EXISTS sub2_inspection_inventory (
 destination TEXT PRIMARY KEY, instance TEXT NOT NULL, attempted_at INTEGER NOT NULL,
 complete INTEGER NOT NULL, failure_code TEXT NOT NULL, remote_ids TEXT NOT NULL, error_ids TEXT NOT NULL,
 attempt_seq INTEGER NOT NULL DEFAULT 1, complete_seq INTEGER NOT NULL DEFAULT 0, last_complete_at INTEGER, last_complete_ids TEXT, last_complete_error_ids TEXT, last_complete_instance TEXT
);
CREATE TABLE IF NOT EXISTS sub2_inspection_findings (
 id INTEGER PRIMARY KEY AUTOINCREMENT, destination TEXT NOT NULL, remote_id INTEGER NOT NULL,
 generation INTEGER NOT NULL, current INTEGER NOT NULL CHECK(current IN (0,1)),
 account_id INTEGER NOT NULL, source_version INTEGER NOT NULL, binding_id INTEGER NOT NULL,
 operation TEXT NOT NULL, binding_version INTEGER NOT NULL, binding_state TEXT NOT NULL, acknowledged INTEGER NOT NULL, linked_marker TEXT,
 target_workspace TEXT NOT NULL, independent INTEGER NOT NULL CHECK(independent IN (0,1)),
 category TEXT NOT NULL, task_state TEXT NOT NULL, task_reason TEXT NOT NULL DEFAULT '', operation_state TEXT NOT NULL DEFAULT '',
 next_retry_at INTEGER, retries INTEGER NOT NULL DEFAULT 0, owner_task_id INTEGER NOT NULL DEFAULT 0, claim_version INTEGER NOT NULL DEFAULT 0,
 state TEXT NOT NULL, reason TEXT NOT NULL, first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL,
 UNIQUE(destination,remote_id,generation)
);
CREATE UNIQUE INDEX IF NOT EXISTS inspection_current ON sub2_inspection_findings(destination,remote_id) WHERE current=1;
CREATE INDEX IF NOT EXISTS inspection_binding_scope ON sub2_inspection_findings(destination,remote_id,account_id,binding_id,operation,id) WHERE independent=1;
CREATE INDEX IF NOT EXISTS inspection_due ON sub2_inspection_findings(destination,task_state,next_retry_at,id) WHERE current=1;
` + inspectionScopeSchema + `
UPDATE sub2_inspection_findings SET task_state='pending',claim_version=claim_version+1
 WHERE current=1 AND task_state='running' AND operation_state='';`

// Existing cleanup queries use i as their sub2_imports alias. A healthy observation
// or a routine credential rotation does not relinquish this exact binding's scope.
const inspectionScopeMatch = `f.independent=1 AND f.destination=i.destination_key AND f.remote_id=i.sub2_account_id
 AND f.account_id=i.account_id AND f.binding_id=i.id AND f.operation=i.operation_id`
const inspectionIndependentBindingSQL = `EXISTS(SELECT 1 FROM sub2_inspection_findings f WHERE ` + inspectionScopeMatch + `)`

func (s *Store) GetInspectionBindingScope(ctx context.Context, b Sub2Import) (string, bool, error) {
	return getInspectionBindingScope(ctx, s.db, b)
}

func getInspectionBindingScope(ctx context.Context, q recoveryBindingReader, b Sub2Import) (string, bool, error) {
	var scope string
	var distinct int
	err := q.QueryRowContext(ctx, `SELECT COALESCE(MIN(f.target_workspace),''), COUNT(DISTINCT f.target_workspace) FROM sub2_imports i
 JOIN sub2_inspection_findings f ON `+inspectionScopeMatch+`
 WHERE i.id=? AND i.destination_key=? AND i.sub2_account_id=? AND i.account_id=? AND i.operation_id=?`, b.ID, b.DestinationKey, b.Sub2AccountID, b.AccountID, b.OperationID).Scan(&scope, &distinct)
	if err != nil {
		return "", false, err
	}
	if distinct > 1 {
		return "", true, ErrRecoveryBindingChanged
	}
	return scope, distinct == 1, nil
}

func inspectionIDs(values []int64) ([]int64, error) {
	ids := append([]int64{}, values...)
	slices.Sort(ids)
	for i, id := range ids {
		if id <= 0 || i > 0 && ids[i-1] == id {
			return nil, errors.New("invalid or duplicate inventory ID")
		}
	}
	return ids, nil
}

func validateInspectionFinding(destination string, f InspectionFinding) error {
	if f.AccountID < 0 || f.SourceVersion < 0 || !inspectionCode.MatchString(f.State) || !inspectionCode.MatchString(f.Reason) {
		return errors.New("invalid inspection finding")
	}
	if b := f.Binding; b != nil {
		if b.ID <= 0 || b.CredentialVersion < 0 || b.DestinationKey != destination || b.AccountID != f.AccountID || b.Sub2AccountID != f.RemoteID || b.OperationID == "" || b.AccountID <= 0 {
			return errors.New("inspection binding coordinates do not match")
		}
	}
	if f.Independent && (f.Binding == nil || strings.TrimSpace(f.TargetWorkspace) == "") {
		return errors.New("independent inspection requires a workspace and binding")
	}
	return nil
}

// InspectionInventorySequence reads the page fence without loading findings or ID sets.
func (s *Store) InspectionInventorySequence(ctx context.Context, destination string) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, "SELECT attempt_seq FROM sub2_inspection_inventory WHERE destination=?", destination).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return seq, err
}

// RecordInspectionInventory retains the full-input contract for callers supplying
// all observations. Remote page readers must instead use RecordInspectionPage.
func (s *Store) RecordInspectionInventory(ctx context.Context, snap InspectionInventory) error {
	_, err := s.recordInspectionPage(ctx, snap, snap.ErrorIDs, nil)
	return err
}

// RecordInspectionPage publishes cumulative IDs but only refreshes this page's
// findings. The expected sequence fences observations made before a new recheck.
func (s *Store) RecordInspectionPage(ctx context.Context, snap InspectionInventory, pageErrorIDs []int64, expectedSeq int64) (int64, error) {
	if expectedSeq < 0 {
		return 0, errors.New("invalid inspection sequence")
	}
	return s.recordInspectionPage(ctx, snap, pageErrorIDs, &expectedSeq)
}

func (s *Store) recordInspectionPage(ctx context.Context, snap InspectionInventory, pageErrorIDs []int64, expectedSeq *int64) (int64, error) {
	if strings.TrimSpace(snap.Destination) == "" || strings.TrimSpace(snap.Instance) == "" || snap.ObservedAt.IsZero() ||
		snap.Complete && snap.FailureCode != "" || snap.FailureCode != "" && !inspectionCode.MatchString(snap.FailureCode) {
		return 0, errors.New("invalid inspection inventory")
	}
	ids, err := inspectionIDs(snap.RemoteIDs)
	if err != nil {
		return 0, err
	}
	problems, err := inspectionIDs(snap.ErrorIDs)
	if err != nil {
		return 0, err
	}
	for _, id := range problems {
		if _, ok := slices.BinarySearch(ids, id); !ok {
			return 0, errors.New("error ID missing from inventory")
		}
	}
	pageProblems, err := inspectionIDs(pageErrorIDs)
	if err != nil {
		return 0, err
	}
	for _, id := range pageProblems {
		if _, ok := slices.BinarySearch(problems, id); !ok {
			return 0, errors.New("page error missing from inventory")
		}
	}
	findings := make(map[int64]InspectionFinding, len(snap.Findings))
	for _, f := range snap.Findings {
		if _, ok := slices.BinarySearch(pageProblems, f.RemoteID); !ok {
			return 0, errors.New("finding is outside page errors")
		}
		if _, ok := findings[f.RemoteID]; ok {
			return 0, errors.New("duplicate finding")
		}
		if err := validateInspectionFinding(snap.Destination, f); err != nil {
			return 0, err
		}
		findings[f.RemoteID] = f
	}
	remoteJSON, err := json.Marshal(ids)
	if err != nil {
		return 0, err
	}
	errorsJSON, err := json.Marshal(problems)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stamp := snap.ObservedAt.UnixNano()
	args := []any{snap.Destination, snap.Instance, stamp, snap.Complete, snap.FailureCode, string(remoteJSON), string(errorsJSON)}
	query := `INSERT INTO sub2_inspection_inventory(destination,instance,attempted_at,complete,failure_code,remote_ids,error_ids,
 complete_seq,last_complete_at,last_complete_ids,last_complete_error_ids,last_complete_instance) VALUES(?1,?2,?3,?4,?5,?6,?7,?4,
 CASE WHEN ?4 THEN ?3 END,CASE WHEN ?4 THEN ?6 END,CASE WHEN ?4 THEN ?7 END,CASE WHEN ?4 THEN ?2 END)`
	if expectedSeq == nil {
		query += ` ON CONFLICT(destination) DO UPDATE SET attempt_seq=attempt_seq+1,complete_seq=CASE WHEN excluded.complete THEN attempt_seq+1 ELSE complete_seq END,instance=excluded.instance,attempted_at=excluded.attempted_at,complete=excluded.complete,
 failure_code=excluded.failure_code,remote_ids=excluded.remote_ids,error_ids=excluded.error_ids,
 last_complete_at=COALESCE(excluded.last_complete_at,last_complete_at),last_complete_ids=COALESCE(excluded.last_complete_ids,last_complete_ids),
 last_complete_error_ids=COALESCE(excluded.last_complete_error_ids,last_complete_error_ids),
 last_complete_instance=COALESCE(excluded.last_complete_instance,last_complete_instance) WHERE attempted_at<excluded.attempted_at`
	} else if *expectedSeq == 0 {
		query += ` ON CONFLICT(destination) DO NOTHING`
	} else {
		query = `UPDATE sub2_inspection_inventory SET attempt_seq=attempt_seq+1,
 complete_seq=CASE WHEN ?4 THEN attempt_seq+1 ELSE complete_seq END,instance=?2,attempted_at=?3,complete=?4,
 failure_code=?5,remote_ids=?6,error_ids=?7,
 last_complete_at=CASE WHEN ?4 THEN ?3 ELSE last_complete_at END,
 last_complete_ids=CASE WHEN ?4 THEN ?6 ELSE last_complete_ids END,
 last_complete_error_ids=CASE WHEN ?4 THEN ?7 ELSE last_complete_error_ids END,
 last_complete_instance=CASE WHEN ?4 THEN ?2 ELSE last_complete_instance END
 WHERE destination=?1 AND attempt_seq=?8 AND attempted_at<?3`
		args = append(args, *expectedSeq)
	}
	var seq int64
	if err = tx.QueryRowContext(ctx, query+" RETURNING attempt_seq", args...).Scan(&seq); errors.Is(err, sql.ErrNoRows) {
		return 0, ErrInspectionStale
	} else if err != nil {
		return 0, err
	}
	for _, id := range pageProblems {
		f, ok := findings[id]
		if !ok {
			f = InspectionFinding{RemoteID: id, State: "unverified", Reason: "detail_unavailable"}
		}
		if err := recordInspectionFinding(ctx, tx, snap.Destination, stamp, f); err != nil {
			return 0, err
		}
	}
	if snap.Complete {
		_, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET current=0,task_state=CASE WHEN task_state='running' AND operation_state='' THEN 'superseded' ELSE task_state END WHERE destination=? AND current=1
 AND remote_id NOT IN (SELECT value FROM json_each(?))`, snap.Destination, string(errorsJSON))
		if err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return seq, nil
}

const inspectionFindColumns = `id,remote_id,generation,account_id,source_version,binding_id,operation,binding_version,binding_state,acknowledged,linked_marker,
 target_workspace,independent,state,CASE WHEN task_reason<>'' THEN task_reason ELSE reason END,first_seen,last_seen,category,task_state,operation_state,next_retry_at,retries,owner_task_id,claim_version,reason,current`

func scanInspectionFinding(row scanner, destination string) (InspectionFinding, error) {
	var f InspectionFinding
	var b Sub2Import
	var first, last int64
	var retry sql.NullInt64
	f.Destination = destination
	err := row.Scan(&f.ID, &f.RemoteID, &f.Generation, &f.AccountID, &f.SourceVersion, &b.ID, &b.OperationID, &b.CredentialVersion, &b.State, &b.CreateAcknowledged, &b.LinkedRemoteOperation,
		&f.TargetWorkspace, &f.Independent, &f.State, &f.Reason, &first, &last, &f.Category, &f.TaskState, &f.OperationState, &retry, &f.RetryCount, &f.OwnerTaskID, &f.ClaimVersion, &f.ObservationReason, &f.Current)
	if err != nil {
		return f, err
	}
	if retry.Valid {
		at := time.UnixMilli(retry.Int64).UTC()
		f.NextRetryAt = &at
	}
	if b.ID > 0 {
		b.AccountID, b.Sub2AccountID, b.DestinationKey = f.AccountID, f.RemoteID, destination
		f.Binding = &b
	}
	f.FirstSeen, f.LastSeen = time.Unix(0, first).UTC(), time.Unix(0, last).UTC()
	return f, nil
}

func sameInspectionBinding(old, new *Sub2Import) bool {
	if old == nil || new == nil {
		return old == new
	}
	return old.State == new.State && old.CreateAcknowledged == new.CreateAcknowledged && recoveryBindingSnapshot(*old).matches(*new)
}

func recordInspectionFinding(ctx context.Context, tx *sql.Tx, destination string, stamp int64, f InspectionFinding) error {
	if f.Category == "" {
		f.Category = "unverified"
	}
	old, err := scanInspectionFinding(tx.QueryRowContext(ctx, `SELECT `+inspectionFindColumns+` FROM sub2_inspection_findings WHERE destination=? AND remote_id=? AND current=1`, destination, f.RemoteID), destination)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// An incomplete detail cannot prove that the original binding or workspace changed.
	if old.ID != 0 && f.State == "unverified" && f.Binding == nil {
		_, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET state=?,reason=?,last_seen=? WHERE id=?`, f.State, f.Reason, stamp, old.ID)
		return err
	}
	if old.ID != 0 && old.Category == "plus" && f.Category == "normal" && old.Binding != nil && f.Binding != nil && old.Binding.ID == f.Binding.ID && old.Binding.OperationID == f.Binding.OperationID && old.TargetWorkspace == f.TargetWorkspace {
		f.Category, f.State = "plus", "pending"
		if old.OwnerTaskID > 0 && old.SourceVersion != f.SourceVersion {
			var owned bool
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM account_recovery_tasks t
			 WHERE t.id=? AND t.account_id=? AND t.destination_key=? AND t.sub2_account_id=? AND t.result_credential_attempt_id=?
			  AND t.state<>'canceled')`, old.OwnerTaskID, f.AccountID, destination, f.RemoteID, f.SourceVersion).Scan(&owned)
			if err != nil {
				return err
			}
			if owned && sameInspectionBinding(old.Binding, f.Binding) {
				_, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET last_seen=? WHERE id=?`, stamp, old.ID)
				return err
			}
		}
	}
	if old.Binding != nil && f.Binding != nil && (f.Category == "free" || f.Category == "retire") && old.Binding.State == "imported" && f.Binding.State == "cleanup_pending" {
		// A cleanup intent changes its own binding state. Preserve its finding
		// only when every other frozen coordinate still matches.
		old.Binding.State = "cleanup_pending"
	}
	if old.ID != 0 && old.Category == f.Category && old.AccountID == f.AccountID && old.SourceVersion == f.SourceVersion && (f.Category != "retire" || old.ObservationReason == f.Reason) && sameInspectionBinding(old.Binding, f.Binding) && old.TargetWorkspace == f.TargetWorkspace {
		if f.Binding != nil && f.Binding.State == "cleanup_pending" {
			if _, err = tx.ExecContext(ctx, "UPDATE sub2_inspection_findings SET binding_state='cleanup_pending' WHERE id=?", old.ID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET state=?,reason=?,last_seen=?,independent=MAX(independent,?) WHERE id=?`, f.State, f.Reason, stamp, f.Independent, old.ID)
		return err
	}
	if old.ID != 0 {
		if _, err = tx.ExecContext(ctx, `UPDATE sub2_inspection_findings SET current=0,task_state=CASE WHEN task_state='running' AND operation_state='' THEN 'superseded' ELSE task_state END WHERE id=?`, old.ID); err != nil {
			return err
		}
	}
	var b Sub2Import
	if f.Binding != nil {
		b = *f.Binding
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO sub2_inspection_findings(destination,remote_id,generation,current,account_id,source_version,
 binding_id,operation,binding_version,linked_marker,target_workspace,independent,state,reason,first_seen,last_seen,category,task_state,binding_state,acknowledged)
 VALUES(?1,?2,(SELECT COALESCE(MAX(generation),0)+1 FROM sub2_inspection_findings WHERE destination=?1 AND remote_id=?2),
 1,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?13,?14,?11,?15,?16)`, destination, f.RemoteID, f.AccountID, f.SourceVersion, b.ID, b.OperationID, b.CredentialVersion, b.LinkedRemoteOperation, f.TargetWorkspace, f.Independent, f.State, f.Reason, stamp, f.Category, b.State, b.CreateAcknowledged)
	return err
}

func (s *Store) ListInspectionFindings(ctx context.Context, destination string) ([]InspectionFinding, error) {
	return listInspectionFindings(ctx, s.db, destination, "current=1")
}

func listInspectionFindings(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, destination, predicate string) ([]InspectionFinding, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+inspectionFindColumns+` FROM sub2_inspection_findings WHERE destination=? AND `+predicate+` ORDER BY remote_id,generation`, destination)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []InspectionFinding{}
	for rows.Next() {
		f, err := scanInspectionFinding(rows, destination)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) LastInspectionInventory(ctx context.Context, destination string) (InspectionInventory, error) {
	v := InspectionInventory{Destination: destination}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return v, err
	}
	defer tx.Rollback()
	var stamp int64
	var last sql.NullInt64
	var ids, problems string
	var lastIDs, lastProblems sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT instance,attempted_at,complete,failure_code,remote_ids,error_ids,attempt_seq,complete_seq,last_complete_at,last_complete_ids,last_complete_error_ids,COALESCE(last_complete_instance,'')
 FROM sub2_inspection_inventory WHERE destination=?`, destination).Scan(&v.Instance, &stamp, &v.Complete, &v.FailureCode, &ids, &problems, &v.AttemptSeq, &v.CompleteSeq, &last, &lastIDs, &lastProblems, &v.LastCompleteInstance)
	if err != nil {
		return v, err
	}
	v.ObservedAt = time.Unix(0, stamp).UTC()
	if last.Valid {
		at := time.Unix(0, last.Int64).UTC()
		v.LastCompleteAt = &at
	}
	for _, field := range []struct {
		raw string
		dst *[]int64
	}{{ids, &v.RemoteIDs}, {problems, &v.ErrorIDs}, {lastIDs.String, &v.LastCompleteIDs}, {lastProblems.String, &v.LastCompleteErrorIDs}} {
		if field.raw != "" {
			if err = json.Unmarshal([]byte(field.raw), field.dst); err != nil {
				return v, fmt.Errorf("decode stored inspection IDs: %w", err)
			}
		}
	}
	v.Findings, err = listInspectionFindings(ctx, tx, destination, "current=1")
	if err != nil {
		return v, err
	}
	v.UnresolvedWrites, err = listInspectionFindings(ctx, tx, destination, "operation_state IN ('unknown','dispatched')")
	if err != nil {
		return v, err
	}
	v.RetirementHistory, err = listInspectionFindings(ctx, tx, destination, "current=0 AND id IN (SELECT finding_id FROM sub2_inspection_retirements)")
	if err != nil {
		return v, err
	}
	v.RecoveryHistory, err = listInspectionFindings(ctx, tx, destination, `current=0 AND category='plus' AND owner_task_id>0
 AND id=(SELECT MAX(newer.id) FROM sub2_inspection_findings newer WHERE newer.destination=sub2_inspection_findings.destination AND newer.remote_id=sub2_inspection_findings.remote_id)
 AND remote_id IN (SELECT j.value FROM sub2_inspection_inventory v, json_each(v.remote_ids) j WHERE v.destination=sub2_inspection_findings.destination)`)
	if err != nil {
		return v, err
	}
	if len(v.RecoveryHistory) > 0 {
		rows, err := tx.QueryContext(ctx, inspectionVerifiedTargets, destination, time.Now().Add(-3*time.Minute).UnixNano())
		if err != nil {
			return v, err
		}
		verified := map[int64]bool{}
		for rows.Next() {
			var remote int64
			if err := rows.Scan(&remote); err != nil {
				rows.Close()
				return v, err
			}
			verified[remote] = true
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return v, err
		}
		for i := range v.RecoveryHistory {
			v.RecoveryHistory[i].RecoveryVerified = verified[v.RecoveryHistory[i].RemoteID]
		}
	}
	return v, s.inspectionDispositions(ctx, tx, &v)
}

// Read both uses in the inventory transaction. A completed cleanup remains
// visible even when its remote ID has disappeared from the current manifest.
func (s *Store) inspectionDispositions(ctx context.Context, tx *sql.Tx, v *InspectionInventory) error {
	cfg, err := s.imageSettings(ctx, tx)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT f.id, COALESCE(r.phase,''),COALESCE(r.reason,''),r.next_at,COALESCE(e.code,''),
 COALESCE(b.state,''),COALESCE(CASE WHEN b.intent_reason IN ('operator_pause','operator_remove') THEN b.intent_reason ELSE b.reason END,'')
 FROM sub2_inspection_findings f
 LEFT JOIN sub2_inspection_retirements r ON r.finding_id=f.id
 LEFT JOIN account_lifecycle_events e ON e.id=r.event_id
 LEFT JOIN image_bindings b ON b.auth_account_id=f.account_id AND b.source_instance=? AND b.target_instance=?
 WHERE f.destination=? AND f.category IN ('free','retire') AND (f.current=1 OR r.event_id IS NOT NULL)`, cfg.Source, cfg.Target, v.Destination)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := map[int64][]*InspectionFinding{}
	for _, group := range [][]InspectionFinding{v.Findings, v.RetirementHistory, v.UnresolvedWrites} {
		for i := range group {
			byID[group[i].ID] = append(byID[group[i].ID], &group[i])
		}
	}
	for rows.Next() {
		var id int64
		var cleanup, reason, decision, image, imageReason string
		var next sql.NullInt64
		if err := rows.Scan(&id, &cleanup, &reason, &next, &decision, &image, &imageReason); err != nil {
			return err
		}
		for _, f := range byID[id] {
			f.CleanupState, f.CleanupReason = cleanup, reason
			if decision != "" {
				f.ObservationReason = decision
			}
			if f.Category == "free" || image != "" {
				f.ImageState, f.ImageReason = image, imageReason
				if image == "" {
					f.ImageState = "unbound"
					if !cfg.Configured {
						f.ImageState = "unconfigured"
					}
				}
			}
			if next.Valid && next.Int64 > 0 {
				at := time.UnixMilli(next.Int64).UTC()
				f.NextRetryAt = &at
			}
		}
	}
	return rows.Err()
}
