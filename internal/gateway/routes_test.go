package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"para/internal/catalog"
)

const gatewayAliases = `logical_models:
  - id: logical-a
    deployments: [groq/alpha, 'openrouter/org/bravo:free']
  - id: logical-b
    deployments: [gemini/gamma]
routes:
  - id: para/custom/reversed
    candidates: [model:logical-b, model:logical-a]
    allowed_cost_types: [free]
  - id: para/custom/weighted
    candidates: [deployment:gemini/gamma, 'deployment:openrouter/org/bravo:free']
    allowed_cost_types: [free]
    strategy: weighted
`

func TestAliasFallbackAndIsolation(t *testing.T) {
	f := newFixture(t, []testProvider{groq, openRouter, gemini}, func(w http.ResponseWriter, _ *http.Request, call mockCall) {
		if call.provider == "openrouter" && string(call.fields["provider"]) != `{"max_price":{"completion":0,"prompt":0},"require_parameters":true}` {
			t.Error("OpenRouter attempt lost the zero-price guard")
		}
		output := string(call.fields["max_tokens"])
		if call.provider == "groq" || call.provider == "openrouter" && output == "1" || call.provider == "gemini" && output == "2" {
			// A permanent non-request rejection can fall back without a retry.
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		writeMockJSON(w)
	}, func(text string) string { return text + gatewayAliases })
	const groqID = "groq/alpha"
	const orID = "openrouter/org/bravo:free"
	const geminiID = "gemini/gamma"
	for _, tc := range []struct {
		id, extra, route string
		status           int
	}{
		{groqID, "", "", 503},
		{"logical-a", "", orID, 200},
		{"logical-a", `,"max_tokens":1`, "", 503},
		{"logical-b", "", geminiID, 200},
		{"para/custom/reversed", "", geminiID, 200},
		{"para/custom/reversed", `,"max_tokens":2`, orID, 200},
		{"openrouter/org/bravo", "", "", 404},
		{catalog.Auto, `,"max_tokens":1`, geminiID, 200},
	} {
		status, headers, body := f.chat(t, tc.id, tc.extra)
		if status != tc.status || headers.Get(routeHeader) != tc.route {
			t.Errorf("%s: status=%d route=%q body=%s", tc.id, status, headers.Get(routeHeader), body)
		}
	}
	// The fourth Groq failure opens its circuit before the final free/auto request.
	f.assertCalls(t, groqID, groqID, orID, groqID, orID, geminiID, geminiID, geminiID, groqID, orID, orID, geminiID)
	status, _, body := f.request(t, "GET", "/v1/models", routerKey, "")
	var result struct{ Data []struct{ ID string } }
	if status != 200 || json.Unmarshal([]byte(body), &result) != nil {
		t.Fatal(body)
	}
	var ids []string
	for _, model := range result.Data {
		ids = append(ids, model.ID)
	}
	if want := []string{catalog.Auto, groqID, orID, geminiID, "logical-a", "logical-b", "para/custom/reversed", "para/custom/weighted"}; !slices.Equal(ids, want) {
		t.Fatalf("models: %v, want %v", ids, want)
	}
}

func TestUnavailableAliasDoesNotUseOtherFreeDeployments(t *testing.T) {
	missing := groq
	missing.key = false
	f := newFixture(t, []testProvider{missing, gemini}, func(w http.ResponseWriter, _ *http.Request, _ mockCall) {
		writeMockJSON(w)
	}, func(text string) string {
		return text + `logical_models:
  - {id: logical-a, deployments: [groq/alpha]}
routes:
  - {id: para/custom/only-a, candidates: [model:logical-a], allowed_cost_types: [free]}
`
	})
	for _, id := range []string{"logical-a", "para/custom/only-a"} {
		if status, _, body := f.chat(t, id, toolFields); status != 503 || !strings.Contains(body, "no_available_route") {
			t.Errorf("%s: status=%d body=%s", id, status, body)
		}
	}
	if status, _, _ := f.chat(t, "para/custom/unknown", ""); status != 404 {
		t.Errorf("unknown alias: status=%d", status)
	}
	f.assertCalls(t)
}

func TestAliasFiltersContextAndStreamingTogether(t *testing.T) {
	f := newFixture(t, []testProvider{groq, openRouter, gemini}, func(w http.ResponseWriter, _ *http.Request, call mockCall) {
		if call.provider == "openrouter" && (string(call.fields["max_tokens"]) != "38" || !strings.Contains(string(call.fields["messages"]), prompt)) {
			t.Error("context guard changed the forwarded input or output limit")
		}
		if string(call.fields["stream"]) == "true" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, chunk+finish+done)
			return
		}
		writeMockJSON(w)
	}, func(text string) string {
		day := time.Now().UTC().Format(time.DateOnly)
		text = strings.Replace(text, `- id: "alpha"`, fmt.Sprintf(`- id: "alpha"
        context_tokens: 800
        capabilities: {tools: true, evidence: https://console.groq.com/docs, verified_at: %s}`, day), 1)
		text = strings.Replace(text, `- id: "org/bravo:free"`, fmt.Sprintf(`- id: "org/bravo:free"
        context_tokens: 100
        capabilities: {tools: true, tools_stream: true, evidence: https://openrouter.ai/docs, verified_at: %s}`, day), 1)
		return geminiFeatures(text) + gatewayAliases
	})
	const stream = `,"stream":true`
	const orID = "openrouter/org/bravo:free"
	for _, tc := range []struct {
		id, extra, route string
		status           int
	}{
		{"logical-a", toolFields + stream, "", 400},
		{"logical-a", stream, "groq/alpha", 200},
		{orID, "", "", 400},
		{orID, `,"max_tokens":38`, orID, 200}, // 32 + 16 + len(prompt) + 38 = 100.
		{orID, `,"max_tokens":39`, "", 400},
		{catalog.Auto, toolFields + stream, "gemini/gamma", 200},
	} {
		status, headers, body := f.chat(t, tc.id, tc.extra)
		if status != tc.status || headers.Get(routeHeader) != tc.route || status == 200 && strings.Contains(tc.extra, stream) && !strings.HasSuffix(body, done) || status == 400 && !strings.Contains(body, "unsupported_capability") {
			t.Errorf("%s: status=%d route=%q body=%s", tc.id, status, headers.Get(routeHeader), body)
		}
	}
	f.assertCalls(t, "groq/alpha", orID, "gemini/gamma")
}

