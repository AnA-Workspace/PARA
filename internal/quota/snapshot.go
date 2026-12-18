package quota

import (
	"context"
	"errors"
	"time"
)

// Snapshot is a read-only view of a group's charged usage, including pending
// reservations. CooldownUntil is zero when there is no active cooldown.
type Snapshot struct {
	Limits
	RequestsMinute int
	RequestsDay    int
	TokensMinute   int
	CooldownUntil  time.Time
}

// Snapshot reads a group's usage using Reserve's rolling minute and UTC day
// boundaries. Limits are supplied by the caller, as in Reserve. Token usage is
// reported even when TPM is not configured. An unused group has zero usage.
func (s *Store) Snapshot(ctx context.Context, group string, limits Limits) (Snapshot, error) {
	if group == "" {
		return Snapshot{}, errors.New("empty quota group")
	}
	now := s.now().UTC()
	minute := now.Add(-time.Minute).UnixNano()
	day := now.Truncate(24 * time.Hour).UnixNano()
	view := Snapshot{Limits: limits}
	var cooldown int64
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE at_ns > ?),
 count(*) FILTER (WHERE at_ns >= ?), coalesce(sum(tokens) FILTER (WHERE at_ns > ?),0),
 coalesce((SELECT until_ns FROM quota_cooldown WHERE bucket=? AND until_ns>?),0)
 FROM quota_usage WHERE bucket=? AND at_ns>=?`,
		minute, day, minute, group, now.UnixNano(), group, min(day, minute)).
		Scan(&view.RequestsMinute, &view.RequestsDay, &view.TokensMinute, &cooldown)
	if err != nil {
		return Snapshot{}, err
	}
	if cooldown != 0 {
		view.CooldownUntil = time.Unix(0, cooldown).UTC()
	}
	return view, nil
}
