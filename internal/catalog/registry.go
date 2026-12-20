package catalog

import (
	"iter"
	"time"
)

// Registry is the read-only, credential-free view of the resolved V1 catalog.
// It includes excluded models of enabled providers for diagnostics.
type Registry struct{ entries []Review }

func (c *Config) Registry() Registry { return Registry{entries: c.review} }

// Model is the existing public identity. V1 does not merge models across providers.
type Model struct{ ID string }

// Connection identifies the single effective credential slot per V1 provider.
// QuotaGroup is independent of that slot and may span connections.
type Connection struct {
	ID, QuotaGroup string
	Limits         Limits
}

// Deployment maps a public model to its upstream model and connection. In V1
// the deployment ID equals the public model ID, and all deployments are free-only.
type Deployment struct {
	ID, Provider, UpstreamModel string
	Model                       Model
	Connection                  Connection
	Capabilities                Capabilities // Effective at the evaluation time.
}

// DecisionReason is a stable internal code. It carries no request or key values.
type DecisionReason string

const (
	Eligible                  DecisionReason = "eligible"
	FreeEvidenceExpired       DecisionReason = "free_evidence_expired"
	FreeEvidenceUnverified    DecisionReason = "free_evidence_unverified"
	PolicyDenied              DecisionReason = "policy_denied"
	CredentialMissing         DecisionReason = "credential_missing"
	DeploymentInactive        DecisionReason = "deployment_inactive"
	FeatureUnsupported        DecisionReason = "feature_unsupported"
	FeatureEvidenceExpired    DecisionReason = "feature_evidence_expired"
	FeatureEvidenceUnverified DecisionReason = "feature_evidence_unverified"
)

// Evaluate yields matching deployments and their first exclusion reason in
// declaration order. An unknown ID yields no matches. Results cover catalog
// eligibility only; live credential health, cooldowns and reservations belong
// to dispatch. Use the same observation time to compare results.
func (r Registry) Evaluate(id string, required Capabilities, now time.Time) iter.Seq2[Deployment, DecisionReason] {
	return func(yield func(Deployment, DecisionReason) bool) {
		for entry, reason := range r.evaluate(id, required, now) {
			id := entry.Provider + "/" + entry.Model
			deployment := Deployment{
				ID: id, Provider: entry.Provider, UpstreamModel: entry.Model, Model: Model{ID: id},
				Connection:   Connection{ID: entry.Provider, QuotaGroup: entry.Group, Limits: entry.Limits},
				Capabilities: effectiveCapabilities(entry.features, entry.freeDate, entry.featureDate, now),
			}
			if !yield(deployment, reason) {
				return
			}
		}
	}
}

// EligibleCandidates returns fresh dispatch candidates and whether any matched
// before capability filtering. The latter preserves the pinned 404/400 split.
func (c *Config) EligibleCandidates(id string, required Capabilities, now time.Time) (matches []Candidate, available bool) {
	for entry, reason := range c.Registry().evaluate(id, required, now) {
		switch reason {
		case Eligible:
			matches = append(matches, c.routes[entry.routeIndex-1])
			available = true
		case FeatureUnsupported, FeatureEvidenceExpired, FeatureEvidenceUnverified:
			available = true
		}
	}
	return matches, available
}

func (r Registry) evaluate(id string, required Capabilities, now time.Time) iter.Seq2[*Review, DecisionReason] {
	return func(yield func(*Review, DecisionReason) bool) {
		for i := range r.entries {
			entry := &r.entries[i]
			if entry.Model == "" || (id != Auto && id != entry.Provider+"/"+entry.Model) {
				continue
			}
			if !yield(entry, entry.decision(required, now)) || id != Auto {
				return
			}
		}
	}
}

func (r *Review) decision(required Capabilities, now time.Time) DecisionReason {
	switch {
	case !current(r.freeDate, now):
		if expired(r.freeDate, now) {
			return FreeEvidenceExpired
		}
		return FreeEvidenceUnverified
	case r.Status == "data_consent_required":
		return PolicyDenied
	case r.Status == "missing_key":
		return CredentialMissing
	case r.routeIndex == 0:
		return DeploymentInactive
	case !r.features.Supports(required):
		return FeatureUnsupported
	case required == (Capabilities{}) || current(r.featureDate, now):
		return Eligible
	case expired(r.featureDate, now):
		return FeatureEvidenceExpired
	default:
		return FeatureEvidenceUnverified
	}
}

func expired(date, now time.Time) bool {
	return !date.IsZero() && !now.Before(date.AddDate(0, 0, verificationDays))
}
