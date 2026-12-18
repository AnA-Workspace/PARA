package quota

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSnapshotWindowsAndPersistence(t *testing.T) {
	ctx := t.Context()
	midnight := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).In(time.FixedZone("UTC+9", 9*60*60))
	now := midnight.Add(-time.Minute)
	path := filepath.Join(t.TempDir(), "quota.db")
	s := openTest(t, path, &now)
	limits := Limits{RPM: 8, RPD: 20, TPM: 100}
	reserve := func(group string, tokens int) *Reservation {
		t.Helper()
		r, err := s.Reserve(ctx, group, limits, tokens)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	reserve("shared", 11) // Exactly one minute old at midnight: excluded.
	now = midnight.Add(-time.Second)
	reserve("shared", 13) // Still pending from the previous UTC day.
	now = midnight
	if err := reserve("shared", 17).Settle(ctx, 19); err != nil {
		t.Fatal(err)
	}
	if err := reserve("shared", 23).Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	reserve("other", 29)
	until := midnight.Add(time.Minute)
	if err := s.Cooldown(ctx, "shared", until); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, &now)
	check := func(group string, want Snapshot) {
		t.Helper()
		got, err := s.Snapshot(ctx, group, want.Limits)
		if err != nil || got != want {
			t.Fatalf("Snapshot(%q) = %+v, %v; want %+v", group, got, err, want)
		}
	}
	check("shared", Snapshot{limits, 2, 1, 32, until.UTC()})
	check("shared", Snapshot{Limits{RPM: 8}, 2, 1, 32, until.UTC()})
	check("other", Snapshot{limits, 1, 1, 29, time.Time{}})
	check("unused", Snapshot{Limits: limits})
	if _, err := s.Reserve(ctx, "shared", limits, 1); err != ErrLimited {
		t.Fatalf("active cooldown: %v", err)
	}
	now = until
	// Enforce SELECT-only behavior and verify the cutoff is exclusive at equality.
	if _, err := s.db.ExecContext(ctx, `PRAGMA query_only=ON`); err != nil {
		t.Fatal(err)
	}
	check("shared", Snapshot{Limits: limits, RequestsDay: 1})
}
