package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"log"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// This store deliberately has one connection. A timeout can happen before
// SQLite sees a request. DB.Stats().WaitDuration is cumulative across callers
// and cannot attribute an individual wait.
type timedDB struct {
	*sql.DB
	trace *dbTiming
}

type dbTiming struct {
	slow          time.Duration
	printf        func(string, ...any)
	tx, statement atomic.Pointer[dbSpan]
}

type dbSpan struct {
	start time.Time
	op    string
	pcs   [20]uintptr
	n     int
}

// Only code locations, fixed labels and durations are safe to log. Even SQL
// errors can contain user data. Capture the caller before an async rollback.
func newDBSpan(op string) *dbSpan {
	s := &dbSpan{op: op}
	s.n = runtime.Callers(2, s.pcs[:])
	s.start = time.Now()
	return s
}

// Skip the shared query helper when its caller is available. Resolve symbols
// only for spans that actually reach a log.
func (s *dbSpan) site() string {
	frames := runtime.CallersFrames(s.pcs[:s.n])
	site := "unknown"
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "/internal/store.") && filepath.Base(f.File) != "db_timing.go" {
			site = filepath.Base(f.File) + ":" + strconv.Itoa(f.Line)
			if !strings.HasSuffix(f.Function, ".readChecks") && !strings.HasSuffix(f.Function, ".beginQueueTx") {
				break
			}
		}
		if !more {
			break
		}
	}
	return site
}

func dbResult(err error) string {
	if err == nil {
		return "ok"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline_exceeded"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		return "sqlite_" + strconv.Itoa(sqliteErr.Code()&255)
	}
	return "error"
}

func (s *dbSpan) location() string {
	if s == nil {
		return "-"
	}
	return s.op + "@" + s.site()
}

func (s *dbSpan) ageMS() int64 {
	if s == nil {
		return 0
	}
	return time.Since(s.start).Milliseconds()
}

// The holder is a snapshot at timeout, not necessarily the only operation
// that occupied the connection during the wait. Acquisition includes pool
// waiting, opening/resetting the connection and database/sql dispatch.
type dbWaitKey struct{}
type dbWait struct {
	trace   *dbTiming
	op      string
	start   time.Time
	entered bool
	elapsed time.Duration
}

func (db *timedDB) waiting(ctx context.Context, op string) (context.Context, *dbWait) {
	w := &dbWait{trace: db.trace, op: op, start: time.Now()}
	return context.WithValue(ctx, dbWaitKey{}, w), w
}

func (w *dbWait) finish(entered bool, err error) {
	if w.entered {
		return
	}
	w.entered = entered
	w.elapsed = time.Since(w.start)
	if w.elapsed < w.trace.slow && err == nil {
		return
	}
	tx, stmt := w.trace.tx.Load(), w.trace.statement.Load()
	w.trace.printf("db phase=acquire op=%s site=%s elapsed_ms=%d driver_entered=%t code=%s active_tx=%s active_sql=%s active_tx_ms=%d active_sql_ms=%d",
		w.op, newDBSpan(w.op).site(), w.elapsed.Milliseconds(), entered, dbResult(err),
		tx.location(), stmt.location(), tx.ageMS(), stmt.ageMS())
}

func driverEntry(ctx context.Context) time.Duration {
	if w, ok := ctx.Value(dbWaitKey{}).(*dbWait); ok {
		w.finish(true, nil)
		return w.elapsed
	}
	return 0
}

func (db *timedDB) Begin() (*sql.Tx, error) { return db.BeginTx(context.Background(), nil) }
func (db *timedDB) Exec(q string, args ...any) (sql.Result, error) {
	return db.ExecContext(context.Background(), q, args...)
}
func (db *timedDB) Query(q string, args ...any) (*sql.Rows, error) {
	return db.QueryContext(context.Background(), q, args...)
}
func (db *timedDB) QueryRow(q string, args ...any) *sql.Row {
	return db.QueryRowContext(context.Background(), q, args...)
}
func (db *timedDB) Ping() error { return db.PingContext(context.Background()) }

func (db *timedDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	ctx, w := db.waiting(ctx, "begin")
	tx, err := db.DB.BeginTx(ctx, opts)
	w.finish(false, err)
	if err != nil {
		err = errors.Join(ErrStorageNotStarted, err, ctx.Err())
	}
	return tx, err
}

func (db *timedDB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	ctx, w := db.waiting(ctx, "exec")
	r, err := db.DB.ExecContext(ctx, q, args...)
	w.finish(false, err)
	if err != nil && !w.entered {
		err = errors.Join(ErrStorageNotStarted, err, ctx.Err())
	}
	return r, err
}

func (db *timedDB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	ctx, w := db.waiting(ctx, "query")
	rows, err := db.DB.QueryContext(ctx, q, args...)
	w.finish(false, err)
	return rows, err
}

func (db *timedDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	ctx, w := db.waiting(ctx, "query_row")
	row := db.DB.QueryRowContext(ctx, q, args...)
	w.finish(false, row.Err())
	return row
}

