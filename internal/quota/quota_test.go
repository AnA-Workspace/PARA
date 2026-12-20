package quota

import (
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T, path string, now *time.Time) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return *now }
	t.Cleanup(func() { s.Close() })
	return s
}

func TestConcurrentSharedGroup(t *testing.T) {
	now := time.Now()
	for name, limits := range map[string]Limits{
		"RPM": {RPM: 17},
		"RPD": {RPD: 17},
		"TPM": {TPM: 85},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "quota #1.db")
			stores := []*Store{openTest(t, path, &now), openTest(t, path, &now)}
			results := make(chan error, 100)
			ctx := t.Context()
			for i := range cap(results) {
				go func() {
					_, err := stores[i%len(stores)].Reserve(ctx, "shared", limits, 5)
					results <- err
				}()
			}
			accepted := 0
			for range cap(results) {
				switch err := <-results; err {
				case nil:
					accepted++
				case ErrLimited:
				default:
					t.Error(err)
				}
			}
			if accepted != 17 {
				t.Fatalf("accepted %d, want 17", accepted)
			}
			if _, err := stores[0].Reserve(ctx, "other", limits, 5); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReserveReadsClockUnderWriterLock(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	path := filepath.Join(t.TempDir(), "quota.db")
	s := openTest(t, path, &now)
	other := openTest(t, path, &now)
	if _, err := other.db.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time {
		tx, err := other.db.BeginTx(ctx, nil)
		if err == nil {
			tx.Rollback()
			t.Error("another writer acquired the lock while Reserve read the clock")
		}
		return now
	}
	if _, err := s.Reserve(ctx, "shared", Limits{RPD: 1}, 5); err != nil {
		t.Fatal(err)
	}
}

func TestSettlement(t *testing.T) {
	now := time.Now()
	s := openTest(t, ":memory:", &now)
	ctx := t.Context()
	reserve := func(tokens int, want error) *Reservation {
		t.Helper()
		r, err := s.Reserve(ctx, "a", Limits{RPM: 3, TPM: 10}, tokens)
		if err != want {
			t.Fatalf("reserve %d: got %v want %v", tokens, err, want)
		}
		return r
	}
	r := reserve(10, nil)
	reserve(1, ErrLimited)
	if err := r.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	r = reserve(10, nil)
	if err := r.Settle(ctx, 4); err != nil {
		t.Fatal(err)
	}
	if err := r.Cancel(ctx); err != ErrClosed {
		t.Fatal(err)
	}
	if err := reserve(4, nil).Settle(ctx, 0); err != nil {
		t.Fatal(err)
	}
	reserve(3, ErrLimited)
	reserve(2, nil)
}

func TestSettlementCanExceedEstimate(t *testing.T) {
	now := time.Now()
	s := openTest(t, ":memory:", &now)
	ctx := t.Context()
	limits := Limits{TPM: 10}
	r, err := s.Reserve(ctx, "a", limits, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Settle(ctx, 12); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(ctx, "a", limits, 1); err != ErrLimited {
		t.Fatalf("got %v, want %v", err, ErrLimited)
	}
}

func TestReserveWindowBoundaries(t *testing.T) {
	now := time.Date(2026, 1, 2, 0, 0, 30, 0, time.UTC)
	s := openTest(t, ":memory:", &now)
	ctx := t.Context()
	// Exactly one minute old is excluded from both rolling limits; exactly
	// midnight is included in the daily limit. Pending charges from before
	// midnight still count toward the rolling limits while in that window.
	execSQL(t, s.db, `INSERT INTO quota_usage VALUES
  (1, 'shared', ?, 100, 0), (2, 'shared', ?, 7, 1), (3, 'shared', ?, 11, 0),
  (4, 'other', ?, 100, 0)`,
		now.Add(-time.Minute).UnixNano(), now.Add(-45*time.Second).UnixNano(),
		now.Truncate(24*time.Hour).UnixNano(), now.UnixNano())
	for _, limits := range []Limits{{RPM: 2}, {RPD: 1}, {TPM: 18}} {
		if _, err := s.Reserve(ctx, "shared", limits, 1); err != ErrLimited {
			t.Errorf("limits %+v: got %v, want ErrLimited", limits, err)
		}
	}
	r, err := s.Reserve(ctx, "shared", Limits{RPM: 3, RPD: 2, TPM: 19}, 1)
	if err != nil {
		t.Fatalf("charge below all limits: %v", err)
	}
	if err := r.Cancel(ctx); err != nil {
		t.Fatal(err)
	}
	// The pending charge before midnight must count for TPM; settling it still
	// changes the same row without changing the daily request count.
	previousDay := Reservation{store: s, id: 2}
	if err := previousDay.Settle(ctx, 5); err != nil {
		t.Fatal(err)
	}
	if err := previousDay.Settle(ctx, 100); err != ErrClosed {
		t.Fatalf("repeat settlement: got %v, want ErrClosed", err)
	}
	if _, err := s.Reserve(ctx, "shared", Limits{TPM: 17}, 1); err != nil {
		t.Fatal(err)
	}
}

func TestRestartAndReset(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "quota.db")
	now := time.Date(2026, 1, 1, 23, 59, 30, 0, time.UTC).In(time.FixedZone("UTC+9", 9*60*60))
	s := openTest(t, path, &now)
	check := func(bucket string, l Limits, want error) *Reservation {
		t.Helper()
		r, err := s.Reserve(ctx, bucket, l, 10)
		if err != want {
			t.Fatalf("%s: got %v want %v", bucket, err, want)
		}
		return r
	}
	day, minute := Limits{RPD: 1}, Limits{TPM: 10}
	if err := check("day", day, nil).Settle(ctx, 10); err != nil {
		t.Fatal(err)
	}
	check("minute", minute, nil)
	for _, d := range []time.Duration{time.Minute, time.Second} {
		if err := s.Cooldown(ctx, "429", now.Add(d)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, &now)
	check("day", day, ErrLimited)
	check("minute", minute, ErrLimited)
	now = now.Add(30 * time.Second)
	stale := check("day", day, nil)
	check("minute", minute, ErrLimited)
	check("429", day, ErrLimited)
	now = now.Add(30 * time.Second)
	check("minute", minute, nil)
	check("429", day, nil)
	now = now.Add(settlementWindow)
	if err := stale.Cancel(ctx); err != ErrClosed {
		t.Fatal(err)
	}
	check("day", day, ErrLimited)
}
