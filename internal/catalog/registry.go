package catalog

import (
	"iter"
	"time"
)

// Registry is the read-only, credential-free view of the resolved V1 catalog.
// It includes excluded models of enabled providers for diagnostics.
type Registry struct {
	entries []Review
	aliases map[string]resolvedRoute
}

func (c *Config) Registry() Registry { return Registry{entries: c.review, aliases: c.byAlias} }

// Model is the approved logical identity, or the deployment's pinned ID if unassigned.
type Model struct{ ID string }

// Connection identifies the single effective credential slot per V1 provider.
// QuotaGroup is independent of that slot and may span connections.
type Connection struct {
	ID, QuotaGroup string
	Limits         Limits
}

// Deployment maps a pinned public ID to its model and upstream connection.
type Deployment struct {
	ID, Provider, UpstreamModel string
	Model                       Model
	Connection                  Connection
	Capabilities                Capabilities // Effective at the evaluation time.
	ContextTokens               int          // Zero means no configured context limit.
}

// Requirements describes the features and estimated total context needed together.
// A zero ContextTokens is suitable for discovery without a request body.
type Requirements struct {
	Capabilities  Capabilities
	ContextTokens int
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
func (r Registry) Evaluate(id string, required Requirements, now time.Time) iter.Seq2[Deployment, DecisionReason] {
	return func(yield func(Deployment, DecisionReason) bool) {
		for entry, reason := range r.evaluate(id, required, now) {
			id := entry.Provider + "/" + entry.Model
			modelID := entry.logicalID
			if modelID == "" {
				modelID = id
			}
			deployment := Deployment{
				ID: id, Provider: entry.Provider, UpstreamModel: entry.Model, Model: Model{ID: modelID},
				Connection:    Connection{ID: entry.Provider, QuotaGroup: entry.Group, Limits: entry.Limits},
				Capabilities:  effectiveCapabilities(entry.features, entry.freeDate, entry.featureDate, now),
				ContextTokens: entry.contextTokens,
			}
			if !yield(deployment, reason) {
				return
			}
		}
	}
}

type Eligibility struct {
	Candidates []Candidate
	Available  bool // At least one match before applying request requirements.
}

// EligibleCandidates returns a fresh list for selection and dispatch.
func (c *Config) EligibleCandidates(id string, required Requirements, now time.Time) (result Eligibility) {
	for entry, reason := range c.Registry().evaluate(id, required, now) {
		switch reason {
		case Eligible:
			result.Candidates = append(result.Candidates, c.routes[entry.routeIndex-1])
			result.Available = true
		case FeatureUnsupported, FeatureEvidenceExpired, FeatureEvidenceUnverified:
			result.Available = true
		}
	}
	return result
}

func (r Registry) evaluate(id string, required Requirements, now time.Time) iter.Seq2[*Review, DecisionReason] {
	return func(yield func(*Review, DecisionReason) bool) {
		if alias, ok := r.aliases[id]; ok {
			for _, index := range alias.entries {
				entry := &r.entries[index]
				if !yield(entry, entry.decision(required, now)) {
					return
				}
			}
			return
		}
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

func (r *Review) decision(required Requirements, now time.Time) DecisionReason {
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
	case !r.features.Supports(required.Capabilities), r.contextTokens > 0 && required.ContextTokens > r.contextTokens:
		return FeatureUnsupported
	case required.Capabilities == (Capabilities{}) || current(r.featureDate, now):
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