func (db *timedDB) PingContext(ctx context.Context) error {
	ctx, w := db.waiting(ctx, "ping")
	err := db.DB.PingContext(ctx)
	w.finish(false, err)
	return err
}

// Keep the registered SQLite driver (including its connection hooks). The
// first handle is never connected. No global driver registration is changed.
func openTimedDB(dsn string) (*timedDB, error) {
	base, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	trace := &dbTiming{slow: 250 * time.Millisecond, printf: log.Printf}
	return &timedDB{sql.OpenDB(&dbConnector{base.Driver(), dsn, trace}), trace}, nil
}

type dbConnector struct {
	base  driver.Driver
	dsn   string
	trace *dbTiming
}

func (c *dbConnector) Driver() driver.Driver { return c.base }
func (c *dbConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	sqlite, ok := conn.(sqliteConn)
	if !ok {
		conn.Close()
		return nil, errors.New("unsupported SQLite connection interfaces")
	}
	return &timedConn{sqlite, c.trace}, nil
}

// Preserve the optional interfaces implemented by the pinned modernc driver,
// particularly cancellation, connection validation, and column metadata.
type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
	driver.Pinger
}
type timedConn struct {
	sqliteConn
	trace *dbTiming
}

func (c *timedConn) Ping(ctx context.Context) error {
	driverEntry(ctx)
	return c.sqliteConn.Ping(ctx)
}

func (c *timedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	wait := driverEntry(ctx)
	s := newDBSpan("begin")
	c.trace.tx.Store(s)
	tx, err := c.sqliteConn.BeginTx(ctx, opts)
	if err != nil {
		c.trace.tx.CompareAndSwap(s, nil)
		c.trace.recordSQL(s, time.Since(s.start), err)
		return nil, err
	}
	return &timedTx{Tx: tx, trace: c.trace, span: s, begin: time.Since(s.start), wait: wait, ctx: ctx}, nil
}

type timedTx struct {
	driver.Tx
	trace *dbTiming
	span  *dbSpan
	begin time.Duration
	wait  time.Duration
	ctx   context.Context
}

func (tx *timedTx) Commit() error   { return tx.end("commit", tx.Tx.Commit) }
func (tx *timedTx) Rollback() error { return tx.end("rollback", tx.Tx.Rollback) }
func (tx *timedTx) end(op string, fn func() error) error {
	endStart := time.Now()
	err := fn()
	elapsed := time.Since(tx.span.start)
	tx.trace.tx.CompareAndSwap(tx.span, nil)
	ctxErr := tx.ctx.Err()
	if elapsed >= tx.trace.slow || err != nil || ctxErr != nil {
		end := time.Since(endStart)
		tx.trace.printf("db phase=transaction op=%s site=%s elapsed_ms=%d begin_ms=%d end_ms=%d code=%s acquire_ms=%d context=%s",
			op, tx.span.site(), elapsed.Milliseconds(), tx.begin.Milliseconds(), end.Milliseconds(), dbResult(err), tx.wait.Milliseconds(), dbResult(ctxErr))
	}
	return err
}

func (t *dbTiming) recordSQL(s *dbSpan, execution time.Duration, err error) {
	elapsed := time.Since(s.start)
	t.statement.CompareAndSwap(s, nil)
	if elapsed >= t.slow || err != nil {
		t.printf("db phase=sql op=%s site=%s elapsed_ms=%d driver_ms=%d code=%s active_tx=%s",
			s.op, s.site(), elapsed.Milliseconds(), execution.Milliseconds(), dbResult(err), t.tx.Load().location())
	}
}

func (c *timedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	driverEntry(ctx)
	s := newDBSpan("exec")
	c.trace.statement.Store(s)
	r, err := c.sqliteConn.ExecContext(ctx, q, args)
	c.trace.recordSQL(s, time.Since(s.start), err)
	return r, err
}

func (c *timedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	driverEntry(ctx)
	s := newDBSpan("query")
	c.trace.statement.Store(s)
	rows, err := c.sqliteConn.QueryContext(ctx, q, args)
	execution := time.Since(s.start)
	if err != nil {
		c.trace.recordSQL(s, execution, err)
		return nil, err
	}
	sqlRows, ok := rows.(sqliteRows)
	if !ok {
		c.trace.recordSQL(s, execution, nil)
		return rows, nil
	}
	return &timedRows{sqliteRows: sqlRows, trace: c.trace, span: s, execution: execution}, nil
}

type sqliteRows interface {
	driver.Rows
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeLength
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

// SQLite also executes work in Next. Track driver time separately from the
// time callers spend between reads while holding the cursor open.
type timedRows struct {
	sqliteRows
	trace     *dbTiming
	span      *dbSpan
	execution time.Duration
	readErr   error
}

func (r *timedRows) Next(dest []driver.Value) error {
	start := time.Now()
	err := r.sqliteRows.Next(dest)
	r.execution += time.Since(start)
	if err != nil && err != io.EOF {
		r.readErr = err
	}
	return err
}

func (r *timedRows) Close() error {
	start := time.Now()
	err := r.sqliteRows.Close()
	r.execution += time.Since(start)
	r.trace.recordSQL(r.span, r.execution, errors.Join(r.readErr, err))
	return err
}
