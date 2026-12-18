package gateway

import (
	"context"
	"math"
	"time"

	"para/internal/catalog"
	"para/internal/provider"
)

// Only reductions that can be persisted safely are applied. A smaller upstream
// cap or remaining budget below the configured cap blocks the whole group: the remote window and usage
// need not match SQLite's. Missing counts leave the configured caps intact.
func quotaDelay(l catalog.Limits, h provider.QuotaHint) time.Duration {
	return max(budgetDelay(h.DailyRequests, l.RPD, 24*time.Hour), budgetDelay(h.MinuteTokens, l.TPM, time.Minute))
}

func budgetDelay(b provider.Budget, cap int, window time.Duration) time.Duration {
	if !b.Malformed && (b.Limit == nil || *b.Limit >= cap) && (b.Remaining == nil || *b.Remaining >= cap) {
		return 0
	}
	if b.Reset <= 0 || b.Malformed || b.Limit != nil && *b.Limit < cap {
		return max(window, b.Reset)
	}
	return b.Reset
}

func (g *gateway) cooldown(ctx context.Context, c catalog.Candidate, id uint64, delay time.Duration) {
	// SQLite stores deadlines as signed Unix nanoseconds.
	until := time.Now().Add(delay)
	if latest := time.Unix(0, math.MaxInt64); until.After(latest) {
		until = latest
	}
	g.mu.Lock()
	if until.After(g.localCooldown[c.Group]) {
		g.localCooldown[c.Group] = until
	}
	g.cooldownDirty[c.Group] = true
	until = g.localCooldown[c.Group]
	g.mu.Unlock()
	if g.store.Cooldown(ctx, c.Group, until) != nil {
		g.log.Warn("quota cooldown persistence failed", "request_id", id, "route", c.ID())
		return
	}
	g.mu.Lock()
	if g.localCooldown[c.Group].Equal(until) {
		delete(g.cooldownDirty, c.Group)
	}
	g.mu.Unlock()
}
