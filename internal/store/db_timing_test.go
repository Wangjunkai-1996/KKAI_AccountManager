package store

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"
)

func captureDBTiming(t *testing.T, threshold time.Duration) (*timedDB, *bytes.Buffer) {
	t.Helper()
	s, _ := testStore(t)
	var out bytes.Buffer
	s.db.trace.slow = threshold
	s.db.trace.printf = log.New(&out, "", 0).Printf
	return s.db, &out
}

func TestDBTimingWaitingForConnection(t *testing.T) {
	db, out := captureDBTiming(t, 10*time.Millisecond)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	var n int
	err = db.QueryRowContext(ctx, "SELECT ?", "private-bind").Scan(&n)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"phase=acquire op=query_row site=db_timing_test.go:", "driver_entered=false code=deadline_exceeded active_tx=begin@db_timing_test.go:", "active_sql=-", "phase=transaction op=rollback"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, "phase=sql") || strings.Contains(got, "private-bind") {
		t.Fatal("unexecuted query logged as SQL or leaked data")
	}
	t.Log(got)
}

func TestDBTimingDriverErrorAndRedaction(t *testing.T) {
	db, out := captureDBTiming(t, time.Hour)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, "CREATE TABLE timing_probe (value TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO timing_probe VALUES (?)", "private-bind"); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatal("fast successes must stay quiet")
	}
	_, err := db.ExecContext(ctx, "INSERT INTO private_table VALUES (?)", "private-bind")
	if err == nil {
		t.Fatal("expected SQL error")
	}
	got := out.String()
	if !strings.Contains(got, "phase=sql op=exec site=db_timing_test.go:") || !strings.Contains(got, "code=sqlite_1 ") ||
		strings.Contains(got, "private") || strings.Contains(got, "INSERT") || strings.Contains(got, "no such table") || strings.Contains(got, "phase=acquire") {
		t.Fatalf("unsafe or incorrect SQL log: %s", got)
	}
}

func TestDBTimingRowsAndCommit(t *testing.T) {
	db, out := captureDBTiming(t, 0)
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "CREATE TEMP TABLE numbers(n INTEGER); INSERT INTO numbers VALUES(1),(2)"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(ctx, "SELECT n FROM numbers")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if types, err := rows.ColumnTypes(); err != nil || len(types) != 1 || types[0].DatabaseTypeName() != "INTEGER" {
		t.Fatalf("column metadata: %v %v", types, err)
	}
	if !rows.Next() {
		t.Fatal("no row")
	}
	if strings.Contains(out.String(), "phase=sql op=query") {
		t.Fatal("logged before cursor closed")
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"phase=acquire op=begin", "driver_entered=true code=ok", "phase=sql op=query", "driver_ms=", "active_tx=begin@db_timing_test.go:", "phase=transaction op=commit", "begin_ms=", "end_ms=", "active_tx=- active_sql=-"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if db.trace.tx.Load() != nil || db.trace.statement.Load() != nil {
		t.Fatal("stale connection owner")
	}
}

func TestDBTimingOpenCursorAndExpiry(t *testing.T) {
	db, out := captureDBTiming(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT 1 UNION ALL SELECT 2")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	deadline, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if err = db.PingContext(deadline); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ping: %v", err)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	cancel()
	// Ping waits until database/sql has rolled the canceled transaction back.
	if err = db.Ping(); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"phase=acquire op=ping", "active_sql=query@db_timing_test.go:", "active_tx_ms=", "active_sql_ms=", "phase=transaction op=rollback", "acquire_ms=", "context=canceled"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}
