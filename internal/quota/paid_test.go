package quota

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func paidFixture(t *testing.T) (*PaidStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "quota.db")
	q, e := Open(path)
	if e != nil {
		t.Fatal(e)
	}
	q.Close()
	p, e := OpenPaid(path)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { p.Close() })
	return p, path
}
func TestPriceFailClosedRoundingAndExpiry(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p := Price{Version: 1, Currency: "USD", InputMicrosPerMillion: 1, MinimumMicros: 2, EffectiveAt: now, ExpiresAt: now.Add(time.Hour)}
	if got, e := p.Cost(1, 0, "USD", now); e != nil || got != 2 {
		t.Fatalf("cost %d, %v", got, e)
	}
	p.MinimumMicros = 0
	if got, e := p.Cost(1_000_001, 0, "USD", now); e != nil || got != 2 {
		t.Fatalf("round up %d, %v", got, e)
	}
	if _, e := p.Cost(1, 0, "EUR", now); !errors.Is(e, ErrPaidDenied) {
		t.Fatal(e)
	}
	if _, e := p.Cost(1, 0, "USD", p.ExpiresAt); !errors.Is(e, ErrPaidDenied) {
		t.Fatal(e)
	}
}
func TestPaidConcurrentLastBudgetAndSettlement(t *testing.T) {
	p, path := paidFixture(t)
	ctx := context.Background()
	scope := PaidScope{"project", "key", "account"}
	for typ, id := range map[string]string{"project": "project", "api_key": "key", "provider_account": "account"} {
		if e := p.SetBudget(ctx, typ, id, "USD", 10); e != nil {
			t.Fatal(e)
		}
	}
	other, e := OpenPaid(path)
	if e != nil {
		t.Fatal(e)
	}
	defer other.Close()
	var wg sync.WaitGroup
	wins := 0
	var mu sync.Mutex
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s := p
			if i == 1 {
				s = other
			}
			if s.ReservePaid(ctx, string(rune('a'+i)), scope, "USD", 10) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("last-budget winners=%d", wins)
	}
	for _, id := range []string{"a", "b"} {
		if e := p.Settle(ctx, id, 10); e == nil {
			if e2 := p.Settle(ctx, id, 10); e2 != nil {
				t.Fatal(e2)
			}
		}
	}
}
func TestPaidAttemptRestartUncertainAndPreSendRefund(t *testing.T) {
	p, path := paidFixture(t)
	ctx := context.Background()
	scope := PaidScope{"p", "k", "a"}
	for typ, id := range map[string]string{"project": "p", "api_key": "k", "provider_account": "a"} {
		if e := p.SetBudget(ctx, typ, id, "USD", 20); e != nil {
			t.Fatal(e)
		}
	}
	if e := p.ReservePaid(ctx, "uncertain", scope, "USD", 10); e != nil {
		t.Fatal(e)
	}
	if e := p.MarkUncertain(ctx, "uncertain"); e != nil {
		t.Fatal(e)
	}
	p.Close()
	p, e := OpenPaid(path)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	if e = p.ReservePaid(ctx, "blocked", scope, "USD", 11); !errors.Is(e, ErrPaidDenied) {
		t.Fatalf("uncertain reservation released: %v", e)
	}
	if e = p.ReservePaid(ctx, "cancel", scope, "USD", 10); e != nil {
		t.Fatal(e)
	}
	if e = p.CancelBeforeSend(ctx, "cancel"); e != nil {
		t.Fatal(e)
	}
	if e = p.Settle(ctx, "cancel", 1); !errors.Is(e, ErrPaidDenied) {
		t.Fatalf("refunded attempt settled: %v", e)
	}
}

func TestPaidScopesDoNotLeakAndOverageBlocks(t *testing.T) {
	p, _ := paidFixture(t)
	ctx := context.Background()
	for typ, id := range map[string]string{"project": "p1", "api_key": "k1", "provider_account": "a1"} {
		if e := p.SetBudget(ctx, typ, id, "USD", 10); e != nil {
			t.Fatal(e)
		}
	}
	for typ, id := range map[string]string{"project": "p2", "api_key": "k2", "provider_account": "a2"} {
		if e := p.SetBudget(ctx, typ, id, "USD", 10); e != nil {
			t.Fatal(e)
		}
	}
	if e := p.ReservePaid(ctx, "one", PaidScope{"p1", "k1", "a1"}, "USD", 10); e != nil {
		t.Fatal(e)
	}
	if e := p.ReservePaid(ctx, "two", PaidScope{"p2", "k2", "a2"}, "USD", 10); e != nil {
		t.Fatalf("cross-project leakage: %v", e)
	}
	if e := p.Settle(ctx, "one", 11); e != nil {
		t.Fatal(e)
	}
	if e := p.ReservePaid(ctx, "three", PaidScope{"p1", "k1", "a1"}, "USD", 1); !errors.Is(e, ErrPaidDenied) {
		t.Fatalf("overage failed closed: %v", e)
	}
}
