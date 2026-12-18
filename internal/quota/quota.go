// Package quota tracks shared provider budgets in SQLite. Use a stable, non-secret
// group name and the same limits for all models drawing from the same budget.
package quota

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

var (
	// ErrLimited means a group budget is exhausted or the group is cooling down.
	ErrLimited = errors.New("quota exhausted or cooling down")
	// ErrClosed means the reservation was finalized or its settlement window elapsed.
	ErrClosed = errors.New("reservation finalized or expired")
)

// Limits apply to a rolling minute and a UTC calendar day. Zero omits a
// dimension; at least one positive limit is required.
type Limits struct{ RPM, RPD, TPM int }

// Store is a concurrent quota store. Separate stores can share a database file.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open opens a SQLite file, or :memory: for tests.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("empty quota database path")
	}
	dsn := path
	if path != ":memory:" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
		dsn = uri.String()
	}
	db, err := sql.Open("sqlite", dsn+"?_txlock=immediate&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS quota_usage (
 id INTEGER PRIMARY KEY AUTOINCREMENT, bucket TEXT NOT NULL,
 at_ns INTEGER NOT NULL, tokens INTEGER NOT NULL, pending INTEGER NOT NULL);
 CREATE INDEX IF NOT EXISTS quota_bucket ON quota_usage(bucket, at_ns);
 CREATE INDEX IF NOT EXISTS quota_time ON quota_usage(at_ns);
 CREATE TABLE IF NOT EXISTS quota_cooldown (bucket TEXT PRIMARY KEY, until_ns INTEGER NOT NULL);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db, time.Now}, nil
}

// Close closes the store and leaves outstanding reservations charged.
func (s *Store) Close() error { return s.db.Close() }

// Cooldown blocks reservations until the absolute Retry-After deadline. A
// shorter subsequent deadline never overrides a longer one.
func (s *Store) Cooldown(ctx context.Context, group string, until time.Time) error {
	if group == "" {
		return errors.New("empty quota group")
	}
	if !until.After(s.now()) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO quota_cooldown VALUES (?,?)
 ON CONFLICT(bucket) DO UPDATE SET until_ns=max(until_ns,excluded.until_ns)`, group, until.UnixNano())
	return err
}

// Reservation represents a single upstream attempt. Finalize it with Settle
// after dispatch or with Cancel when dispatch never started.
type Reservation struct {
	store *Store
	id    int64
}

// Charges count immediately, even after a crash. After ten minutes they become
// immutable without a sweeper. Each usage window starts at reservation time.
const settlementWindow = 10 * time.Minute

// Reserve atomically charges one request and an estimated total token count.
// Dispatch only after success. Use a positive estimate and reserve separately
// for every attempt, including retries. ErrLimited also covers provider cooldowns.
func (s *Store) Reserve(ctx context.Context, group string, l Limits, estimate int) (*Reservation, error) {
	if group == "" || l.RPM < 0 || l.RPD < 0 || l.TPM < 0 || l == (Limits{}) || estimate <= 0 {
		return nil, errors.New("invalid quota reservation")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// BEGIN IMMEDIATE acquires the writer lock before reading the quota clock.
	now := s.now().UTC()
	day := now.Truncate(24 * time.Hour).UnixNano()
	minute := now.Add(-time.Minute).UnixNano()
	if _, err = tx.ExecContext(ctx, `DELETE FROM quota_usage WHERE at_ns < ?`, min(day, now.Add(-settlementWindow).UnixNano())); err != nil {
		return nil, err
	}
	var rpm, rpd, tpm int
	var blocked bool
	err = tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE at_ns > ?),
 count(*) FILTER (WHERE at_ns >= ?),coalesce(sum(tokens) FILTER (WHERE at_ns > ? AND ? > 0),0),
 EXISTS(SELECT 1 FROM quota_cooldown WHERE bucket=? AND until_ns>?)
 FROM quota_usage WHERE bucket=?`, minute, day, minute, l.TPM, group, now.UnixNano(), group).Scan(&rpm, &rpd, &tpm, &blocked)
	if err != nil {
		return nil, err
	}
	if blocked || l.RPM > 0 && rpm >= l.RPM || l.RPD > 0 && rpd >= l.RPD || l.TPM > 0 && estimate > l.TPM-tpm {
		return nil, ErrLimited
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO quota_usage(bucket,at_ns,tokens,pending) VALUES (?,?,?,1)`, group, now.UnixNano(), estimate)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &Reservation{s, id}, nil
}

// Settle replaces the estimate with reported total tokens. Pass zero for
// unknown usage (including interrupted calls) to retain the estimate.
func (r *Reservation) Settle(ctx context.Context, actual int) error {
	if actual < 0 {
		return errors.New("negative token count")
	}
	return r.finish(ctx, `UPDATE quota_usage SET pending=0,tokens=coalesce(nullif(?,0),tokens)`, actual)
}

// Cancel releases both charges. Only call if dispatch never started.
func (r *Reservation) Cancel(ctx context.Context) error {
	return r.finish(ctx, `DELETE FROM quota_usage`)
}

func (r *Reservation) finish(ctx context.Context, query string, args ...any) error {
	args = append(args, r.id, r.store.now().Add(-settlementWindow).UnixNano())
	res, err := r.store.db.ExecContext(ctx, query+` WHERE id=? AND pending=1 AND at_ns>?`, args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return ErrClosed
	}
	return err
}
