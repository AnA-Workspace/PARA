package quota

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This fixture intentionally uses the pre-versioning DDL, not quota.Open.
const legacyDDL = `CREATE TABLE quota_usage (
 id INTEGER PRIMARY KEY AUTOINCREMENT, bucket TEXT NOT NULL,
 at_ns INTEGER NOT NULL, tokens INTEGER NOT NULL, pending INTEGER NOT NULL);
 CREATE INDEX quota_bucket ON quota_usage(bucket, at_ns);
 CREATE INDEX quota_time ON quota_usage(at_ns);
 CREATE TABLE quota_cooldown (bucket TEXT PRIMARY KEY, until_ns INTEGER NOT NULL);`

func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := openDB(path, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func execSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func checkVersion(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&got); err != nil || got != want {
		t.Fatalf("user_version = %d, want %d (error: %v)", got, want, err)
	}
}

func TestMigrateLegacyPreservesQuota(t *testing.T) {
	for _, explicit := range []bool{true, false} {
		name := "startup"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			until := now.Add(2 * time.Minute)
			path := filepath.Join(t.TempDir(), "legacy #1.db")
			raw := openRaw(t, path)
			execSQL(t, raw, legacyDDL)
			execSQL(t, raw, `INSERT INTO quota_usage VALUES
 (10, 'usage', ?, 7, 0), (11, 'usage', ?, 13, 1), (12, 'usage', ?, 9, 0)`,
				now.Add(-20*time.Second).UnixNano(), now.Add(-10*time.Second).UnixNano(), now.Add(-time.Hour).UnixNano())
			execSQL(t, raw, `INSERT INTO quota_cooldown VALUES ('cooldown', ?)`, until.UnixNano())
			checkVersion(t, raw, 0)
			if explicit {
				if err := Migrate(ctx, path); err != nil {
					t.Fatal(err)
				}
				checkVersion(t, raw, SchemaVersion)
			}
			s := openTest(t, path, &now)
			checkVersion(t, raw, SchemaVersion)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(ctx, path); err != nil {
				t.Fatal(err)
			}
			s = openTest(t, path, &now)
			usage, err := s.Snapshot(ctx, "usage", Limits{})
			if err != nil || usage.RequestsMinute != 2 || usage.RequestsDay != 3 || usage.TokensMinute != 20 {
				t.Fatalf("usage changed after migration and restart: %+v, %v", usage, err)
			}
			var pending int
			if err := raw.QueryRowContext(ctx, `SELECT pending FROM quota_usage WHERE id=11`).Scan(&pending); err != nil || pending != 1 {
				t.Fatalf("pending reservation changed after migration and restart: %d, %v", pending, err)
			}
			cooldown, err := s.Snapshot(ctx, "cooldown", Limits{})
			if err != nil || !cooldown.CooldownUntil.Equal(until) {
				t.Fatalf("cooldown changed after migration and restart: %+v, %v", cooldown, err)
			}
			for _, limit := range []Limits{{RPM: 2}, {RPD: 3}, {TPM: 20}} {
				if _, err := s.Reserve(ctx, "usage", limit, 1); !errors.Is(err, ErrLimited) {
					t.Fatalf("legacy usage should exhaust %+v, got %v", limit, err)
				}
			}
			limits := Limits{RPD: 1}
			if _, err := s.Reserve(ctx, "cooldown", limits, 1); !errors.Is(err, ErrLimited) {
				t.Fatalf("legacy cooldown should block reservation, got %v", err)
			}
			now = until
			r, err := s.Reserve(ctx, "cooldown", limits, 1)
			if err != nil || r.id <= 12 {
				t.Fatalf("reservation should resume at the saved deadline and continue the ID sequence, got %v, %v", r, err)
			}
		})
	}
}

func TestRejectUnknownQuotaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	raw := openRaw(t, path)
	execSQL(t, raw, `PRAGMA user_version = 42`)
	if err := Migrate(t.Context(), path); err == nil || !strings.Contains(err.Error(), "unsupported quota schema version 42") {
		t.Fatalf("Migrate: expected unknown-version error, got %v", err)
	}
	if s, err := Open(path); err == nil || !strings.Contains(err.Error(), "unsupported quota schema version 42") {
		if s != nil {
			s.Close()
		}
		t.Fatalf("Open: expected unknown-version error, got %v", err)
	}
	checkVersion(t, raw, 42)
	var objects int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_schema`).Scan(&objects); err != nil || objects != 0 {
		t.Fatalf("unknown schema was modified: %d objects, error %v", objects, err)
	}
}

func TestMigrateRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "collision.db")
	raw := openRaw(t, path)
	execSQL(t, raw, legacyDDL)
	execSQL(t, raw, `DROP INDEX quota_bucket; DROP INDEX quota_time; CREATE TABLE quota_time (other INTEGER)`)
	if err := Migrate(t.Context(), path); err == nil {
		t.Fatal("expected migration to fail on the second index")
	}
	checkVersion(t, raw, 0)
	var count int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name='quota_bucket'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("first index was not rolled back: %d objects, error %v", count, err)
	}
}

func TestPaidSchemaMigrationReopenAndInterruptedRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.db")
	raw := openRaw(t, path)
	execSQL(t, raw, legacyDDL)
	execSQL(t, raw, `PRAGMA user_version=1`)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Migrate(ctx, path); err == nil {
		t.Fatal("canceled migration unexpectedly succeeded")
	}
	checkVersion(t, raw, 1)
	var paidTables int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('paid_budget','paid_attempt')`).Scan(&paidTables); err != nil || paidTables != 0 {
		t.Fatalf("interrupted migration left paid tables: %d, %v", paidTables, err)
	}
	if err := Migrate(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	checkVersion(t, raw, SchemaVersion)
	if err := Migrate(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	q, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	paid, err := OpenPaid(path)
	if err != nil {
		t.Fatal(err)
	}
	defer paid.Close()
	for typ, id := range map[string]string{"project": "p", "api_key": "k", "provider_account": "a"} {
		if err := paid.SetBudget(t.Context(), typ, id, "USD", 3); err != nil {
			t.Fatal(err)
		}
	}
	if err := paid.ReservePaid(t.Context(), "reopen", PaidScope{"p", "k", "a"}, "USD", 2); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateRequiresExistingQuotaDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	if err := Migrate(t.Context(), path); err == nil {
		t.Fatal("migration must require an existing quota file")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("migration unexpectedly created a new file: %v", err)
	}
	raw := openRaw(t, path)
	execSQL(t, raw, `CREATE TABLE quota_usage (wrong_column INTEGER)`)
	if err := Migrate(t.Context(), path); err == nil {
		t.Fatal("migration must reject an incomplete quota schema")
	}
	if s, err := Open(path); err == nil {
		s.Close()
		t.Fatal("opening an incomplete quota DB must not create missing tables")
	}
	execSQL(t, raw, `CREATE TABLE quota_cooldown (bucket TEXT PRIMARY KEY, until_ns INTEGER NOT NULL)`)
	if err := Migrate(t.Context(), path); err == nil || !strings.Contains(err.Error(), "invalid quota schema") {
		t.Fatalf("expected schema error for malformed quota_usage table, got %v", err)
	}
	checkVersion(t, raw, 0)
}
