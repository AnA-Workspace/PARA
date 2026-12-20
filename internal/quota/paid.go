package quota

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"time"
)

// Price is a versioned, single-currency token price in micros per million tokens.
// Input and output rates are summed before rounding up; MinimumMicros is then applied.
type Price struct {
	Version                int
	Currency               string
	InputMicrosPerMillion  int64
	OutputMicrosPerMillion int64
	MinimumMicros          int64
	EffectiveAt            time.Time
	ExpiresAt              time.Time
}

var ErrPaidDenied = errors.New("paid reservation denied")

func (p Price) Cost(input, output int64, currency string, now time.Time) (int64, error) {
	if p.Version != 1 || p.Currency == "" || currency != p.Currency || input < 0 || output < 0 || p.InputMicrosPerMillion < 0 || p.OutputMicrosPerMillion < 0 || p.MinimumMicros < 0 || !now.Before(p.ExpiresAt) || now.Before(p.EffectiveAt) || !p.ExpiresAt.After(p.EffectiveAt) {
		return 0, ErrPaidDenied
	}
	if input != 0 && p.InputMicrosPerMillion > math.MaxInt64/input || output != 0 && p.OutputMicrosPerMillion > math.MaxInt64/output {
		return 0, ErrPaidDenied
	}
	a, b := input*p.InputMicrosPerMillion, output*p.OutputMicrosPerMillion
	if a > math.MaxInt64-b {
		return 0, ErrPaidDenied
	}
	n := a + b
	cost := n / 1_000_000
	if n%1_000_000 != 0 {
		cost++
	}
	if cost < p.MinimumMicros {
		cost = p.MinimumMicros
	}
	return cost, nil
}

type PaidScope struct{ Project, APIKey, ProviderAccount string }
type PaidLimits struct{ Project, APIKey, ProviderAccount int64 }
type PaidStore struct {
	db  *sql.DB
	now func() time.Time
}

// OpenPaid uses the quota DB file, keeping every constraint and attempt in one SQLite transaction.
func OpenPaid(path string) (*PaidStore, error) {
	if path == "" || path == ":memory:" {
		return nil, errors.New("paid ledger requires the durable quota database path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	dsn := (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String() + "?_txlock=immediate&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var n int
	if err = db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type='table' AND name IN ('paid_budget','paid_attempt')`).Scan(&n); err != nil || n != 2 {
		db.Close()
		return nil, errors.New("paid ledger schema is not initialized; open the quota store first")
	}
	return &PaidStore{db: db, now: time.Now}, nil
}
func (s *PaidStore) Close() error { return s.db.Close() }

func (s *PaidStore) SetBudget(ctx context.Context, typ, id, currency string, limit int64) error {
	if (typ != "project" && typ != "api_key" && typ != "provider_account") || id == "" || currency == "" || limit < 0 {
		return ErrPaidDenied
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO paid_budget VALUES (?,?,?,?) ON CONFLICT(scope_type,scope_id) DO UPDATE SET currency=excluded.currency,limit_micros=excluded.limit_micros`, typ, id, currency, limit)
	return err
}

func (s *PaidStore) ReservePaid(ctx context.Context, attempt string, scope PaidScope, currency string, amount int64) error {
	if attempt == "" || scope.Project == "" || scope.APIKey == "" || scope.ProviderAccount == "" || currency == "" || amount < 0 {
		return ErrPaidDenied
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existing string
	if err = tx.QueryRowContext(ctx, `SELECT status FROM paid_attempt WHERE attempt_id=?`, attempt).Scan(&existing); err == nil {
		return ErrPaidDenied
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO paid_attempt VALUES (?,?,?,?,?,?,NULL,'pending',?)`, attempt, scope.Project, scope.APIKey, scope.ProviderAccount, currency, amount, s.now().UnixNano()); err != nil {
		return err
	}
	for _, item := range []struct{ typ, id string }{{"project", scope.Project}, {"api_key", scope.APIKey}, {"provider_account", scope.ProviderAccount}} {
		var limit int64
		var cur string
		if err = tx.QueryRowContext(ctx, `SELECT limit_micros,currency FROM paid_budget WHERE scope_type=? AND scope_id=?`, item.typ, item.id).Scan(&limit, &cur); err != nil {
			return ErrPaidDenied
		}
		if cur != currency {
			return ErrPaidDenied
		}
		var used int64
		// Sum in Go with a checked bound: SQLite integer SUM can overflow and
		// turn a fail-closed budget decision into a database error.
		rows, queryErr := tx.QueryContext(ctx, `SELECT CASE WHEN status IN ('pending','uncertain') THEN reserved_micros WHEN status='settled' THEN actual_micros ELSE 0 END FROM paid_attempt WHERE attempt_id<>? AND currency=? AND ((?='project' AND project_id=?) OR (?='api_key' AND api_key_id=?) OR (?='provider_account' AND account_id=?))`, attempt, currency, item.typ, item.id, item.typ, item.id, item.typ, item.id)
		if queryErr != nil {
			return queryErr
		}
		for rows.Next() {
			var value int64
			if err = rows.Scan(&value); err != nil {
				rows.Close()
				return err
			}
			if value < 0 || used > math.MaxInt64-value {
				rows.Close()
				return ErrPaidDenied
			}
			used += value
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err = rows.Close(); err != nil {
			return err
		}
		if used < 0 || used > limit || amount > limit-used {
			return ErrPaidDenied
		}
	}
	return tx.Commit()
}

// Settle is idempotent for identical repeats; mismatched repeats and missing attempts fail closed.
func (s *PaidStore) Settle(ctx context.Context, attempt string, actual int64) error {
	if actual < 0 {
		return ErrPaidDenied
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	var prior sql.NullInt64
	if err = tx.QueryRowContext(ctx, `SELECT status,actual_micros FROM paid_attempt WHERE attempt_id=?`, attempt).Scan(&status, &prior); err != nil {
		return ErrPaidDenied
	}
	if status == "settled" {
		if prior.Valid && prior.Int64 == actual {
			return nil
		}
		return ErrPaidDenied
	}
	if status != "pending" && status != "uncertain" {
		return ErrPaidDenied
	}
	if _, err = tx.ExecContext(ctx, `UPDATE paid_attempt SET status='settled',actual_micros=? WHERE attempt_id=?`, actual, attempt); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *PaidStore) CancelBeforeSend(ctx context.Context, attempt string) error {
	r, err := s.db.ExecContext(ctx, `UPDATE paid_attempt SET status='refunded' WHERE attempt_id=? AND status='pending'`, attempt)
	if err != nil {
		return err
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return ErrPaidDenied
	}
	return nil
}
func (s *PaidStore) MarkUncertain(ctx context.Context, attempt string) error {
	r, err := s.db.ExecContext(ctx, `UPDATE paid_attempt SET status='uncertain' WHERE attempt_id=? AND status='pending'`, attempt)
	if err != nil {
		return err
	}
	n, _ := r.RowsAffected()
	if n != 1 {
		return fmt.Errorf("%w: attempt unavailable", ErrPaidDenied)
	}
	return nil
}
