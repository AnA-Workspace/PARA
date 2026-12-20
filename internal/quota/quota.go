// Package quota tracks shared provider budgets in SQLite. Use a stable, non-secret
// group name and the same limits for all models drawing from the same budget.
package quota

import (
	"context"
	"database/sql"
	"errors"
	"time"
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

// Open opens a SQLite file (or :memory: for tests), creating it if necessary
// and migrating the legacy schema before serving requests.
func Open(path string) (*Store, error) {
	db, err := openDB(path, true)
	if err != nil {
		return nil, err
	}
	if err := migrate(context.Background(), db, true); err != nil {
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
	var rpm, tpm int
	var dailyLimitReached, blocked bool
	// Scan only recent rows for minute usage. The daily check needs only the
	// existence of the limit-th row, which the (bucket, at_ns) index covers.
	err = tx.QueryRowContext(ctx, `SELECT count(*),
  coalesce(sum(tokens) FILTER (WHERE :tpm>0),0),
  CASE WHEN :rpd>0 THEN EXISTS(SELECT 1 FROM quota_usage
    WHERE bucket=:bucket AND at_ns>=:day LIMIT 1 OFFSET (:rpd-1)) ELSE 0 END,
  EXISTS(SELECT 1 FROM quota_cooldown WHERE bucket=:bucket AND until_ns>:now)
  FROM quota_usage WHERE bucket=:bucket AND at_ns>:minute AND (:rpm>0 OR :tpm>0)`,
		sql.Named("bucket", group), sql.Named("day", day), sql.Named("minute", minute), sql.Named("now", now.UnixNano()),
		sql.Named("rpm", l.RPM), sql.Named("rpd", l.RPD), sql.Named("tpm", l.TPM)).Scan(&rpm, &tpm, &dailyLimitReached, &blocked)
	if err != nil {
		return nil, err
	}
	if blocked || dailyLimitReached || l.RPM > 0 && rpm >= l.RPM || l.TPM > 0 && estimate > l.TPM-tpm {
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
