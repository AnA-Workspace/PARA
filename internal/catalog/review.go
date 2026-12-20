package catalog

import (
	"time"

	adapter "para/internal/provider"
)

// Capabilities is the opt-in subset of OpenAI chat features.
type Capabilities struct {
	Tools          bool `json:"tools"`
	ToolsStream    bool `json:"tools_stream"`
	JSONMode       bool `json:"json_mode"`
	JSONModeStream bool `json:"json_mode_stream"`
}

// Supports reports whether all requested features are present.
func (c Capabilities) Supports(required Capabilities) bool {
	return (!required.Tools || c.Tools) && (!required.ToolsStream || c.ToolsStream) &&
		(!required.JSONMode || c.JSONMode) && (!required.JSONModeStream || c.JSONModeStream)
}

func (r Candidate) Capabilities(now time.Time) Capabilities {
	return effectiveCapabilities(r.features, r.verified, r.featuresVerified, now)
}

func effectiveCapabilities(features Capabilities, freeDate, featureDate, now time.Time) Capabilities {
	if current(freeDate, now) && current(featureDate, now) {
		return features
	}
	return Capabilities{}
}

// Review is a sanitized, offline evidence/readiness result. It omits all URLs and credentials.
type Review struct {
	Provider, Model, Group                string
	Limits                                Limits
	Status, FreeEvidence, FeatureEvidence string
	FreeExpires, FeatureExpires           time.Time
	Capabilities                          Capabilities
	freeDate, featureDate                 time.Time
	features                              Capabilities
	logicalID                             string
	contextTokens                         int
	routeIndex                            int // 1-based index of the startup-eligible candidate; zero if excluded.
}

func evidenceDate(id, url, day string, asserted bool) time.Time {
	if !asserted || !adapter.OfficialEvidence(id, url) {
		return time.Time{}
	}
	date, _ := time.Parse(time.DateOnly, day)
	return date
}

func evidenceStatus(date, now time.Time) (string, time.Time) {
	if date.IsZero() {
		return "review_official_docs", time.Time{}
	}
	expiry := date.AddDate(0, 0, verificationDays)
	switch {
	case now.Before(date):
		return "correct_future_date", expiry
	case !now.Before(expiry):
		return "renew_expired_evidence", expiry
	case !now.AddDate(0, 0, 7).Before(expiry):
		return "renew_within_seven_days", expiry
	default:
		return "current", expiry
	}
}

// Revalidate reports catalog evidence at now, including entries never routed.
func (c *Config) Revalidate(now time.Time) []Review {
	report := append([]Review{}, c.review...)
	for i := range report {
		r := &report[i]
		if r.Status == "disabled" {
			continue
		}
		r.FreeEvidence, r.FreeExpires = evidenceStatus(r.freeDate, now)
		if !current(r.freeDate, now) {
			r.Status = "free_verification_required"
		}
		if r.features != (Capabilities{}) {
			r.FeatureEvidence, r.FeatureExpires = evidenceStatus(r.featureDate, now)
			r.Capabilities = effectiveCapabilities(r.features, r.freeDate, r.featureDate, now)
		}
	}
	return report
}

// Inspect reports expired or missing evidence even when Load refuses to start.
// It does not require a router credential and never fetches evidence URLs.
func Inspect(path string, now time.Time) ([]Review, error) {
	c, err := loadConfig(path, now, true)
	if err != nil {
		return nil, err
	}
	return c.Revalidate(now), nil
}