func TestCustomWeightedSelectionAndDeclarationOrderTies(t *testing.T) {
	f := newFixture(t, []testProvider{groq, openRouter, gemini}, func(w http.ResponseWriter, _ *http.Request, _ mockCall) {
		writeMockJSON(w)
	}, func(text string) string { return text + gatewayAliases })
	g := f.handler.(*gateway)
	g.selector = selectorFunc(func(candidates []catalog.Candidate, strategy string) {
		if want := []string{"gemini/gamma", "openrouter/org/bravo:free"}; strategy != "weighted" || !slices.Equal(candidateIDs(candidates), want) {
			t.Errorf("selector input: strategy=%q candidates=%v", strategy, candidateIDs(candidates))
		}
		orderWeighted(candidates, func() float64 { return 1 })
	})
	if status, _, body := f.chat(t, "para/custom/weighted", ""); status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	f.assertCalls(t, "gemini/gamma")
}

func TestPreviewUsesRuntimeCandidatesWithoutDispatch(t *testing.T) {
	f := newFixture(t, []testProvider{groq, openRouter, gemini}, func(w http.ResponseWriter, _ *http.Request, _ mockCall) {
		t.Error("preview dispatched a provider")
	}, func(text string) string { return text + gatewayAliases })
	status, _, body := f.request(t, http.MethodPost, "/admin/routes/preview", routerKey, chatBody("logical-a", ""))
	if status != http.StatusOK || !strings.Contains(body, `"revision":"yaml-v1"`) || !strings.Contains(body, `"reason":"eligible"`) {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if strings.Contains(body, "secret-") || !strings.Contains(body, "groq/alpha") || !strings.Contains(body, "openrouter/org/bravo:free") {
		t.Fatalf("preview omitted candidates or exposed a credential: %s", body)
	}
	var result struct {
		Candidates []struct {
			Model string `json:"model"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(body), &result); err != nil || len(result.Candidates) != 2 || result.Candidates[0].Model != "groq/alpha" || result.Candidates[1].Model != "openrouter/org/bravo:free" {
		t.Fatalf("preview order mismatch: %s (%v)", body, err)
	}
	f.assertCalls(t)
	if got := f.handler.Snapshot(); got.Requests != 0 || got.Succeeded != 0 || got.Failed != 0 {
		t.Fatalf("preview mutated gateway request state: %+v", got)
	}
}
