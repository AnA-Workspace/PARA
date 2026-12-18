package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"para/internal/catalog"
	"para/internal/quota"
)

const toolFields = `,"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}],"tool_choice":{"type":"function","function":{"name":"lookup"}}`
const jsonFields = `,"response_format":{"type":"json_object"}`

func geminiFeatures(text string) string {
	return text + fmt.Sprintf("        capabilities: {tools: true, tools_stream: true, json_mode: true, json_mode_stream: true, evidence: https://ai.google.dev/docs/features, verified_at: %s}\n", time.Now().UTC().Format(time.DateOnly))
}

func TestCapabilityContracts(t *testing.T) {
	const toolCall = `{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"city\":\"Seoul\"}"}}`
	const toolChunk = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{"}}]}}]}` + "\n\n" +
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n" + done
	const jsonChunk = `data: {"choices":[{"delta":{"content":"{\"ok\":true}"},"finish_reason":"stop"}]}` + "\n\n" + done
	f := newFixture(t, []testProvider{groq, gemini}, func(w http.ResponseWriter, _ *http.Request, c mockCall) {
		if c.provider != "gemini" {
			t.Error("unverified route contacted")
		}
		if strings.Contains(string(c.fields["messages"]), `"role":"tool"`) {
			writeMockJSON(w)
			return
		}
		isTool := c.fields["tools"] != nil
		if isTool && (!strings.Contains(string(c.fields["tools"]), `"required":["city"]`) || c.fields["tool_choice"] == nil) {
			t.Error("tool definition changed")
		}
		if !isTool && string(c.fields["response_format"]) != `{"type":"json_object"}` {
			t.Error("JSON mode parameter changed")
		}
		if string(c.fields["stream"]) == "true" {
			w.Header().Set("Content-Type", "text/event-stream")
			if isTool {
				io.WriteString(w, toolChunk)
			} else {
				io.WriteString(w, jsonChunk)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if isTool {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[`+toolCall+`]},"finish_reason":"tool_calls"}]}`)
		} else {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"{\"ok\":true}"},"finish_reason":"stop"}]}`)
		}
	}, geminiFeatures)
	for _, extra := range []string{toolFields, jsonFields, toolFields + `,"stream":true`, jsonFields + `,"stream":true`} {
		status, hdr, body := f.chat(t, "free/auto", extra)
		if status != 200 || hdr.Get(routeHeader) != "gemini/gamma" || strings.Contains(extra, `"stream"`) && !strings.HasSuffix(body, done) {
			t.Fatalf("feature response %d %s", status, body)
		}
	}
	history := `{"model":"free/auto","messages":[{"role":"user","content":"find"},{"role":"assistant","content":null,"tool_calls":[` + toolCall + `]},{"role":"tool","tool_call_id":"call_1","content":"result"}]}`
	if status, _, _ := f.request(t, "POST", "/v1/chat/completions", routerKey, history); status != 200 {
		t.Fatalf("tool history: %d", status)
	}
	for _, body := range []string{
		chatBody("groq/alpha", toolFields),
		chatBody("free/auto", toolFields+jsonFields),
		chatBody("free/auto", strings.Replace(toolFields, `"city":{"type":"string"}`, `"city":{"type":"string"},"city":{}`, 1)),
		chatBody("free/auto", strings.Replace(toolFields, `"type":"object"`, `"type":"string"`, 1)),
		chatBody("free/auto", strings.Replace(toolFields, `"name":"lookup"}}`, `"name":"missing"}}`, 1)),
		chatBody("free/auto", strings.Replace(jsonFields, "json_object", "json_schema", 1)),
		strings.Replace(history, `"tool_call_id":"call_1"`, `"tool_call_id":"wrong"`, 1),
	} {
		if status, _, _ := f.request(t, "POST", "/v1/chat/completions", routerKey, body); status != 400 {
			t.Errorf("unsupported request returned %d: %s", status, body)
		}
	}
	_, _, raw := f.request(t, "GET", "/v1/models", routerKey, "")
	var listing struct {
		Data []struct {
			ID       string
			Features catalog.Capabilities `json:"para_capabilities"`
		}
	}
	if err := json.Unmarshal([]byte(raw), &listing); err != nil || len(listing.Data) != 3 || !listing.Data[0].Features.ToolsStream || listing.Data[1].Features.Tools || !listing.Data[2].Features.JSONModeStream {
		t.Fatal(raw)
	}
	f.assertCalls(t, "gemini/gamma", "gemini/gamma", "gemini/gamma", "gemini/gamma", "gemini/gamma")
}

func TestCapabilityRequiresStreamAttestation(t *testing.T) {
	f := newFixture(t, []testProvider{gemini}, nil, func(text string) string {
		return strings.ReplaceAll(geminiFeatures(text), "tools_stream: true", "tools_stream: false")
	})
	if status, _, body := f.chat(t, "free/auto", toolFields+`,"stream":true`); status != 400 || !strings.Contains(body, "unsupported_capability") {
		t.Fatalf("unsupported streaming mode: %d %s", status, body)
	}
	f.assertCalls(t)
}

