package store

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestSub2ImportRemoteLookupIndex(t *testing.T) {
	s, dir := testStore(t)
	ctx := context.Background()
	checkIndex := func(s *Store) {
		t.Helper()
		var unique int
		if err := s.db.QueryRow(`SELECT "unique" FROM pragma_index_list('sub2_imports') WHERE name='sub2_imports_destination_remote'`).Scan(&unique); err != nil || unique != 0 {
			t.Fatalf("nonunique lookup index: unique=%d err=%v", unique, err)
		}
		rows, err := s.db.Query(`SELECT name FROM pragma_index_info('sub2_imports_destination_remote') ORDER BY seqno`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var columns []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			columns = append(columns, name)
		}
		if err := rows.Err(); err != nil || !slices.Equal(columns, []string{"destination_key", "sub2_account_id"}) {
			t.Fatalf("lookup columns=%v err=%v", columns, err)
		}
	}
	checkIndex(s)
	// A previous release's database can contain duplicate remote bindings and
	// imports whose remote ID is not known yet. Migration must preserve both.
	if _, err := s.db.Exec(`DROP INDEX sub2_imports_destination_remote;
WITH RECURSIVE numbers(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM numbers WHERE n<1000)
INSERT INTO sub2_imports(destination_key,account_id,operation_id,idempotency_key,payload_cipher,state,create_acknowledged,sub2_account_id,created_at,updated_at)
SELECT 'pool-a',n,'a-'||n,'a-key-'||n,X'01','imported',1,n,1,1 FROM numbers;
INSERT INTO sub2_imports(destination_key,account_id,operation_id,idempotency_key,payload_cipher,state,create_acknowledged,sub2_account_id,created_at,updated_at)
VALUES ('pool-a',1001,'duplicate','duplicate-key',X'02','imported',1,900,2,2),
('pool-b',1002,'other-pool','other-key',X'03','imported',1,900,3,3),
('pool-a',1003,'pending','pending-key',X'04','queued',0,NULL,4,4);`); err != nil {
		t.Fatal(err)
	}
	plan := func(s *Store) string {
		t.Helper()
		rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+sub2ImportSelect+` WHERE i.destination_key=? AND i.sub2_account_id=?`, "pool-a", 900)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var steps []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			steps = append(steps, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(steps, "; ")
	}
	t.Logf("before migration: %s", plan(s))
	before, err := s.ListSub2ImportStatuses(ctx)
	if err != nil || len(before) != 1003 {
		t.Fatalf("fixture rows=%d err=%v", len(before), err)
	}
	for round := 0; round < 2; round++ {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		checkIndex(s)
		after, err := s.ListSub2ImportStatuses(ctx)
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("reopen %d changed stored bindings: err=%v", round, err)
		}
		for _, tc := range []struct {
			destination string
			remote      int64
			accounts    []int64
		}{
			{"pool-a", 900, []int64{900, 1001}},
			{"pool-b", 900, []int64{1002}},
			{"pool-a", 2000, nil},
		} {
			bindings, err := s.ListSub2ImportsForRemoteID(ctx, tc.destination, tc.remote)
			if err != nil {
				t.Fatal(err)
			}
			var accounts []int64
			for _, binding := range bindings {
				accounts = append(accounts, binding.AccountID)
			}
			slices.Sort(accounts)
			if !slices.Equal(accounts, tc.accounts) {
				t.Fatalf("reopen %d lookup %s/%d=%v want=%v", round, tc.destination, tc.remote, accounts, tc.accounts)
			}
		}
		t.Logf("reopen %d: %s", round, plan(s))
	}
}
