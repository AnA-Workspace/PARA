package quota

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// BenchmarkQuotaContention isolates quota work from the HTTP harness. It varies
// old daily rows and recent rolling-window rows independently, and exercises
// each limit dimension separately. It is diagnostic, not a production gate.
func BenchmarkQuotaContention(b *testing.B) {
	const workers = 32
	for _, oldRows := range []int{0, 10000, 100000} {
		for _, recentRows := range []int{0, 10000, 100000} {
			for _, dimension := range []string{"rpm", "rpd", "tpm"} {
				b.Run(fmt.Sprintf("old=%d/recent=%d/%s", oldRows, recentRows, dimension), func(b *testing.B) {
					ctx := b.Context()
					store, err := Open(filepath.Join(b.TempDir(), "quota.db"))
					if err != nil {
						b.Fatal(err)
					}
					b.Cleanup(func() { store.Close() })
					now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
					store.now = func() time.Time { return now }
					seed := func(rows int, at time.Time) {
						b.Helper()
						if _, err := store.db.ExecContext(ctx, `WITH RECURSIVE seed(n) AS (
	  SELECT 1 WHERE ?>0 UNION ALL SELECT n+1 FROM seed WHERE n<?
	) INSERT INTO quota_usage(bucket,at_ns,tokens,pending)
	  SELECT 'shared', ?, 16, 0 FROM seed`, rows, rows, at.UnixNano()); err != nil {
							b.Fatal(err)
						}
					}
					seed(oldRows, now.Add(-time.Hour))
					seed(recentRows, now.Add(-30*time.Second))
					limits := Limits{RPM: 1_000_000_000, RPD: 1_000_000_000, TPM: 1_000_000_000}
					switch dimension {
					case "rpm":
						limits = Limits{RPM: 1_000_000_000}
					case "rpd":
						limits = Limits{RPD: 1_000_000_000}
					case "tpm":
						limits = Limits{TPM: 1_000_000_000}
					}
					type times struct{ reserve, settle time.Duration }
					var measurements [workers]times
					var wg sync.WaitGroup
					before := store.db.Stats()
					b.ResetTimer()
					for worker := range workers {
						wg.Go(func() {
							for i := worker; i < b.N; i += workers {
								start := time.Now()
								reservation, err := store.Reserve(ctx, "shared", limits, 16)
								reserved := time.Now()
								if err != nil {
									b.Error(err)
									return
								}
								if err := reservation.Settle(ctx, 12); err != nil {
									b.Error(err)
									return
								}
								measurements[worker].reserve += reserved.Sub(start)
								measurements[worker].settle += time.Since(reserved)
							}
						})
					}
					wg.Wait()
					b.StopTimer()
					after := store.db.Stats()
					var total times
					for _, sample := range measurements {
						total.reserve += sample.reserve
						total.settle += sample.settle
					}
					b.ReportMetric(float64(total.reserve.Microseconds())/float64(b.N), "reserve-µs/op")
					b.ReportMetric(float64(total.settle.Microseconds())/float64(b.N), "settle-µs/op")
					b.ReportMetric(float64((after.WaitDuration-before.WaitDuration).Microseconds())/float64(b.N), "pool-queue-µs/op")
					b.ReportMetric(float64(after.WaitCount-before.WaitCount)/float64(b.N), "pool-waits/op")
				})
			}
		}
	}
}

// BenchmarkQuotaWriterLock measures BEGIN IMMEDIATE on an already checked-out
// connection. The external probe is a controlled overlapping writer, not part
// of the single-store gateway load.
func BenchmarkQuotaWriterLock(b *testing.B) {
	for _, hold := range []time.Duration{0, 25 * time.Millisecond} {
		b.Run("other_writer="+hold.String(), func(b *testing.B) {
			ctx := b.Context()
			path := filepath.Join(b.TempDir(), "quota.db")
			open := func() *Store {
				store, err := Open(path)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { store.Close() })
				return store
			}
			first, second := open(), open()
			conn, err := first.db.Conn(ctx)
			if err != nil {
				b.Fatal(err)
			}
			defer conn.Close()
			var lock time.Duration
			b.ResetTimer()
			for range b.N {
				var released chan error
				if hold != 0 {
					other, err := second.db.BeginTx(ctx, nil)
					if err != nil {
						b.Fatal(err)
					}
					released = make(chan error, 1)
					time.AfterFunc(hold, func() { released <- other.Rollback() })
				}
				start := time.Now()
				tx, err := conn.BeginTx(ctx, nil)
				lock += time.Since(start)
				if err != nil {
					b.Fatal(err)
				}
				if err := tx.Rollback(); err != nil {
					b.Fatal(err)
				}
				if released != nil {
					if err := <-released; err != nil {
						b.Fatal(err)
					}
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(lock.Nanoseconds())/float64(b.N), "writer-begin-ns/op")
		})
	}
}

func TestQuotaReserveCanceledWhileQueued(t *testing.T) {
	now := time.Now()
	store := openTest(t, ":memory:", &now)
	conn, err := store.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	limits := Limits{RPM: 1}
	if _, err := store.Reserve(ctx, "shared", limits, 1); err != context.DeadlineExceeded {
		t.Fatalf("queued reserve: got %v, want deadline exceeded", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reserve(t.Context(), "shared", limits, 1); err != nil {
		t.Fatalf("canceled reserve changed quota: %v", err)
	}
}