func TestQuotaObservationBeforeSSEAndAcrossStores(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	f := newFixture(t, []testProvider{groq}, func(w http.ResponseWriter, r *http.Request, _ mockCall) {
		w.Header().Set("X-RateLimit-Limit-Tokens", "999999")
		w.Header().Set("X-RateLimit-Remaining-Tokens", "8000")
		w.Header().Set("X-RateLimit-Reset-Tokens", "1m")
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk)
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		io.WriteString(w, finish+done)
	})
	defer close(release)
	req, err := http.NewRequestWithContext(t.Context(), "POST", f.addr+"/v1/chat/completions", strings.NewReader(chatBody("groq/alpha", `,"stream":true`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+routerKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	<-started
	other, err := quota.Open(f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err = other.Reserve(context.Background(), "first", quota.Limits{RPM: 60}, 1); !errors.Is(err, quota.ErrLimited) {
		t.Fatalf("header cooldown not durable: %v", err)
	}
	if status, _, _ := f.chat(t, "groq/alpha", ""); status != 429 {
		t.Fatalf("shared quota cooldown: %d", status)
	}
	snap := f.handler.Snapshot()
	if snap.Requests != 2 || snap.Failed != 1 || snap.Routes[0].CooldownUntil.IsZero() || snap.Routes[0].Limits.TPM != 12000 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func TestCircuitAndOrdering(t *testing.T) {
	g := &gateway{circuits: map[string]breaker{}, config: &catalog.Config{}, observed: map[string]observations{}}
	a := catalog.Candidate{Provider: "p", Model: "a", Weight: 1}
	b := catalog.Candidate{Provider: "p", Model: "b", Weight: 20}
	now := time.Now()
	var circuit breaker
	stale, _ := circuit.acquire(now)
	for range breakerThreshold {
		ticket, ok := circuit.acquire(now)
		if !ok {
			t.Fatal("opened early")
		}
		circuit.finish(ticket, now, false, true)
	}
	circuit.finish(stale, now, true, false)
	if _, reason := circuit.acquire(now); reason || circuit.status(now) != "open" {
		t.Fatal("open circuit allowed dispatch")
	}
	g.circuits[a.Provider] = circuit
	var probes atomic.Int64
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			if _, reason := g.acquire(a, circuit.until); reason == "" {
				probes.Add(1)
			}
		})
	}
	wg.Wait()
	if probes.Load() != 1 {
		t.Fatalf("%d half-open probes admitted", probes.Load())
	}
	when := circuit.until
	for range 6 {
		probe, ok := circuit.acquire(when)
		if !ok || !probe.probe {
			t.Fatal("probe not admitted")
		}
		circuit.finish(probe, when, false, true)
		if wait := circuit.until.Sub(when); wait <= 0 || wait > 2*time.Minute {
			t.Fatal(wait)
		}
		when = circuit.until
	}
	probe, _ := circuit.acquire(when)
	circuit.finish(probe, when, true, false)
	if circuit.status(when) != "closed" {
		t.Fatal("successful probe did not close circuit")
	}
	g.observed[a.ID()] = observations{latency: time.Millisecond, rate: .25}
	g.observed[b.ID()] = observations{latency: time.Second, rate: .9}
	for strategy, want := range map[string]string{"ordered": "a", "fastest": "a", "adaptive": "b"} {
		g.config.Strategy = strategy
		candidates := []catalog.Candidate{a, b}
		g.order(candidates)
		if candidates[0].Model != want {
			t.Errorf("%s chose %s", strategy, candidates[0].Model)
		}
	}
	g.config.Strategy = "weighted"
	wins := 0
	for range 1000 {
		candidates := []catalog.Candidate{a, b}
		g.order(candidates)
		if candidates[0] == candidates[1] {
			t.Fatal("sampling with replacement")
		}
		if candidates[0] == b {
			wins++
		}
	}
	if wins < 850 {
		t.Fatalf("larger weight was chosen only %d times", wins)
	}
}

func TestCircuitBlocksOtherModelsOfProvider(t *testing.T) {
	first := groq
	first.models = []string{"alpha", "second"}
	f := newFixture(t, []testProvider{first, gemini}, func(w http.ResponseWriter, _ *http.Request, c mockCall) {
		if c.provider == "groq" {
			http.Error(w, "unavailable", 503)
			return
		}
		writeMockJSON(w)
	})
	for range 2 {
		if status, _, _ := f.chat(t, "groq/alpha", ""); status != 503 {
			t.Fatalf("upstream status %d", status)
		}
	}
	if status, _, body := f.chat(t, "groq/second", ""); status != 503 || !strings.Contains(body, "circuit_open") {
		t.Fatalf("provider circuit: %d %s", status, body)
	}
	if status, hdr, _ := f.chat(t, "free/auto", ""); status != 200 || hdr.Get(routeHeader) != "gemini/gamma" {
		t.Fatalf("circuit fallback: %d %v", status, hdr)
	}
	snap := f.handler.Snapshot()
	if snap.Requests != 4 || snap.Succeeded != 1 || snap.Failed != 3 || snap.Routes[0].Circuit != "open" || snap.Routes[1].Attempts != 0 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	f.assertCalls(t, "groq/alpha", "groq/alpha", "groq/alpha", "groq/alpha", "gemini/gamma")
}
