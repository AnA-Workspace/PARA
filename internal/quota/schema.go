package quota

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// SchemaVersion is the supported PRAGMA user_version of a quota database.
const SchemaVersion = 2

// Migrate upgrades an existing legacy quota file without changing usage or
// cooldown rows. It is safe to repeat and never creates a missing database.
func Migrate(ctx context.Context, path string) error {
	db, err := openDB(path, false)
	if err != nil {
		return err
	}
	defer db.Close()
	return migrate(ctx, db, false)
}

func openDB(path string, create bool) (*sql.DB, error) {
	if path == "" || !create && path == ":memory:" {
		return nil, errors.New("quota migration requires an existing database file")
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
	dsn += "?_txlock=immediate&_pragma=busy_timeout(5000)"
	if !create {
		dsn += "&mode=rw"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func migrate(ctx context.Context, db *sql.DB, create bool) error {
	// BEGIN IMMEDIATE serializes the version read and any schema writes with
	// other PARA processes opening (or using) the same database.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version != 0 && version != 1 && version != SchemaVersion {
		return fmt.Errorf("unsupported quota schema version %d (supported: %d)", version, SchemaVersion)
	}
	if create && version == 0 {
		var empty bool
		if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*')`).Scan(&empty); err != nil {
			return err
		}
		if empty {
			if _, err := tx.ExecContext(ctx, `CREATE TABLE quota_usage (
 id INTEGER PRIMARY KEY AUTOINCREMENT, bucket TEXT NOT NULL,
 at_ns INTEGER NOT NULL, tokens INTEGER NOT NULL, pending INTEGER NOT NULL);
 CREATE TABLE quota_cooldown (bucket TEXT PRIMARY KEY, until_ns INTEGER NOT NULL);`); err != nil {
				return err
			}
		}
	}
	// Do not invent missing tables (and silently drop their quota effects) in
	// nonempty databases. The two legacy tables already have the v1 layout.
	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema
 WHERE type='table' AND name IN ('quota_usage', 'quota_cooldown')`).Scan(&tables); err != nil {
		return err
	}
	if tables != 2 {
		return errors.New("database is missing quota tables")
	}
	for _, query := range []string{
		`SELECT id, bucket, at_ns, tokens, pending FROM quota_usage LIMIT 0`,
		`SELECT bucket, until_ns FROM quota_cooldown LIMIT 0`,
	} {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return fmt.Errorf("invalid quota schema: %w", err)
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	if version == 0 {
		if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS quota_bucket ON quota_usage(bucket, at_ns);
 CREATE INDEX IF NOT EXISTS quota_time ON quota_usage(at_ns);`); err != nil {
			return err
		}
	}
	if version < 2 {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE paid_budget (scope_type TEXT NOT NULL, scope_id TEXT NOT NULL, currency TEXT NOT NULL, limit_micros INTEGER NOT NULL CHECK(limit_micros>=0), PRIMARY KEY(scope_type,scope_id));
 CREATE TABLE paid_attempt (attempt_id TEXT PRIMARY KEY, project_id TEXT NOT NULL, api_key_id TEXT NOT NULL, account_id TEXT NOT NULL, currency TEXT NOT NULL, reserved_micros INTEGER NOT NULL, actual_micros INTEGER, status TEXT NOT NULL CHECK(status IN ('pending','uncertain','settled','refunded')), created_ns INTEGER NOT NULL);`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `PRAGMA user_version = 2`); err != nil {
			return err
		}
	}
	return tx.Commit()
}
