package gateway

import (
	"cmp"
	"context"
	"math/rand/v2"
	"slices"
	"time"

	"para/internal/catalog"
	"para/internal/provider"
)

const breakerThreshold = 4

type breaker struct {
	failures, backoff int
	generation        uint64
	until             time.Time
	probe             bool
}

type ticket struct {
	generation uint64
	probe      bool
}

func (b *breaker) acquire(now time.Time) (ticket, bool) {
	if b.probe || now.Before(b.until) {
		return ticket{}, false
	}
	b.probe = !b.until.IsZero()
	return ticket{b.generation, b.probe}, true
}

func (b *breaker) finish(t ticket, now time.Time, success, failed bool) {
	if b.generation != t.generation {
		return
	}
	if t.probe {
		b.probe = false
	}
	if success {
		b.failures, b.backoff, b.until = 0, 0, time.Time{}
		return
	}
	if !failed {
		return // Canceled/limited probes leave the next request eligible to probe.
	}
	b.failures++
	if t.probe || b.failures >= breakerThreshold {
		b.until = now.Add(15 * time.Second << b.backoff)
		b.backoff = min(3, b.backoff+1)
		b.generation++ // Ignore completions from attempts dispatched before opening.
	}
}

func (b breaker) status(now time.Time) string {
	switch {
	case now.Before(b.until):
		return "open"
	case !b.until.IsZero():
		return "half_open"
	default:
		return "closed"
	}
}

type observations struct {
	attempts, successes uint64
	latency             time.Duration
	rate                float64
}

func (o *observations) record(latency time.Duration, health string) {
	o.attempts++
	switch health {
	case "healthy":
		o.successes++
		if o.latency == 0 {
			o.latency = latency
		} else {
			o.latency += (latency - o.latency) / 4
		}
		o.rate += (1 - o.rate) / 4
	case "failed":
		o.rate *= .75
	}
}

// Snapshot is a sanitized, process-local view for management integration.
// Requests counts authenticated chat invocations, including in-flight and invalid requests.
type Snapshot struct {
	Strategy                    string
	Requests, Succeeded, Failed uint64
	Routes                      []RouteState
}

type RouteState struct {
	catalog.Review
	Circuit                   string
	ProbeInFlight             bool
	CooldownUntil             time.Time // Locally observed; use quota.Store for persisted state.
	CooldownPersistenceFailed bool
	Attempts, Successes       uint64
	LatencyMillis             int64
}

func (g *gateway) Snapshot() Snapshot {
	strategy := g.strategy(context.Background())
	now := time.Now()
	g.mu.RLock()
	defer g.mu.RUnlock()
	s := Snapshot{Strategy: strategy, Requests: g.nextID.Load(), Succeeded: g.succeeded.Load(), Failed: g.failed.Load(), Routes: []RouteState{}}
	for _, r := range g.config.Revalidate(now) {
		b := g.circuits[r.Provider]
		o := g.observed[r.Provider+"/"+r.Model]
		cool := g.localCooldown[r.Group]
		if !cool.After(now) {
			cool = time.Time{}
		}
		if r.Status == "ready" && g.disabled[r.Provider] {
			r.Status = "credential_disabled"
		}
		s.Routes = append(s.Routes, RouteState{Review: r, Circuit: b.status(now), ProbeInFlight: b.probe,
			CooldownUntil: cool, CooldownPersistenceFailed: g.cooldownDirty[r.Group], Attempts: o.attempts,
			Successes: o.successes, LatencyMillis: o.latency.Milliseconds()})
	}
	return s
}

func (g *gateway) acquire(c catalog.Candidate, now time.Time) (ticket, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disabled[c.Provider] {
		return ticket{}, "credential_disabled"
	}
	if g.cooldownDirty[c.Group] || now.Before(g.localCooldown[c.Group]) {
		return ticket{}, "rate_limited"
	}
	b := g.circuits[c.Provider]
	t, ok := b.acquire(now)
	if !ok {
		return ticket{}, "circuit_open"
	}
	g.circuits[c.Provider] = b
	return t, ""
}

func (g *gateway) finish(c catalog.Candidate, t ticket, result provider.Result, state outcome) {
	g.mu.Lock()
	defer g.mu.Unlock()
	var health string
	if result.Dispatched {
		switch state.reason {
		case "":
			health = "healthy"
		case "upstream_timeout", "upstream_unavailable", "transport", "invalid_response", "invalid_stream":
			health = "failed"
		}
		o := g.observed[c.ID()]
		o.record(result.Latency, health)
		g.observed[c.ID()] = o
	}
	b := g.circuits[c.Provider]
	b.finish(t, time.Now(), health == "healthy", health == "failed")
	g.circuits[c.Provider] = b
}

func (g *gateway) strategy(ctx context.Context) string {
	if g.operator != nil {
		ctx, cancel := context.WithTimeout(ctx, operatorTimeout)
		defer cancel()
		if strategy, err := g.operator.Strategy(ctx); err == nil && strategy != "" {
			return strategy
		}
	}
	return g.config.Strategy
}

func (g *gateway) order(candidates []catalog.Candidate, strategy string) {
	if len(candidates) < 2 {
		return
	}
	switch strategy {
	case "weighted":
		orderWeighted(candidates, rand.ExpFloat64)
	case "fastest", "adaptive":
		g.mu.RLock()
		defer g.mu.RUnlock()
		slices.SortStableFunc(candidates, func(a, b catalog.Candidate) int {
			x, y := g.observed[a.ID()], g.observed[b.ID()]
			if strategy == "adaptive" {
				if bySuccess := cmp.Compare(y.rate, x.rate); bySuccess != 0 {
					return bySuccess
				}
			}
			if x.latency == 0 && y.latency != 0 {
				return 1
			}
			if y.latency == 0 && x.latency != 0 {
				return -1
			}
			return cmp.Compare(x.latency, y.latency)
		})
	}
}

func orderWeighted(candidates []catalog.Candidate, draw func() float64) {
	// Independent exponential clocks give a weighted draw without replacement.
	type weighted struct {
		candidate catalog.Candidate
		priority  float64
	}
	queue := make([]weighted, len(candidates))
	for i, c := range candidates {
		queue[i] = weighted{c, draw() / float64(c.Weight)}
	}
	slices.SortStableFunc(queue, func(a, b weighted) int { return cmp.Compare(a.priority, b.priority) })
	for i, entry := range queue {
		candidates[i] = entry.candidate
	}
}

func (g *gateway) Select(candidates []catalog.Candidate, strategy string) {
	g.order(candidates, strategy)
}
