package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRegistryV1Decisions(t *testing.T) {
	verified := time.Date(2025, 1, 10, 0, 0, 0, 0, time.UTC)
	text := fixtureAt(t, verified)
	text = strings.Replace(text, "verified_at: 2025-01-10}", "verified_at: 2025-01-10, capabilities: {tools: true, tools_stream: true, evidence: https://console.groq.com/docs, verified_at: 2025-01-01}}", 1)
	path := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(path, []byte("version: 1\n"+text), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	const pin = "openrouter/org/c:free"
	const groq = "groq/a"
	for _, tc := range []struct {
		name, id    string
		now         time.Time
		required    Capabilities
		credentials map[string]string
		ids         []string
		reasons     []DecisionReason
		eligible    []string
		available   bool
	}{
		{name: "auto", id: Auto, now: verified, ids: []string{groq, "groq/b", pin, "gemini/d"}, reasons: []DecisionReason{Eligible, PolicyDenied, Eligible, PolicyDenied}, eligible: []string{groq, pin}, available: true},
		{name: "saved key keeps pin and connection", id: pin, now: verified, credentials: map[string]string{"openrouter": "saved-secret"}, ids: []string{pin}, reasons: []DecisionReason{Eligible}, eligible: []string{pin}, available: true},
		{name: "deleted key suppresses environment", id: pin, now: verified, credentials: map[string]string{"openrouter": ""}, ids: []string{pin}, reasons: []DecisionReason{CredentialMissing}},
		{name: "unqualified remote ID", id: "org/c:free", now: verified},
		{name: "tools and streaming", id: groq, now: verified, required: Capabilities{Tools: true, ToolsStream: true}, ids: []string{groq}, reasons: []DecisionReason{Eligible}, eligible: []string{groq}, available: true},
		{name: "unsupported feature", id: pin, now: verified, required: Capabilities{Tools: true}, ids: []string{pin}, reasons: []DecisionReason{FeatureUnsupported}, available: true},
		{name: "combined requirements", id: groq, now: verified, required: Capabilities{Tools: true, JSONMode: true}, ids: []string{groq}, reasons: []DecisionReason{FeatureUnsupported}, available: true},
		{name: "expired feature at boundary", id: groq, now: verified.AddDate(0, 0, 21), required: Capabilities{Tools: true}, ids: []string{groq}, reasons: []DecisionReason{FeatureEvidenceExpired}, available: true},
		{name: "plain chat after feature expiry", id: groq, now: verified.AddDate(0, 0, 21), ids: []string{groq}, reasons: []DecisionReason{Eligible}, eligible: []string{groq}, available: true},
		{name: "expired free evidence at boundary", id: groq, now: verified.AddDate(0, 0, 30), required: Capabilities{Tools: true}, ids: []string{groq}, reasons: []DecisionReason{FreeEvidenceExpired}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := file.WithCredentials(tc.credentials).resolve(nil, verified, false, false)
			if err != nil {
				t.Fatal(err)
			}
			registry := cfg.Registry()
			for range 2 {
				var ids []string
				var reasons []DecisionReason
				for deployment, reason := range registry.Evaluate(tc.id, Requirements{Capabilities: tc.required}, tc.now) {
					ids = append(ids, deployment.ID)
					reasons = append(reasons, reason)
					if deployment.Model.ID != deployment.ID || deployment.Provider+"/"+deployment.UpstreamModel != deployment.ID || deployment.Connection.ID != deployment.Provider {
						t.Fatalf("changed model/deployment/connection identity: %+v", deployment)
					}
					if deployment.Provider != "gemini" && (deployment.Connection.QuotaGroup != "common" || deployment.Connection.Limits != (Limits{2, 50, 100})) {
						t.Fatalf("changed shared quota identity: %+v", deployment.Connection)
					}
					if tc.now.Equal(verified) && deployment.ID == groq && deployment.Capabilities != (Capabilities{Tools: true, ToolsStream: true}) {
						t.Fatalf("changed capabilities: %+v", deployment.Capabilities)
					}
					if !tc.now.Equal(verified) && deployment.Capabilities != (Capabilities{}) {
						t.Fatalf("expired capabilities remain visible: %+v", deployment.Capabilities)
					}
					data, err := json.Marshal(deployment)
					if err != nil || strings.Contains(string(data), "secret") || strings.Contains(string(data), "https:") {
						t.Fatal("deployment contains unsanitized values")
					}
				}
				if !slices.Equal(ids, tc.ids) || !slices.Equal(reasons, tc.reasons) {
					t.Fatalf("registry returned %v %v; want %v %v", ids, reasons, tc.ids, tc.reasons)
				}
			}
			result := cfg.EligibleCandidates(tc.id, Requirements{Capabilities: tc.required}, tc.now)
			var eligible []string
			for _, candidate := range result.Candidates {
				eligible = append(eligible, candidate.ID())
				if saved := tc.credentials[candidate.Provider]; saved != "" && candidate.APIKey != saved {
					t.Fatal("saved key was not used by dispatch")
				}
			}
			if !slices.Equal(eligible, tc.eligible) || result.Available != tc.available {
				t.Fatalf("dispatch returned %v, available=%t; want %v, available=%t", eligible, result.Available, tc.eligible, tc.available)
			}
		})
	}
}
