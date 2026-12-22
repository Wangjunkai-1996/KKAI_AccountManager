package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

const activationDest = "activation-test"

func activationStore(t *testing.T, n int, now time.Time) (*Store, string) {
	t.Helper()
	s, dir := testStore(t)
	_, err := s.db.Exec(`WITH RECURSIVE ids(id) AS (VALUES(1) UNION ALL SELECT id+1 FROM ids WHERE id<?)
 INSERT INTO accounts(id,email,password_cipher,status,sub2_policy,plan_type,chatgpt_account_id,created_at,updated_at)
 SELECT id,id||'@example.test',X'01','active','eligible','plus','ws-'||id,1,1 FROM ids`, n)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`INSERT INTO sub2_imports(destination_key,account_id,operation_id,idempotency_key,payload_cipher,state,sub2_account_id,created_at,updated_at)
 SELECT ?,id,'op-'||id,'key-'||id,X'01','imported',100+id,1,1 FROM accounts`, activationDest)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i += 100 {
		var ids []int64
		for j := i; j < i+100 && j <= n; j++ {
			ids = append(ids, int64(j))
		}
		activationModify(t, s, "include", now, ids...)
	}
	if got, err := s.ClaimPlusActivation(t.Context(), activationDest, now); got != nil || err != nil {
		t.Fatalf("disabled: %v %v", got, err)
	}
	activationModify(t, s, "enable", now)
	return s, dir
}

func activationModify(t *testing.T, s *Store, action string, now time.Time, ids ...int64) {
	t.Helper()
	ctx := t.Context()
	snap, err := s.PlusActivationSnapshot(ctx, activationDest, ids, now)
	if err != nil {
		t.Fatal(err)
	}
	var targets []ActivationTarget
	if len(ids) > 0 {
		for _, item := range snap["items"].([]map[string]any) {
			targets = append(targets, ActivationTarget{item["account_id"].(int64), item["binding_version"].(string)})
		}
	}
	_, results, err := s.ChangePlusActivation(ctx, activationDest, action, snap["settings"].(map[string]any)["revision"].(int64), targets, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		if result.Result != "changed" {
			t.Fatalf("change %s: %+v", action, result)
		}
	}
}

func activationClaim(t *testing.T, s *Store, now time.Time, id int64) *PlusActivation {
	t.Helper()
	job, err := s.ClaimPlusActivation(t.Context(), activationDest, now)
	if err != nil || job == nil || job.AccountID != id {
		t.Fatalf("claim %d: %+v %v", id, job, err)
	}
	return job
}

func TestPlusActivationRestartIntent(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 20, 15, 59, 59, 0, time.UTC)
	s, dir := activationStore(t, 1, now)
	job := activationClaim(t, s, now, 1)
	if ok, err := s.BeginPlusActivation(ctx, job, now); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if job, err := s.ClaimPlusActivation(ctx, activationDest, now.Add(time.Minute)); err != nil || job != nil {
		t.Fatal(job, err)
	}
	later := now.Add(6 * time.Minute)
	job = activationClaim(t, s, later, 1)
	if job.IntentMS != now.UnixMilli() {
		t.Fatal("lost durable intent")
	}
	activationModify(t, s, "exclude", later, 1)
	if _, err = s.db.Exec("UPDATE sub2_imports SET operation_id='new-op', sub2_account_id=777"); err != nil {
		t.Fatal(err)
	}
	activationModify(t, s, "include", later, 1)
	job = activationClaim(t, s, later, 1)
	if ok, err := s.BeginPlusActivation(ctx, job, later); err != nil || ok || job.IntentMS == 0 {
		t.Fatal("replayed after rebind", ok, err)
	}
	job.Outcome = "uncertain_active"
	job.Phase = "waiting"
	job.ResetMS = now.Add(5 * time.Hour).UnixMilli()
	if err := s.FinishPlusActivation(ctx, job, later); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{now, later} {
		snap, err := s.PlusActivationSnapshot(ctx, activationDest, nil, at)
		if err != nil {
			t.Fatal(err)
		}
		today := snap["today"].(map[string]any)
		if today["sent"] != today["uncertain_active"] || (today["sent"] == 1) != at.Equal(now) {
			t.Fatal(today)
		}
	}
}

