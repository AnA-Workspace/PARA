package provider

import (
	"net/url"
	"slices"
	"strings"
)

// Registry endpoints and evidence hosts are source-controlled, never taken from YAML.
type adapter struct {
	endpoint        string
	evidenceHosts   []string
	maxTokens       string
	maxRequestBytes int      // Zero leaves request size limits to the caller.
	requestFields   []string // Nil leaves field filtering to the caller.
	modelBase       func(string) (string, bool)
	freeFields      func(map[string]any)
	quota           func(headerLookup) QuotaHint
}

var adapters = map[string]adapter{
	"groq": {
		endpoint:      "https://api.groq.com/openai/v1/chat/completions",
		evidenceHosts: []string{"console.groq.com", "groq.com"},
		maxTokens:     "max_completion_tokens",
		quota:         groqQuota,
	},
	"openrouter": {
		endpoint:      "https://openrouter.ai/api/v1/chat/completions",
		evidenceHosts: []string{"openrouter.ai"},
		modelBase: func(model string) (string, bool) {
			base, ok := strings.CutSuffix(model, ":free")
			return base, ok && strings.Count(base, "/") == 1 && !strings.Contains(base, ":")
		},
		freeFields: func(fields map[string]any) {
			fields["provider"] = map[string]any{
				"require_parameters": true,
				"max_price":          map[string]int{"prompt": 0, "completion": 0},
			}
		},
	},
	"gemini": {
		endpoint:      "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions",
		evidenceHosts: []string{"ai.google.dev", "aistudio.google.com"},
	},
}

// register is for source-controlled adapters in this package, called only at init.
func register(id string, a adapter) {
	if Registered(id) {
		panic("duplicate provider adapter")
	}
	adapters[id] = a
}

// Registered reports whether the provider has a compiled, reviewed adapter.
func Registered(id string) bool {
	_, ok := adapters[id]
	return ok
}

// ModelBase applies the adapter's model rule and removes any required suffix.
// Catalog validates the returned base as a public identifier.
func ModelBase(id, model string) (string, bool) {
	a, ok := adapters[id]
	if ok && a.modelBase != nil {
		return a.modelBase(model)
	}
	return model, ok
}

// OfficialEvidence checks the URL's form locally. It does not fetch the URL.
func OfficialEvidence(id, raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Path != "" && u.Path != "/" &&
		slices.Contains(adapters[id].evidenceHosts, strings.ToLower(u.Host))
}

// Prepare applies adapter-specific output limits and free-only request fields.
// fields must be an owned copy of the validated client fields.
func Prepare(id string, fields map[string]any, output int) {
	a := adapters[id]
	field := a.maxTokens
	if field == "" {
		field = "max_tokens"
	}
	fields[field] = output
	if a.freeFields != nil {
		a.freeFields(fields)
	}
}
