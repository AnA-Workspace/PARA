package quota

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"para/internal/catalog"
	"para/internal/operator"
)

// Exercise the on-disk formats together without starting a server or opening
// the restored quota file with code that would migrate it again.
func TestLegacyVolumeUpgradeAndRestore(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	until := now.Add(2 * time.Minute)
	const group = "legacy-shared"
	const token = "para_abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ"
	const keyID = "0123456789abcdef0123456789abcdef"
	const quotaFile = "para.db"
	const operatorFile = quotaFile + ".operator.db"
	// No version field: the original YAML is interpreted as v1. Generate fresh
	// evidence dates for the offline catalog check independently of the quota clock.
	configYAML := fmt.Sprintf(`server:
  db_path: para.db
  api_key_env: PARA_FIXTURE_ROUTER_KEY
providers:
  - id: groq
    enabled: true
    api_key_env: PARA_FIXTURE_GROQ_KEY
    no_paid_overflow: true
    group: %s
    limits: {rpm: 10, rpd: 20, tpm: 30}
    models:
      - {id: fixture-model, free_verified: true, data_use: no_train, evidence: 'https://console.groq.com/docs', verified_at: '%s'}
`, group, time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly))
	t.Setenv("PARA_FIXTURE_ROUTER_KEY", "synthetic-router-key")
	t.Setenv("PARA_FIXTURE_GROQ_KEY", "synthetic-env-key")

	backup := t.TempDir()
	if err := os.WriteFile(filepath.Join(backup, "config.yaml"), []byte(configYAML), 0600); err != nil {
		t.Fatal(err)
	}
	legacyQuota := openRaw(t, filepath.Join(backup, quotaFile))
	execSQL(t, legacyQuota, legacyDDL)
	execSQL(t, legacyQuota, `PRAGMA user_version=1`)
	execSQL(t, legacyQuota, `INSERT INTO quota_usage VALUES (10, ?1, ?2, 7, 0), (11, ?1, ?2, 13, 1)`, group, now.Add(-10*time.Second).UnixNano())
	execSQL(t, legacyQuota, `INSERT INTO quota_cooldown VALUES (?,?)`, group, until.UnixNano())
	if err := legacyQuota.Close(); err != nil {
		t.Fatal(err)
	}
	// Operator layout present alongside quota v1, before the paid ledger.
	legacyOperator := openRaw(t, filepath.Join(backup, operatorFile))
	execSQL(t, legacyOperator, `CREATE TABLE provider_credentials (provider TEXT PRIMARY KEY, secret TEXT NOT NULL);
 CREATE TABLE client_keys (id TEXT NOT NULL PRIMARY KEY, label TEXT NOT NULL, created_ns INTEGER NOT NULL, digest BLOB NOT NULL UNIQUE);
 CREATE TABLE routing_override (singleton INTEGER PRIMARY KEY CHECK (singleton=1), strategy TEXT NOT NULL);
 CREATE TABLE codex_preference (singleton INTEGER PRIMARY KEY CHECK(singleton=1), enabled INTEGER NOT NULL);
 CREATE TABLE hoj_override (singleton INTEGER PRIMARY KEY CHECK(singleton=1), settings BLOB NOT NULL);
 INSERT INTO provider_credentials VALUES ('groq', 'synthetic-saved-key'), ('gemini', '');
 INSERT INTO routing_override VALUES (1, 'fastest');
 INSERT INTO codex_preference VALUES (1, 0);
 INSERT INTO hoj_override VALUES (1, '{"Enabled":false,"Limits":{"RPM":7}}');`)
	digest := sha256.Sum256([]byte(token))
	execSQL(t, legacyOperator, `INSERT INTO client_keys VALUES (?, 'Legacy client', 123456789, ?)`, keyID, digest[:])
	if err := legacyOperator.Close(); err != nil {
		t.Fatal(err)
	}

	openVolume := func(t *testing.T, dir string) (string, *operator.Store) {
		t.Helper()
		ctx := t.Context()
		configPath := filepath.Join(dir, "config.yaml")
		file, err := catalog.Read(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if file.Server.DBPath != quotaFile {
			t.Fatalf("legacy db_path = %q, want %q", file.Server.DBPath, quotaFile)
		}
		// Relative paths in the fixture are rooted at the simulated server working directory.
		path := filepath.Join(dir, file.Server.DBPath)
		state, err := operator.Open(path + ".operator.db")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { state.Close() })
		credentials, err := state.Credentials(ctx)
		if cleared, ok := credentials["gemini"]; err != nil || !ok || cleared != "" {
			t.Fatalf("saved credential deletion marker missing: %v", err)
		}
		hoj, err := state.HOJ(ctx)
		if err != nil || hoj == nil || hoj.Enabled || hoj.Limits.RPM != 7 {
			t.Fatalf("legacy HOJ draft was not preserved: %v", err)
		}
		cfg, err := file.WithCredentials(credentials).Resolve(hoj)
		if err != nil {
			t.Fatal(err)
		}
		candidates := cfg.Candidates(catalog.Auto)
		if !slices.Equal(cfg.Models(), []string{catalog.Auto, "groq/fixture-model"}) || len(candidates) != 1 ||
			candidates[0].Group != group || candidates[0].APIKey != "synthetic-saved-key" || cfg.Listen != "127.0.0.1:8080" {
			t.Fatal("legacy config did not retain listener default, model, quota group and saved credential precedence")
		}
		if keys, err := state.ListKeys(ctx); err != nil || len(keys) != 1 || keys[0].ID != keyID || keys[0].Label != "Legacy client" || keys[0].CreatedAt.UnixNano() != 123456789 {
			t.Fatalf("legacy client key metadata: %v (%v)", keys, err)
		}
		if valid, err := state.Authenticate(ctx, token); err != nil || !valid {
			t.Fatalf("legacy client key rejected: %v", err)
		}
		if strategy, err := state.Strategy(ctx); err != nil || strategy != "fastest" {
			t.Fatalf("legacy routing override: %q (%v)", strategy, err)
		}
		if enabled, saved, err := state.CodexPreference(ctx); err != nil || enabled || !saved {
			t.Fatalf("legacy Codex preference: enabled=%t saved=%t (%v)", enabled, saved, err)
		}
		if data, err := os.ReadFile(configPath); err != nil || !bytes.Equal(data, []byte(configYAML)) {
			t.Fatalf("legacy YAML was not preserved: %v", err)
		}
		return path, state
	}

	working := t.TempDir()
	if err := os.CopyFS(working, os.DirFS(backup)); err != nil {
		t.Fatal(err)
	}
	t.Run("upgrade working copy", func(t *testing.T) {
		path, state := openVolume(t, working)
		store := openTest(t, path, &now)
		raw := openRaw(t, path)
		checkVersion(t, raw, SchemaVersion)
		view, err := store.Snapshot(t.Context(), group, Limits{})
		if err != nil || view.RequestsMinute != 2 || view.RequestsDay != 2 || view.TokensMinute != 20 || !view.CooldownUntil.Equal(until) {
			t.Fatalf("upgraded quota: %+v (%v)", view, err)
		}
		if _, err := store.Reserve(t.Context(), group, Limits{RPM: 10}, 1); !errors.Is(err, ErrLimited) {
			t.Fatalf("upgraded cooldown did not block reservation: %v", err)
		}
		var pending int
		if err := raw.QueryRow(`SELECT pending FROM quota_usage WHERE id=11`).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("upgraded reservation lost pending state: %d (%v)", pending, err)
		}
		// Changes after the backup must not appear after restoring it.
		if _, err := store.Reserve(t.Context(), "post-upgrade", Limits{RPM: 10}, 1); err != nil {
			t.Fatal(err)
		}
		if err := store.Cooldown(t.Context(), group, until.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := state.SetStrategy(t.Context(), "weighted"); err != nil {
			t.Fatal(err)
		}
	})

	restored := t.TempDir()
	if err := os.CopyFS(restored, os.DirFS(backup)); err != nil {
		t.Fatal(err)
	}
	path, _ := openVolume(t, restored)
	raw := openRaw(t, path)
	checkVersion(t, raw, 1)
	var integrity string
	if err := raw.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("restored quota integrity: %q (%v)", integrity, err)
	}
	var rows, tokens, pending int
	if err := raw.QueryRow(`SELECT count(*), sum(tokens), sum(pending) FROM quota_usage WHERE bucket=?`, group).Scan(&rows, &tokens, &pending); err != nil || rows != 2 || tokens != 20 || pending != 1 {
		t.Fatalf("restored quota charges: rows=%d tokens=%d pending=%d (%v)", rows, tokens, pending, err)
	}
	if err := raw.QueryRow(`SELECT count(*) FROM quota_usage WHERE bucket='post-upgrade'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("post-upgrade charges appeared after restore: %d (%v)", rows, err)
	}
	var deadline int64
	if err := raw.QueryRow(`SELECT until_ns FROM quota_cooldown WHERE bucket=?`, group).Scan(&deadline); err != nil || deadline != until.UnixNano() {
		t.Fatalf("restored cooldown deadline: %d (%v)", deadline, err)
	}
	var paidTables int
	if err := raw.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('paid_budget','paid_attempt')`).Scan(&paidTables); err != nil || paidTables != 0 {
		t.Fatalf("restored v1 backup contains v2 ledger tables: %d (%v)", paidTables, err)
	}
}
