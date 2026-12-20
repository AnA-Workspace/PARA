package catalog

import (
	"slices"
	"strings"
	"testing"
	"time"
)

const logicalRoutes = `logical_models:
  - id: approved-model
    deployments: ['openrouter/org/c:free', groq/a]
routes:
  - id: para/custom/example
    candidates: [deployment:gemini/d, model:approved-model]
    allowed_cost_types: [free]
    strategy: weighted
`

func TestLogicalRouteMembershipAndDecisions(t *testing.T) {
	now := time.Now().UTC()
	text := strings.Replace(fixtureAt(t, now), "{id: a,", "{id: a, context_tokens: 700,", 1)
	cfg, err := load(t, "version: 1\n"+text+logicalRoutes)
	if err != nil {
		t.Fatal(err)
	}
	const pin = "openrouter/org/c:free"
	const alias = "para/custom/example"
	if want := []string{Auto, "groq/a", pin, "approved-model", alias}; !slices.Equal(cfg.Models(), want) {
		t.Fatalf("models: %v, want %v", cfg.Models(), want)
	}
	for _, tc := range []struct {
		id        string
		context   int
		ids       []string
		models    []string
		decisions []DecisionReason
	}{
		{alias, 700, []string{"gemini/d", pin, "groq/a"}, []string{"gemini/d", "approved-model", "approved-model"}, []DecisionReason{PolicyDenied, Eligible, Eligible}},
		{"approved-model", 701, []string{pin, "groq/a"}, []string{"approved-model", "approved-model"}, []DecisionReason{Eligible, FeatureUnsupported}},
		{"groq/a", 701, []string{"groq/a"}, []string{"approved-model"}, []DecisionReason{FeatureUnsupported}},
		{Auto, 700, []string{"groq/a", "groq/b", pin, "gemini/d"}, []string{"approved-model", "groq/b", "approved-model", "gemini/d"}, []DecisionReason{Eligible, PolicyDenied, Eligible, PolicyDenied}},
	} {
		var ids, models []string
		var decisions []DecisionReason
		for deployment, reason := range cfg.Registry().Evaluate(tc.id, Requirements{ContextTokens: tc.context}, now) {
			ids = append(ids, deployment.ID)
			models = append(models, deployment.Model.ID)
			decisions = append(decisions, reason)
		}
		if !slices.Equal(ids, tc.ids) || !slices.Equal(models, tc.models) || !slices.Equal(decisions, tc.decisions) {
			t.Errorf("%s: got deployments %v, models %v, decisions %v", tc.id, ids, models, decisions)
		}
	}
	if strategy, ok := cfg.AliasStrategy(alias); !ok || strategy != "weighted" {
		t.Fatalf("alias strategy: %q, %t", strategy, ok)
	}
}

func TestInvalidRouteConfiguration(t *testing.T) {
	text := fixture(t)
	for _, tc := range []struct{ label, old, replacement string }{
		{"empty deployments", "['openrouter/org/c:free', groq/a]", "[]"},
		{"missing deployment", "groq/a]", "groq/missing]"},
		{"unapproved paid deployment", "'openrouter/org/c:free'", "'openrouter/org/c'"},
		{"duplicate deployment", "groq/a]", "'openrouter/org/c:free']"},
		{"duplicate logical ID", "routes:", "  - {id: approved-model, deployments: [groq/b]}\nroutes:"},
		{"deployment assigned twice", "routes:", "  - {id: other-model, deployments: [groq/a]}\nroutes:"},
		{"invalid logical ID", "id: approved-model", "id: free/auto"},
		{"invalid group ID", "para/custom/example", "para/custom/a/b"},
		{"duplicate group ID", "strategy: weighted", "strategy: weighted\n  - {id: para/custom/example, allowed_cost_types: [free], candidates: [deployment:groq/b]}"},
		{"empty candidates", "[deployment:gemini/d, model:approved-model]", "[]"},
		{"nested group", "model:approved-model", "model:para/custom/example"},
		{"auto as a member", "model:approved-model", "deployment:free/auto"},
		{"missing logical model", "model:approved-model", "model:missing"},
		{"unqualified member", "model:approved-model", "approved-model"},
		{"overlapping expansion", "deployment:gemini/d", "deployment:groq/a"},
		{"duplicate member", "deployment:gemini/d", "model:approved-model"},
		{"missing cost policy", "allowed_cost_types: [free]", ""},
		{"duplicate free cost", "[free]", "[free, free]"},
		{"paid cost", "[free]", "[free, paid]"},
		{"subscription cost", "[free]", "[subscription]"},
		{"local cost", "[free]", "[local]"},
		{"invalid strategy", "weighted", "adaptive"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			if _, err := load(t, text+strings.Replace(logicalRoutes, tc.old, tc.replacement, 1)); err == nil {
				t.Fatal("invalid route accepted")
			}
		})
	}
	for _, value := range []string{"-1", "1.5", "'700'"} {
		if _, err := load(t, strings.Replace(text, "{id: a,", "{id: a, context_tokens: "+value+",", 1)); err == nil {
			t.Errorf("accepted context_tokens: %s", value)
		}
	}
}
