// Package operator stores client credentials and routing preferences.
package operator

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	// MaxLabelBytes limits the trimmed, UTF-8 encoded key label.
	MaxLabelBytes = 128
	keyPrefix     = "para_"
	keyBytes      = 32
	idBytes       = 16
)

var (
	ErrInvalidLabel    = errors.New("invalid client key label")
	ErrInvalidKeyID    = errors.New("invalid client key ID")
	ErrKeyNotFound     = errors.New("client key not found")
	ErrInvalidStrategy = errors.New("invalid free/auto strategy")
)

// Key contains only public metadata for an active client credential.
type Key struct {
	ID, Label string
	CreatedAt time.Time
}

// Store is safe for concurrent use. Open a dedicated file separate from quota.
type Store struct{ db *sql.DB }

// Open opens or creates a SQLite store at path. Use :memory: for tests.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("empty operator database path")
	}
	dsn := path
	if path != ":memory:" {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		f, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		err = f.Chmod(0600)
		f.Close()
		if err != nil {
			return nil, err
		}
		uri := url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}
		dsn = uri.String()
	}
	db, err := sql.Open("sqlite", dsn+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS provider_credentials (provider TEXT PRIMARY KEY, secret TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS client_keys (
 id TEXT NOT NULL PRIMARY KEY, label TEXT NOT NULL,
 created_ns INTEGER NOT NULL, digest BLOB NOT NULL UNIQUE);
 CREATE TABLE IF NOT EXISTS routing_override (
 singleton INTEGER PRIMARY KEY CHECK (singleton=1), strategy TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS codex_preference (singleton INTEGER PRIMARY KEY CHECK(singleton=1), enabled INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS hoj_override (singleton INTEGER PRIMARY KEY CHECK(singleton=1), settings BLOB NOT NULL);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// IssueKey creates a client key and returns its plaintext only on success.
// Labels are trimmed and must be nonempty UTF-8 with no control characters.
func (s *Store) IssueKey(ctx context.Context, label string) (Key, string, error) {
	label = strings.TrimSpace(label)
	if label == "" || len(label) > MaxLabelBytes || !utf8.ValidString(label) || strings.ContainsFunc(label, unicode.IsControl) {
		return Key{}, "", ErrInvalidLabel
	}
	var id [idBytes]byte
	var secret [keyBytes]byte
	rand.Read(id[:])
	rand.Read(secret[:])
	key := Key{hex.EncodeToString(id[:]), label, time.Now().UTC()}
	token := keyPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
	digest := sha256.Sum256([]byte(token))
	_, err := s.db.ExecContext(ctx, `INSERT INTO client_keys (id,label,created_ns,digest) VALUES (?,?,?,?)`,
		key.ID, key.Label, key.CreatedAt.UnixNano(), digest[:])
	if err != nil {
		return Key{}, "", err
	}
	return key, token, nil
}

// ListKeys returns active keys, newest first. No plaintext or digest is returned.
func (s *Store) ListKeys(ctx context.Context) ([]Key, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,label,created_ns FROM client_keys ORDER BY created_ns DESC,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []Key{}
	for rows.Next() {
		var key Key
		var created int64
		if err := rows.Scan(&key.ID, &key.Label, &created); err != nil {
			return nil, err
		}
		key.CreatedAt = time.Unix(0, created).UTC()
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// RevokeKey deletes the active credential identified by its public ID.
// It returns ErrKeyNotFound if no active key has that ID.
func (s *Store) RevokeKey(ctx context.Context, id string) error {
	if len(id) != hex.EncodedLen(idBytes) || strings.ToLower(id) != id {
		return ErrInvalidKeyID
	}
	if _, err := hex.DecodeString(id); err != nil {
		return ErrInvalidKeyID
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM client_keys WHERE id=?`, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrKeyNotFound
	}
	return err
}

// Authenticate checks only managed client keys. On error it returns false.
func (s *Store) Authenticate(ctx context.Context, token string) (bool, error) {
	if len(token) != len(keyPrefix)+base64.RawURLEncoding.EncodedLen(keyBytes) || !strings.HasPrefix(token, keyPrefix) {
		return false, nil
	}
	digest := sha256.Sum256([]byte(token))
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM client_keys WHERE digest=?)`, digest[:]).Scan(&found)
	return err == nil && found, err
}

// Strategies returns the supported free/auto strategies in display order.
func Strategies() []string { return []string{"ordered", "weighted", "fastest", "adaptive"} }

// Strategy returns the saved override, or an empty string if none is set.
func (s *Store) Strategy(ctx context.Context) (string, error) {
	var strategy string
	err := s.db.QueryRowContext(ctx, `SELECT strategy FROM routing_override WHERE singleton=1`).Scan(&strategy)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !slices.Contains(Strategies(), strategy) {
		return "", ErrInvalidStrategy
	}
	return strategy, nil
}

// SetStrategy persists a free/auto override, replacing any previous override.
func (s *Store) SetStrategy(ctx context.Context, strategy string) error {
	if !slices.Contains(Strategies(), strategy) {
		return ErrInvalidStrategy
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO routing_override VALUES (1,?)
 ON CONFLICT(singleton) DO UPDATE SET strategy=excluded.strategy`, strategy)
	return err
}

// CodexEnabled defaults to enabled when no preference has been saved.
func (s *Store) CodexEnabled(ctx context.Context) (bool, error) {
	enabled, _, err := s.CodexPreference(ctx)
	return enabled, err
}

// CodexPreference reports the configured value and whether it was saved.
func (s *Store) CodexPreference(ctx context.Context) (enabled, saved bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT enabled FROM codex_preference WHERE singleton=1`).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	return enabled, err == nil, err
}
func (s *Store) SetCodexEnabled(ctx context.Context, enabled bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO codex_preference VALUES(1,?) ON CONFLICT(singleton) DO UPDATE SET enabled=excluded.enabled`, enabled)
	return err
}
