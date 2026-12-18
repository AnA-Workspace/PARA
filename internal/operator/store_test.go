package operator

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestStoreRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "operator?test#1.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, err := store.Strategy(ctx); got != "" || err != nil {
		t.Fatalf("initial strategy = %q, err = %v", got, err)
	}
	for _, strategy := range Strategies() {
		if err := store.SetStrategy(ctx, strategy); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetStrategy(ctx, "Adaptive"); !errors.Is(err, ErrInvalidStrategy) {
		t.Fatalf("invalid strategy: %v", err)
	}
	key, token, err := store.IssueKey(ctx, "  테스트 클라이언트  ")
	if err != nil || key.Label != "테스트 클라이언트" || key.CreatedAt.IsZero() || len(key.ID) != 32 || len(token) != 48 {
		t.Fatalf("invalid issuance metadata: %+v, err = %v", key, err)
	}
	var digest []byte
	if err := store.db.QueryRowContext(ctx, `SELECT digest FROM client_keys WHERE id=?`, key.ID).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256([]byte(token))
	if !bytes.Equal(digest, want[:]) {
		t.Fatal("stored credential is not its SHA-256 digest")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(token)) {
		t.Fatal("plaintext credential was written to SQLite")
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, err := store.Strategy(ctx); got != "adaptive" || err != nil {
		t.Fatalf("reopened strategy = %q, err = %v", got, err)
	}
	keys, err := store.ListKeys(ctx)
	if err != nil || len(keys) != 1 || keys[0] != key {
		t.Fatalf("reopened keys = %+v, err = %v", keys, err)
	}
	if ok, err := store.Authenticate(ctx, token); !ok || err != nil {
		t.Fatalf("reopened credential rejected: %v", err)
	}
	if err := store.RevokeKey(ctx, key.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Authenticate(ctx, token); ok || err != nil {
		t.Fatalf("revoked credential: valid = %t, err = %v", ok, err)
	}
	if err := store.RevokeKey(ctx, key.ID); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("repeated revocation: %v", err)
	}
	if keys, err := store.ListKeys(ctx); len(keys) != 0 || err != nil {
		t.Fatalf("active keys after revocation = %+v, err = %v", keys, err)
	}
}

func TestStoreValidationAndConcurrency(t *testing.T) {
	store, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	for _, label := range []string{"   ", "one\ntwo", "\xff", strings.Repeat("a", MaxLabelBytes+1)} {
		if key, token, err := store.IssueKey(ctx, label); !errors.Is(err, ErrInvalidLabel) || key != (Key{}) || token != "" {
			t.Fatalf("invalid label %q: %v", label, err)
		}
	}
	if err := store.RevokeKey(ctx, strings.Repeat("g", 32)); !errors.Is(err, ErrInvalidKeyID) {
		t.Fatalf("invalid public ID: %v", err)
	}
	for _, token := range []string{"para_", "para_" + strings.Repeat("a", 44), "para_" + strings.Repeat("a", 43)} {
		if ok, err := store.Authenticate(ctx, token); ok || err != nil {
			t.Fatalf("unknown token: valid = %t, err = %v", ok, err)
		}
	}
	const workers = 16
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			strategy := Strategies()[i%len(Strategies())]
			if err := store.SetStrategy(ctx, strategy); err != nil {
				t.Error(err)
			}
			if got, err := store.Strategy(ctx); got == "" || err != nil {
				t.Errorf("concurrent strategy = %q, err = %v", got, err)
			}
			_, token, err := store.IssueKey(ctx, strings.Repeat("a", MaxLabelBytes))
			if err != nil {
				t.Error(err)
				return
			}
			if ok, err := store.Authenticate(ctx, token); !ok || err != nil {
				t.Errorf("issued credential rejected: %v", err)
			}
		})
	}
	wg.Wait()
	if keys, err := store.ListKeys(ctx); len(keys) != workers || err != nil {
		t.Fatalf("concurrent issuance: got %d keys, err = %v", len(keys), err)
	}
}
