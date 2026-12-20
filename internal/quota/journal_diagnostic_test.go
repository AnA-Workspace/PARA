package quota

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// This test-only driver times calls below database/sql's pool. Reserve and
// Settle still execute their production SQL and transaction boundaries.
type quotaTimingDriver struct{ sqlite.Driver }

type quotaTimingConn struct {
	driver.Conn
	driver.ExecerContext
	driver.QueryerContext
	driver.ConnBeginTx
}

func (d *quotaTimingDriver) Open(dsn string) (driver.Conn, error) {
	c, err := d.Driver.Open(dsn)
	if err != nil {
		return nil, err
	}
	return &quotaTimingConn{c, c.(driver.ExecerContext), c.(driver.QueryerContext), c.(driver.ConnBeginTx)}, nil
}

type quotaTimingKey struct{}

type quotaTiming struct {
	reserveStart, settleStart   time.Time
	reserve, begin, sql, commit time.Duration
	settle, settleAutocommit    time.Duration
	reserveQueue, settleQueue   time.Duration
}

type quotaTimingTx struct {
	driver.Tx
	began  time.Time
	sample *quotaTiming
}

func (tx quotaTimingTx) Commit() error {
	start := time.Now()
	tx.sample.sql = start.Sub(tx.began)
	err := tx.Tx.Commit()
	tx.sample.commit = time.Since(start)
	return err
}

func (c *quotaTimingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	start := time.Now()
	tx, err := c.ConnBeginTx.BeginTx(ctx, opts)
	began := time.Now()
	sample, timed := ctx.Value(quotaTimingKey{}).(*quotaTiming)
	if !timed || err != nil {
		return tx, err
	}
	sample.begin = began.Sub(start)
	sample.reserveQueue = start.Sub(sample.reserveStart)
	return quotaTimingTx{tx, began, sample}, nil
}

func (c *quotaTimingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	result, err := c.ExecerContext.ExecContext(ctx, query, args)
	if sample, timed := ctx.Value(quotaTimingKey{}).(*quotaTiming); timed && !sample.settleStart.IsZero() {
		sample.settleQueue = start.Sub(sample.settleStart)
		sample.settleAutocommit = time.Since(start)
	}
	return result, err
}

var registerQuotaTimingDriver sync.Once

