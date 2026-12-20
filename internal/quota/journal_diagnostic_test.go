package quota

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"os"
	"path/filepath"
	"slices"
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
	reserve, begin, sql, commit time.Duration
	settle, settleAutocommit    time.Duration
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
	return quotaTimingTx{tx, began, sample}, nil
}

func (c *quotaTimingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	start := time.Now()
	result, err := c.ExecerContext.ExecContext(ctx, query, args)
	if elapsed, timed := ctx.Value(quotaTimingKey{}).(*time.Duration); timed {
		*elapsed = time.Since(start)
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
	uri := url.URL{Scheme: "file", Path: filepath.Join(t.TempDir(), "quota.db")}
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
	checkpoint := func(label string) {
		var busy, frames, copied int
		start := time.Now()
		if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &copied); err != nil || busy != 0 || copied != frames {
			t.Fatalf("%s checkpoint: busy=%d frames=%d copied=%d err=%v", label, busy, frames, copied, err)
		}
		t.Logf("%s passive checkpoint: %s, busy=%d frames=%d copied=%d", label, time.Since(start), busy, frames, copied)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE seed(n) AS (
  SELECT 1 UNION ALL SELECT n+1 FROM seed WHERE n<10000
) INSERT INTO quota_usage(bucket,at_ns,tokens,pending)
  SELECT 'shared', ?, 16, 0 FROM seed`, now.Add(-time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if journal == "wal" {
		checkpoint("before load")
	}
	t.Logf("journal=%s synchronous=FULL(2) wal_autocheckpoint=%d busy_timeout=5000ms", journal, autocheckpoint)
	store := &Store{db: db, now: func() time.Time { return now }}
	const workers, pairs = 32, 1200
	samples := make([]quotaTiming, pairs)
	limits := Limits{RPM: 1_000_000_000, RPD: 1_000_000_000, TPM: 1_000_000_000}
	before := db.Stats()
	start := time.Now()
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < pairs; i += workers {
				sample := &samples[i]
				reserveCtx := context.WithValue(ctx, quotaTimingKey{}, sample)
				settleCtx := context.WithValue(ctx, quotaTimingKey{}, &sample.settleAutocommit)
				start := time.Now()
				reservation, err := store.Reserve(reserveCtx, "shared", limits, 16)
				sample.reserve = time.Since(start)
				if err != nil {
					t.Error(err)
					return
				}
				start = time.Now()
				if err := reservation.Settle(settleCtx, 12); err != nil {
					t.Error(err)
					return
				}
				sample.settle = time.Since(start)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	elapsed, after := time.Since(start), db.Stats()
	var settled int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM quota_usage WHERE tokens=12 AND pending=0`).Scan(&settled); err != nil || settled != pairs {
		t.Fatalf("settled %d rows, want %d: %v", settled, pairs, err)
	}
	t.Logf("workers=%d pairs=%d elapsed=%s pool waits=%d pool wait mean/pair=%s", workers, pairs, elapsed,
		after.WaitCount-before.WaitCount, (after.WaitDuration-before.WaitDuration)/pairs)
	for _, metric := range []struct {
		name string
		get  func(quotaTiming) time.Duration
	}{
		{"reserve total", func(s quotaTiming) time.Duration { return s.reserve }},
		{"reserve BEGIN IMMEDIATE", func(s quotaTiming) time.Duration { return s.begin }},
		{"reserve SQL body", func(s quotaTiming) time.Duration { return s.sql }},
		{"reserve COMMIT", func(s quotaTiming) time.Duration { return s.commit }},
		{"settle total", func(s quotaTiming) time.Duration { return s.settle }},
		{"settle UPDATE incl. autocommit", func(s quotaTiming) time.Duration { return s.settleAutocommit }},
	} {
		values := make([]time.Duration, pairs)
		var sum time.Duration
		for i, sample := range samples {
			values[i] = metric.get(sample)
			sum += values[i]
		}
		slices.Sort(values)
		t.Logf("%s: mean=%s p95=%s max=%s", metric.name, sum/pairs, values[(95*pairs+99)/100-1], values[pairs-1])
	}
	if journal == "wal" {
		checkpoint("after load")
	}
}
