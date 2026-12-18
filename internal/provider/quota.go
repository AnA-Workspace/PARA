package provider

import (
	"strconv"
	"time"
)

type headerLookup func(string) []string

// Budget describes a known upstream window. Nil counts mean no usable value.
type Budget struct {
	Limit, Remaining *int
	Reset            time.Duration
	Malformed        bool
}

// QuotaHint contains only interpreted provider-specific metadata, never raw headers.
type QuotaHint struct{ DailyRequests, MinuteTokens Budget }

// Groq's request headers are for RPD, and its token headers are for TPM.
// Other adapters don't assume that similarly named headers share these units.
func groqQuota(header headerLookup) QuotaHint {
	return QuotaHint{
		DailyRequests: readBudget(header, "requests"),
		MinuteTokens:  readBudget(header, "tokens"),
	}
}

func readBudget(header headerLookup, kind string) Budget {
	var b Budget
	readCount := func(prefix string) *int {
		values := header("X-Ratelimit-" + prefix + "-" + kind)
		if len(values) == 0 {
			return nil
		}
		if len(values) == 1 {
			if n, err := strconv.ParseUint(values[0], 10, 31); err == nil {
				count := int(n)
				return &count
			}
		}
		b.Malformed = true
		return nil
	}
	b.Limit = readCount("Limit")
	b.Remaining = readCount("Remaining")
	if b.Limit != nil && b.Remaining != nil && *b.Remaining > *b.Limit {
		b.Malformed = true
	}
	if values := header("X-Ratelimit-Reset-" + kind); len(values) == 1 {
		if d, err := time.ParseDuration(values[0]); err == nil && d > 0 {
			b.Reset = d
		}
	}
	return b
}
