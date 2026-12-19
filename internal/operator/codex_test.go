package operator

import (
	"context"
	"path/filepath"
	"testing"
)

func TestCodexPreferencePersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operator.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	enabled, err := s.CodexEnabled(ctx)
	if err != nil || !enabled {
		t.Fatalf("default: %v %v", enabled, err)
	}
	if err := s.SetCodexEnabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	enabled, err = s.CodexEnabled(ctx)
	if err != nil || enabled {
		t.Fatalf("restart: %v %v", enabled, err)
	}
}
