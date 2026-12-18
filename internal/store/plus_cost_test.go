package store

import (
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
)

func plusObservation(t *testing.T, s *Store, email string, batch *PlusBatchInput, plan string, failure *Failure) int64 {
	t.Helper()
	a, attempt, err := s.BeginAttempt(t.Context(), Credentials{Email: email, Password: "fixture", PlusBatch: batch})
	if err != nil {
		t.Fatal(err)
	}
	defer attempt.Release()
	if err = s.FinishAttempt(t.Context(), attempt.ID, failure == nil, &Result{PlanType: plan}, failure); err != nil {
		t.Fatal(err)
	}
	return a.ID
}

func plusRow(t *testing.T, s *Store, accountID int64) PlusCost {
	t.Helper()
	row, err := s.GetPlusCost(t.Context(), "fixture", accountID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func TestPlusBatchAndLifecycle(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	fen := int64(500)
	batch := &PlusBatchInput{BatchID: "batch-one", PriceFen: &fen}
	first := plusObservation(t, s, "a@example.test", batch, "", &Failure{Stage: "mfa", Code: "totp_rejected", HTTPStatus: 429})
	if row := plusRow(t, s, first); !row.Pending || row.EndedAt != 0 || row.USD != nil {
		t.Fatalf("pending: %+v", row)
	}
	plusObservation(t, s, "a@example.test", &PlusBatchInput{BatchID: "batch-two"}, " Plus ", nil)
	b := plusObservation(t, s, "b@example.test", batch, "plus", nil)
	plusObservation(t, s, "free@example.test", batch, "free", nil)
	plusObservation(t, s, "unknown@example.test", nil, "", nil)
	rows, err := s.ListPlusCosts(ctx, "fixture")
	if err != nil || len(rows) != 2 {
		t.Fatalf("list: %+v, %v", rows, err)
	}
	for _, row := range rows {
		if row.Pending || row.BatchID != batch.BatchID || row.PriceFen == nil || *row.PriceFen != 500 {
			t.Fatalf("batch changed: %+v", row)
		}
	}
	if err := s.SetPlusPrice(ctx, batch.BatchID, 0); err != nil {
		t.Fatal(err)
	}
	if row := plusRow(t, s, first); row.PriceFen == nil || *row.PriceFen != 0 {
		t.Fatalf("price: %+v", row)
	}
	var original int64
	if err := s.db.QueryRow(`SELECT old_fen FROM plus_price_changes WHERE batch_id='batch-one' AND new_fen=0`).Scan(&original); err != nil || original != 500 {
		t.Fatal(original, err)
	}
	plusObservation(t, s, "b@example.test", nil, "", &Failure{Stage: "mfa", Code: "totp_rejected", HTTPStatus: 401})
	if row := plusRow(t, s, b); row.EndedAt <= 0 || row.Reason != "二次验证被拒，已退役" || !row.Settled || row.USD == nil || *row.USD != 0 {
		t.Fatalf("confirmed unused: %+v", row)
	}
	plusObservation(t, s, "a@example.test", nil, "", &Failure{Stage: "password", Code: "password_rejected", Retryable: true})
	if row := plusRow(t, s, first); row.EndedAt != 0 || row.Pending {
		t.Fatalf("transient: %+v", row)
	}
	plusObservation(t, s, "a@example.test", nil, "free", nil)
	if row := plusRow(t, s, first); row.EndedAt == 0 || row.Reason != "已不再是 Plus" {
		t.Fatalf("ended: %+v", row)
	}
	plusObservation(t, s, "a@example.test", &PlusBatchInput{BatchID: "batch-two"}, "plus", nil)
	if row := plusRow(t, s, first); row.BatchID != "batch-two" || row.EndedAt != 0 || row.PriceFen != nil {
		t.Fatalf("new period: %+v", row)
	}
}

func TestPlusSnapshotSurvivesCleanup(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	id := plusObservation(t, s, "snap@example.test", nil, "plus", nil)
	task, _, err := s.CreateOrGetSub2Import(ctx, "fixture", id, "fixture-op", "key", []byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.UpdateSub2Import(ctx, task.ID, "imported", true, 14, ""); err != nil {
		t.Fatal(err)
	}
	initial := plusRow(t, s, id)
	if initial.RemoteID != 14 || !initial.Exclusive || initial.Review {
		t.Fatalf("binding: %+v", initial)
	}
	if err = s.SavePlusUsage(ctx, initial, math.NaN(), initial.StartedAt); !errors.Is(err, ErrInvalidPlusCost) {
		t.Fatal(err)
	}
	if err = s.SavePlusUsage(ctx, initial, 92, initial.StartedAt); err != nil {
		t.Fatal(err)
	}
	if err = s.SavePlusUsage(ctx, initial, 0, initial.StartedAt+1); !errors.Is(err, ErrAccountBusy) {
		t.Fatal(err)
	}
	active := plusRow(t, s, id)
	plusObservation(t, s, "snap@example.test", nil, "", &Failure{Code: "account_deactivated"})
	closing := plusRow(t, s, id)
	if closing.Reason != "官方停用" || closing.EndedAt <= 0 || closing.Settled || !closing.Review || closing.USD == nil || *closing.USD != 92 {
		t.Fatalf("cutoff: %+v", closing)
	}
	if err = s.SavePlusUsage(ctx, active, 101, closing.EndedAt+1); !errors.Is(err, ErrAccountBusy) {
		t.Fatal(err)
	}
	if err = s.SavePlusUsage(ctx, closing, 100, closing.EndedAt); err != nil {
		t.Fatal(err)
	}
	if err = s.SavePlusUsage(ctx, closing, 0, closing.EndedAt+2); !errors.Is(err, ErrAccountBusy) {
		t.Fatal(err)
	}
	if err = s.FinalizeOfficialUnavailableAccount(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err = s.DeleteSub2ImportBinding(ctx, "fixture", id, 14, task.OperationID); err != nil {
		t.Fatal(err)
	}
	archive := plusRow(t, s, id)
	if !archive.Settled || archive.Review || archive.EndedAt != closing.EndedAt || archive.USD == nil || *archive.USD != 100 || archive.RemoteID != 0 {
		t.Fatalf("archive: %+v", archive)
	}
}

func TestPlusBindingLossAndLocalRemoval(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	id := plusObservation(t, s, "link@example.test", nil, "plus", nil)
	task, err := s.LinkSub2Account(ctx, "fixture", id, 25, "linked-fixture")
	if err != nil {
		t.Fatal(err)
	}
	active := plusRow(t, s, id)
	if active.RemoteID != 25 || active.Exclusive {
		t.Fatalf("linked: %+v", active)
	}
	if err = s.SavePlusUsage(ctx, active, 42, active.StartedAt); err != nil {
		t.Fatal(err)
	}
	if err = s.MarkSub2AccountMissing(ctx, task); err != nil {
		t.Fatal(err)
	}
	lost := plusRow(t, s, id)
	if lost.EndedAt != 0 || !lost.Review || lost.RemoteID != 0 || lost.USD == nil || *lost.USD != 42 {
		t.Fatalf("404: %+v", lost)
	}
	if _, err = s.db.Exec(`UPDATE sub2_imports SET state='imported',operation_id='new-op',sub2_account_id=26 WHERE id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	if row := plusRow(t, s, id); row.RemoteID != 0 || !row.Review {
		t.Fatalf("rebind: %+v", row)
	}
	if err = s.DeleteAccountByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	newID := plusObservation(t, s, "link@example.test", nil, "plus", nil)
	if row := plusRow(t, s, id); newID == id || row.EndedAt <= 0 || row.Settled || row.USD == nil || *row.USD != 42 || !strings.Contains(row.Reason, "本地删除") {
		t.Fatalf("removed: %+v", row)
	}
	if row := plusRow(t, s, newID); row.USD != nil || row.EndedAt != 0 || row.BatchID == active.BatchID {
		t.Fatalf("replacement: %+v", row)
	}
}

func TestPlusMigrationGroupAndManualEnd(t *testing.T) {
	s, dir := testStore(t)
	ctx := t.Context()
	// Simulate an installation without the initial batch marker.
	if _, err := s.db.Exec(`DELETE FROM plus_batches WHERE id='legacy-initial';
	INSERT INTO accounts(email,password_cipher,status,plan_type,created_at,updated_at)
	VALUES('legacy@example.test',X'','active','plus',10,20),('retired@example.test',X'','deleted','plus',5,40),
	('upgraded@example.test',X'','active','team',5,60),('free@example.test',X'','active','free',5,60),
	('unknown@example.test',X'','active',NULL,5,60),('returned@example.test',X'','active',' Plus ',5,60);
	INSERT INTO login_attempts(account_id,status,plan_type,started_at,finished_at)
	VALUES(3,'success','plus',10,11),(3,'success','team',20,21),(4,'success','plus',10,11),(4,'success','free',20,21),
	(5,'success','plus',10,11),(6,'success','plus',10,11),(6,'success','team',20,21),(6,'success','plus',30,31)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(filepath.Join(dir, "accounts.db"), filepath.Join(dir, "secret.key"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.migratePlusCosts(); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListPlusCosts(ctx, "fixture")
	if err != nil || len(rows) != 3 {
		t.Fatalf("%+v %v", rows, err)
	}
	a, b, c := plusRow(t, s, 1), plusRow(t, s, 2), plusRow(t, s, 6)
	if a.StartedAt != 10 || b.EndedAt != 40 || b.USD != nil || !b.Review || c.StartedAt != 31 || c.EndedAt != 0 {
		t.Fatalf("%+v", rows)
	}
	for _, row := range rows {
		if row.BatchID != "legacy-initial" || row.PriceFen == nil || *row.PriceFen != 500 {
			t.Fatalf("historical purchase: %+v", row)
		}
	}
	if err = s.SetPlusPrice(ctx, a.BatchID, 0); err != nil {
		t.Fatal(err)
	}
	newA := plusObservation(t, s, "new-a@example.test", &PlusBatchInput{BatchID: "batch-empty"}, "plus", nil)
	newB := plusObservation(t, s, "new-b@example.test", nil, "plus", nil)
	if _, err = s.db.Exec(`UPDATE accounts SET plan_type='plus' WHERE id=3`); err != nil {
		t.Fatal(err)
	}
	if err = s.migratePlusCosts(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.GetPlusCost(ctx, "fixture", 3); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("later plan change triggered historical pricing: %v", err)
	}
	if old := plusRow(t, s, b.AccountID); old.PriceFen == nil || *old.PriceFen != 0 {
		t.Fatalf("overwrote corrected price: %+v", old)
	}
	x, y := plusRow(t, s, newA), plusRow(t, s, newB)
	if x.PriceFen != nil || y.PriceFen != nil {
		t.Fatal("new accounts inherited the historical price")
	}
	if err = s.GroupPlusCosts(ctx, []int64{x.ID, 999}, "batch-error", 500); !errors.Is(err, ErrAccountNotFound) {
		t.Fatal(err)
	}
	if err = s.GroupPlusCosts(ctx, []int64{x.ID, y.ID}, "batch-backfill", 500); err != nil {
		t.Fatal(err)
	}
	if err = s.GroupPlusCosts(ctx, []int64{x.ID}, "batch-dup", 0); !errors.Is(err, ErrAccountBusy) {
		t.Fatal(err)
	}
	if _, err = s.EndPlusCost(ctx, a.ID, "停止统计"); err != nil {
		t.Fatal(err)
	}
	plusObservation(t, s, a.Email, nil, "plus", nil)
	if row := plusRow(t, s, 1); row.ID != a.ID || row.EndedAt == 0 || row.BatchID != a.BatchID || !strings.Contains(row.Reason, "停止统计") {
		t.Fatalf("manual: %+v", row)
	}
}

func TestPlusFirstPlanRecheckPreservesPurchase(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	fen := int64(500)
	a, first, err := s.BeginAttempt(ctx, Credentials{Email: "new@example.test", Password: "fixture", PlusBatch: &PlusBatchInput{BatchID: "batch-new", PriceFen: &fen}})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	if err = s.FinishAttempt(ctx, first.ID, true, &Result{PlanType: "free"}, nil); err != nil {
		t.Fatal(err)
	}
	next, err := first.ContinueFirstLogin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.FinishAttempt(ctx, next.ID, true, &Result{PlanType: "plus"}, nil); err != nil {
		t.Fatal(err)
	}
	row := plusRow(t, s, a.ID)
	if _, err := s.EndPlusCost(ctx, row.ID, "结束"); err != nil {
		t.Fatal(err)
	}
	row = plusRow(t, s, a.ID)
	if row.Pending || row.BatchID != "batch-new" || !row.Settled || row.USD == nil || *row.USD != 0 {
		t.Fatalf("confirmed unused purchase lost: %+v", row)
	}
}

func TestPlusSupplierSnapshots(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	delivery := func(id, version int64, op, options string) {
		t.Helper()
		exec(`INSERT INTO account_deliveries(account_id,credential_version,destination_key,state,created_at,updated_at,options_json,import_operation_id)
		 VALUES(?,?,'fixture','completed',unixepoch()*1000,unixepoch()*1000,?,?)`, id, version, options, op)
	}
	bind := func(id int64, op string) {
		t.Helper()
		task, _, err := s.CreateOrGetSub2Import(ctx, "fixture", id, op, op+"-key", []byte("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if err = s.UpdateSub2Import(ctx, task.ID, "imported", true, 100+id, ""); err != nil {
			t.Fatal(err)
		}
	}
	batch := &PlusBatchInput{BatchID: "batch-mixed"}
	a := plusObservation(t, s, "one@example.test", batch, "plus", nil)
	b := plusObservation(t, s, "two@example.test", batch, "plus", nil)
	c := plusObservation(t, s, "three@example.test", batch, "plus", nil)
	delivery(a, 1, "original", `{"merchant":"  甲  "}`)
	delivery(a, 2, "other", `{"merchant":"错配"}`)
	bind(a, "original")
	if got := plusRow(t, s, a); got.Supplier != "甲" {
		t.Fatalf("binding did not capture supplier: %+v", got)
	}
	// Simulate an upgrade from the first ledger schema.
	exec(`DROP TRIGGER plus_supplier_binding; ALTER TABLE plus_costs DROP COLUMN supplier`)
	delivery(b, 3, "second", `{"merchant":"乙"}`)
	bind(b, "second")
	delivery(c, 4, "unreliable", `{"merchant":"甲"}`)
	delivery(c, 5, "unreliable", `{"merchant":"乙"}`)
	delivery(c, 6, "unreliable", "invalid")
	bind(c, "unreliable")
	if err := s.migratePlusCosts(); err != nil {
		t.Fatal(err)
	}
	if plusRow(t, s, a).Supplier != "甲" || plusRow(t, s, b).Supplier != "乙" || plusRow(t, s, c).Supplier != "" {
		t.Fatal("supplier migration mismatched original operations")
	}
	exec(`UPDATE account_deliveries SET options_json='{"merchant":"改名"}' WHERE account_id=?`, a)
	if err := s.migratePlusCosts(); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccountByID(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got := plusRow(t, s, a); got.Supplier != "甲" || got.EndedAt == 0 {
		t.Fatalf("historical supplier changed: %+v", got)
	}
}

func TestPlusRefundMigrationAndNewPurchase(t *testing.T) {
	s, _ := testStore(t)
	ctx := t.Context()
	price := int64(549)
	batch := &PlusBatchInput{BatchID: "priced", PriceFen: &price}
	account := plusObservation(t, s, "again@example.test", batch, "plus", nil)
	plusObservation(t, s, "again@example.test", nil, "free", nil)
	if _, err := s.db.Exec(`ALTER TABLE plus_costs DROP COLUMN refund_fen; ALTER TABLE plus_costs DROP COLUMN refunded_at`); err != nil {
		t.Fatal(err)
	}
	if err := s.migratePlusCosts(); err != nil {
		t.Fatal(err)
	}
	old := plusRow(t, s, account)
	if old.RefundFen != 0 || old.RefundedAt != 0 || old.EndedAt == 0 || *old.PriceFen != price {
		t.Fatalf("migrated purchase: %+v", old)
	}
	if err := s.SetPlusRefund(ctx, old.ID, price); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPlusPrice(ctx, batch.BatchID, 600); err != nil {
		t.Fatal(err)
	}
	plusObservation(t, s, old.Email, batch, "plus", nil)
	if err := s.migratePlusCosts(); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ListPlusCosts(ctx, "fixture")
	if err != nil || len(rows) != 2 || rows[0].ID == old.ID || rows[0].RefundFen != 0 || rows[0].RefundedAt != 0 ||
		rows[1].ID != old.ID || rows[1].RefundFen != price || rows[1].RefundedAt <= 0 || *rows[1].PriceFen != 600 ||
		rows[1].Reason != old.Reason || rows[1].CheckedAt != old.CheckedAt {
		t.Fatalf("refund moved or changed: %+v, %v", rows, err)
	}
	for _, b := range []*PlusBatchInput{{BatchID: "unknown"}, {BatchID: "free", PriceFen: new(int64)}} {
		id := plusObservation(t, s, b.BatchID+"@example.test", b, "plus", nil)
		row := plusRow(t, s, id)
		if _, err := s.EndPlusCost(ctx, row.ID, "done"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPlusRefund(ctx, row.ID, 1); !errors.Is(err, ErrAccountBusy) {
			t.Fatalf("refund for %s: %v", b.BatchID, err)
		}
	}
}