func TestPlusActivationClaimBacklog(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	s, _ := activationStore(t, 536, now)
	if _, err := s.db.Exec("UPDATE accounts SET status='running' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	for id := int64(2); id <= 536; id++ {
		job := activationClaim(t, s, now, id)
		job.Phase = "waiting"
		job.ResetMS = now.Add(time.Hour).UnixMilli()
		if err := s.FinishPlusActivation(ctx, job, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec("UPDATE plus_activation_targets SET next_check_ms=? WHERE account_id IN (2,3);", now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE accounts SET status='active' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	// Two cached future windows must not end the drain before the busy user.
	job := activationClaim(t, s, now.Add(time.Minute), 1)
	if ok, err := s.BeginPlusActivation(ctx, job, now.Add(7*time.Minute)); ok || err != nil {
		t.Fatal("expired lease", ok, err)
	}
	if _, err := s.db.Exec("PRAGMA query_only=1"); err != nil {
		t.Fatal(err)
	}
	if job, err := s.ClaimPlusActivation(ctx, activationDest, now.Add(time.Hour)); err == nil || job != nil {
		t.Fatal("read-only database granted lease")
	}
}

func TestPlusActivationClaimMigrationRollback(t *testing.T) {
	s, _ := testStore(t)
	_, err := s.db.Exec(`DROP TABLE plus_activation_settings; DROP TABLE plus_activation_targets; CREATE TABLE plus_activation_targets(invalid INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	if s.migratePlusActivation() == nil {
		t.Fatal("broken table accepted")
	}
	var count int
	if err := s.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM sqlite_master WHERE name='plus_activation_settings'").Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if _, err = s.db.Exec("DROP TABLE plus_activation_targets"); err != nil {
		t.Fatal(err)
	}
	if err = s.migratePlusActivation(); err != nil {
		t.Fatal(err)
	}
}

func TestPlusActivationClaimDuplicateWorkspace(t *testing.T) {
	now := time.Now()
	s, _ := activationStore(t, 2, now)
	if _, err := s.db.Exec("UPDATE accounts SET chatgpt_account_id='ws-1' WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	if job, err := s.ClaimPlusActivation(t.Context(), activationDest, now); err != nil || job != nil {
		t.Fatal(job, err)
	}
}

func TestPlusActivationClaimManagedBinding(t *testing.T) {
	now := time.Now()
	s, _ := activationStore(t, 1, now)
	ctx := t.Context()
	job := activationClaim(t, s, now, 1)
	_, err := s.db.Exec(`INSERT INTO sub2_inspection_findings(destination,remote_id,generation,current,account_id,source_version,binding_id,operation,binding_version,binding_state,acknowledged,target_workspace,independent,category,task_state,state,reason,first_seen,last_seen)
 SELECT destination_key,sub2_account_id,1,1,account_id,1,id,operation_id,1,state,1,'ws-1',0,'plus','completed','resolved','',1,1 FROM sub2_imports;
 INSERT INTO sub2_inspection_scope(destination,mode,category,remote_id) VALUES('activation-test','auto','',0);`)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.CurrentPlusActivation(ctx, job); err != nil || !ok {
		t.Fatalf("activation incorrectly required recovery: %v %v", ok, err)
	}
	if _, err = s.db.Exec("UPDATE sub2_inspection_findings SET operation_state='unknown'"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.BeginPlusActivation(ctx, job, now); err != nil || ok {
		t.Fatal("ignored inspection write", ok, err)
	}
}

func TestPlusActivationDefaults(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	s, dir := activationStore(t, 4, now)
	// Initial configured destination, two eligible accounts and two not yet eligible.
	_, err := s.db.Exec(`DELETE FROM plus_activation_settings; DELETE FROM plus_activation_targets;
 UPDATE accounts SET plan_type='free' WHERE id=3; UPDATE sub2_imports SET state='queued' WHERE account_id=4;`)
	if err != nil {
		t.Fatal(err)
	}
	syncDefaults := func() {
		t.Helper()
		if err := s.SyncPlusActivation(ctx, activationDest, now); err != nil {
			t.Fatal(err)
		}
	}
	check := func(enabled bool, states ...string) int64 {
		t.Helper()
		snap, err := s.PlusActivationSnapshot(ctx, activationDest, []int64{1, 2, 3, 4}, now)
		if err != nil {
			t.Fatal(err)
		}
		settings := snap["settings"].(map[string]any)
		if settings["enabled"] != enabled || settings["auto_include"] != true || settings["default_allow_paused"] != true {
			t.Fatal(settings)
		}
		for i, item := range snap["items"].([]map[string]any) {
			got := "none"
			if item["manually_excluded"] == true {
				got = "excluded"
			}
			if item["included"] == true {
				got = "scheduled"
				if item["allow_paused"] == true {
					got = "all"
				}
			}
			if got != states[i] {
				t.Fatalf("account %d got %s want %s", i+1, got, states[i])
			}
		}
		return settings["revision"].(int64)
	}
	syncDefaults()
	rev := check(true, "all", "all", "none", "none")
	job := activationClaim(t, s, now, 1)
	syncDefaults()
	if rev != check(true, "all", "all", "none", "none") {
		t.Fatal("no-op sync invalidated active workers")
	}
	if ok, err := s.CurrentPlusActivation(ctx, job); !ok || err != nil {
		t.Fatal("sync lost lease", ok, err)
	}
	activationModify(t, s, "exclude", now, 1)
	if ok, err := s.BeginPlusActivation(ctx, job, now); ok || err != nil {
		t.Fatal("excluded job authorized", ok, err)
	}
	activationModify(t, s, "revoke_paused", now, 2)
	activationModify(t, s, "stop", now)
	if _, err := s.db.Exec(`UPDATE accounts SET plan_type='plus' WHERE id=3;UPDATE sub2_imports SET state='imported',operation_id='new-'||account_id`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	syncDefaults()
	check(false, "excluded", "scheduled", "all", "all")
	if job, err := s.ClaimPlusActivation(ctx, activationDest, now); err != nil || job != nil {
		t.Fatal("stop lost on restart", job, err)
	}
	activationModify(t, s, "include", now, 1)
	activationModify(t, s, "allow_paused", now, 2)
	activationModify(t, s, "enable", now)
	syncDefaults()
	check(true, "all", "all", "all", "all")
}

func TestPlusActivationDefaultsUpgrade(t *testing.T) {
	s, _ := activationStore(t, 2, time.Now())
	ctx := t.Context()
	now := time.Now()
	if _, err := s.db.Exec("UPDATE plus_activation_targets SET allow_paused=0,reason='paused';DELETE FROM plus_activation_targets WHERE account_id=2; DROP TABLE plus_activation_overrides"); err != nil {
		t.Fatal(err)
	}
	if err := s.migratePlusActivation(); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncPlusActivation(ctx, activationDest, now); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2} {
		job := activationClaim(t, s, now, id)
		if !job.AllowPaused {
			t.Fatal("paused not included by default", id)
		}
	}
}

func TestPlusActivationRecheckOwnership(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		allowed             bool
	}{
		{"latest", "pending", "", false}, {"legacy", "pending", "", false}, {"superseded", "pending", "passed", true},
		{"checking", "checking", "passed", false}, {"foreign", "pending", "passed", false}, {"replaced", "passed", "passed", false},
		{"unrelated", "passed", "pending", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			s, _ := activationStore(t, 1, now)
			add := func(dest, state string) {
				var id int64
				if err := s.db.QueryRow(`INSERT INTO account_recovery_tasks(account_id,sub2_account_id,destination_key,state,created_at,updated_at) VALUES(1,101,?,'completed',1,1) RETURNING id`, dest).Scan(&id); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec(`INSERT INTO account_recovery_rechecks(task_id,state,completed_at,updated_at,next_check_at) VALUES(?,?,1,1,2)`, id, state); err != nil {
					t.Fatal(err)
				}
			}
			dest := activationDest
			if tc.name == "legacy" {
				dest = ""
			}
			add(dest, tc.first)
			if tc.name == "foreign" || tc.name == "unrelated" {
				dest = "other"
			}
			if tc.second != "" && tc.name != "replaced" {
				add(dest, tc.second)
			}
			job := activationClaim(t, s, now, 1)
			if tc.name == "replaced" {
				add(dest, tc.second)
			}
			if ok, err := s.BeginPlusActivation(t.Context(), job, now); err != nil || ok != tc.allowed {
				t.Fatalf("dispatch=%v err=%v", ok, err)
			}
			var state string
			if err := s.db.QueryRow("SELECT state FROM account_recovery_rechecks ORDER BY task_id LIMIT 1").Scan(&state); err != nil || state != tc.first {
				t.Fatal("history changed", err)
			}
		})
	}
}