// TestQuotaJournalDiagnostic is opt-in and changes PRAGMAs only on fresh
// disposable databases. Run one mode per process on the baseline volume.
func TestQuotaJournalDiagnostic(t *testing.T) {
	mode := os.Getenv("PARA_QUOTA_JOURNAL_DIAGNOSTIC")
	if mode == "" {
		t.Skip("set PARA_QUOTA_JOURNAL_DIAGNOSTIC to delete, wal, or wal-manual")
	}
	journal, autocheckpoint := mode, 1000
	switch mode {
	case "delete", "wal":
	case "wal-manual":
		journal, autocheckpoint = "wal", 0
	default:
		t.Fatalf("unknown journal experiment %q", mode)
	}
	ctx := t.Context()
	driverName := "quota-journal-diagnostic"
	registerQuotaTimingDriver.Do(func() { sql.Register(driverName, &quotaTimingDriver{}) })
	path := filepath.Join(t.TempDir(), "quota.db")
	uri := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open(driverName, uri.String()+"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode="+journal); err != nil {
		t.Fatal(err)
	}
	if mode == "wal-manual" {
		if _, err := db.ExecContext(ctx, "PRAGMA wal_autocheckpoint=0"); err != nil {
			t.Fatal(err)
		}
	}
	for pragma, want := range map[string]any{"journal_mode": journal, "synchronous": int64(2), "wal_autocheckpoint": int64(autocheckpoint), "busy_timeout": int64(5000)} {
		var got any
		if err := db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil || got != want {
			t.Fatalf("PRAGMA %s: got %v (%v), want %v", pragma, got, err, want)
		}
	}
	if err := migrate(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("PARA_QUOTA_COVERING_INDEX") == "1" {
		// Keep the production query and schema untouched. Substituting the
		// index on this scratch DB guarantees the planner can cover tokens.
		if _, err := db.ExecContext(ctx, `DROP INDEX quota_bucket;
CREATE INDEX quota_bucket ON quota_usage(bucket, at_ns, tokens)`); err != nil {
			t.Fatal(err)
		}
		t.Log("using disposable covering index (bucket, at_ns, tokens)")
	}
	checkpoint := func(label string) {
		var busy, frames, copied int
		start := time.Now()
		if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &copied); err != nil || busy != 0 || copied != frames {
			t.Fatalf("%s checkpoint: busy=%d frames=%d copied=%d err=%v", label, busy, frames, copied, err)
		}
		t.Logf("%s passive checkpoint: %s, busy=%d frames=%d copied=%d", label, time.Since(start), busy, frames, copied)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if value := os.Getenv("PARA_QUOTA_EXPIRED_ROWS"); value != "" && value != "0" {
		now = now.Truncate(24 * time.Hour).Add(30 * time.Second)
	}
	limits := Limits{RPM: 1_000_000_000, RPD: 1_000_000_000, TPM: 1_000_000_000}
	switch mode := os.Getenv("PARA_QUOTA_LIMITS"); mode {
	case "", "all":
	case "rpd":
		limits.RPM, limits.TPM = 0, 0
	case "rpm-tpm":
		limits.RPD = 0
	case "rpm":
		limits.RPD, limits.TPM = 0, 0
	default:
		t.Fatalf("unknown quota limits %q", mode)
	}
	cleanup := false
	for _, window := range []struct {
		env  string
		rows int
		age  time.Duration
	}{
		{"PARA_QUOTA_OLDER_ROWS", 10000, time.Hour},
		{"PARA_QUOTA_RECENT_ROWS", 0, time.Second},
		{"PARA_QUOTA_EXPIRED_ROWS", 0, 13 * time.Hour},
	} {
		if value := os.Getenv(window.env); value != "" {
			var err error
			window.rows, err = strconv.Atoi(value)
			if err != nil || window.rows < 0 {
				t.Fatalf("%s must be a non-negative integer", window.env)
			}
		}
		if _, err := db.ExecContext(ctx, `WITH RECURSIVE seed(n) AS (
  SELECT 1 WHERE ?>0 UNION ALL SELECT n+1 FROM seed WHERE n<?
) INSERT INTO quota_usage(bucket,at_ns,tokens,pending)
  SELECT 'shared', ?, 16, 0 FROM seed`, window.rows, window.rows, now.Add(-window.age).UnixNano()); err != nil {
			t.Fatal(err)
		}
		t.Logf("seeded %d rows aged %s", window.rows, window.age)
		if window.env == "PARA_QUOTA_EXPIRED_ROWS" {
			cleanup = window.rows > 0
		}
	}
	if journal == "wal" {
		checkpoint("before load")
	}
	t.Logf("journal=%s synchronous=FULL(2) wal_autocheckpoint=%d busy_timeout=5000ms", journal, autocheckpoint)
	store := &Store{db: db, now: func() time.Time { return now }}
	if cleanup {
		// Measure the first reserve at day rollover separately from steady state.
		// All earlier-day seed rows are outside the settlement window.
		sample := quotaTiming{reserveStart: time.Now()}
		reservation, err := store.Reserve(context.WithValue(ctx, quotaTimingKey{}, &sample), "shared", limits, 16)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("rollover reserve: total=%s SQL=%s COMMIT=%s", time.Since(sample.reserveStart), sample.sql, sample.commit)
		var remaining int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM quota_usage WHERE at_ns < ?`, now.Truncate(24*time.Hour).UnixNano()).Scan(&remaining); err != nil || remaining != 0 {
			t.Fatalf("expired rows after rollover: %d: %v", remaining, err)
		}
		if err := reservation.Cancel(ctx); err != nil {
			t.Fatal(err)
		}
	}
	const workers, pairs = 32, 1200
	samples := make([]quotaTiming, pairs)
	t.Logf("limits: %+v", limits)
	before := db.Stats()
	start := time.Now()
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < pairs; i += workers {
				sample := &samples[i]
				reserveCtx := context.WithValue(ctx, quotaTimingKey{}, sample)
				sample.reserveStart = time.Now()
				reservation, err := store.Reserve(reserveCtx, "shared", limits, 16)
				sample.reserve = time.Since(sample.reserveStart)
				if err != nil {
					t.Error(err)
					return
				}
				sample.settleStart = time.Now()
				if err := reservation.Settle(reserveCtx, 12); err != nil {
					t.Error(err)
					return
				}
				sample.settle = time.Since(sample.settleStart)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	elapsed, after := time.Since(start), db.Stats()
	var rows, settled int
	if err := db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE tokens=12 AND pending=0)
 FROM quota_usage WHERE at_ns=?`, now.UnixNano()).Scan(&rows, &settled); err != nil || rows != pairs || settled != pairs {
		t.Fatalf("settled %d of %d rows, want %d: %v", settled, rows, pairs, err)
	}
	t.Logf("workers=%d pairs=%d elapsed=%s pool waits=%d pool wait mean/pair=%s", workers, pairs, elapsed,
		after.WaitCount-before.WaitCount, (after.WaitDuration-before.WaitDuration)/pairs)
	for _, metric := range []struct {
		name string
		get  func(quotaTiming) time.Duration
	}{
		{"reserve total", func(s quotaTiming) time.Duration { return s.reserve }},
		{"reserve entry to driver (incl. pool queue)", func(s quotaTiming) time.Duration { return s.reserveQueue }},
		{"reserve BEGIN IMMEDIATE", func(s quotaTiming) time.Duration { return s.begin }},
		{"reserve SQL body", func(s quotaTiming) time.Duration { return s.sql }},
		{"reserve COMMIT", func(s quotaTiming) time.Duration { return s.commit }},
		{"settle total", func(s quotaTiming) time.Duration { return s.settle }},
		{"settle entry to driver (incl. pool queue)", func(s quotaTiming) time.Duration { return s.settleQueue }},
		{"settle UPDATE incl. autocommit", func(s quotaTiming) time.Duration { return s.settleAutocommit }},
		{"pair total", func(s quotaTiming) time.Duration { return s.reserve + s.settle }},
		{"pair entry to driver (incl. pool queue)", func(s quotaTiming) time.Duration { return s.reserveQueue + s.settleQueue }},
		{"pair driver service", func(s quotaTiming) time.Duration { return s.begin + s.sql + s.commit + s.settleAutocommit }},
	} {
		values := make([]time.Duration, pairs)
		var sum time.Duration
		for i, sample := range samples {
			values[i] = metric.get(sample)
			sum += values[i]
		}
		slices.Sort(values)
		t.Logf("%s: mean=%s p95=%s p99=%s max=%s", metric.name, sum/pairs, values[(95*pairs+99)/100-1], values[(99*pairs+99)/100-1], values[pairs-1])
	}
	if journal == "wal" {
		info, err := os.Stat(path + "-wal")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("WAL before final passive checkpoint: %d bytes", info.Size())
		checkpoint("after load")
	}
}
