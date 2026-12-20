package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"para/internal/catalog"
	"para/internal/provider"
	"para/internal/quota"
)

const (
	routerKey = "router-secret"
	prompt    = "private-prompt"
	upstream  = "provider-error-secret"
	response  = `{"id":"chatcmpl-mock","object":"chat.completion","created":1,"model":"alpha","choices":[{"index":0,"message":{"role":"assistant","content":"mock response"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	chunk     = "data: {\"id\":\"chatcmpl-mock\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"alpha\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"mock response\"},\"finish_reason\":null}]}\n\n"
	finish    = "data: {\"id\":\"chatcmpl-mock\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"alpha\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	usage     = "data: {\"id\":\"chatcmpl-mock\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"alpha\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n"
	done      = "data: [DONE]\n\n"
)

type testProvider struct {
	id, group string
	models    []string
	enabled   bool
	key       bool
}

var (
	groq       = testProvider{"groq", "first", []string{"alpha"}, true, true}
	openRouter = testProvider{"openrouter", "second", []string{"org/bravo:free"}, true, true}
	gemini     = testProvider{"gemini", "third", []string{"gamma"}, true, true}
)

type mockCall struct {
	provider string
	model    string
	fields   map[string]json.RawMessage
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fixture struct {
	addr, upstreamAddr, db string
	store                  *quota.Store
	client                 *http.Client
	mu                     sync.Mutex
	log                    bytes.Buffer
	calls                  []mockCall
	handler                Handler
}

type logWriter struct{ f *fixture }

func (w logWriter) Write(data []byte) (int, error) {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	return w.f.log.Write(data)
}

func newFixture(t *testing.T, routes []testProvider, reply func(http.ResponseWriter, *http.Request, mockCall), edits ...func(string) string) *fixture {
	t.Helper()
	return newOperatorFixture(t, routes, reply, nil, edits...)
}

func newOperatorFixture(t *testing.T, routes []testProvider, reply func(http.ResponseWriter, *http.Request, mockCall), state OperatorState, edits ...func(string) string) *fixture {
	t.Helper()
	return newGatewayFixture(t, routes, reply, state, true, edits...)
}

func newGatewayFixture(t *testing.T, routes []testProvider, reply func(http.ResponseWriter, *http.Request, mockCall), state OperatorState, recordTraffic bool, edits ...func(string) string) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{db: filepath.Join(dir, "quota.db")}
	cfgPath := filepath.Join(dir, "config.yaml")
	var yaml strings.Builder
	fmt.Fprintf(&yaml, "server:\n  db_path: %s\n  api_key_env: PARA_TEST_ROUTER\n", f.db)
	t.Setenv("PARA_TEST_ROUTER", routerKey)
	if len(routes) > 0 {
		yaml.WriteString("providers:\n")
	}
	hosts := map[string]string{"groq": "api.groq.com", "gemini": "generativelanguage.googleapis.com", "openrouter": "openrouter.ai"}
	paths := map[string]string{"groq": "/openai/v1/chat/completions", "gemini": "/v1beta/openai/chat/completions", "openrouter": "/api/v1/chat/completions"}
	evidence := map[string]string{"groq": "https://console.groq.com/docs", "gemini": "https://ai.google.dev/gemini-api/docs", "openrouter": "https://openrouter.ai/docs"}
	for _, route := range routes {
		env := "PARA_TEST_" + strings.ToUpper(route.id)
		key := ""
		if route.key {
			key = route.id + "-secret"
		}
		t.Setenv(env, key)
		fmt.Fprintf(&yaml, "  - id: %s\n    enabled: %t\n    api_key_env: %s\n    group: %s\n    no_paid_overflow: true\n    limits: {rpm: 60, rpd: 500, tpm: 12000}\n    models:\n", route.id, route.enabled, env, route.group)
		for _, model := range route.models {
			fmt.Fprintf(&yaml, "      - id: %q\n        free_verified: true\n        evidence: %s\n        verified_at: %q\n        data_use: no_train\n", model, evidence[route.id], time.Now().UTC().Format(time.DateOnly))
		}
	}
	text := yaml.String()
	for _, edit := range edits {
		text = edit(text)
	}
	if err := os.WriteFile(cfgPath, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := catalog.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	f.store, err = quota.Open(f.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.store.Close() })

	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.Header.Get("X-Test-Provider")
		call := mockCall{provider: p}
		if json.NewDecoder(r.Body).Decode(&call.fields) != nil || json.Unmarshal(call.fields["model"], &call.model) != nil {
			t.Error("invalid upstream payload")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if recordTraffic {
			f.mu.Lock()
			f.calls = append(f.calls, call)
			f.mu.Unlock()
		}
		reply(w, r, call)
	}))
	t.Cleanup(mock.Close)
	f.upstreamAddr = mock.URL
	addr, err := url.Parse(mock.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := transportFunc(func(r *http.Request) (*http.Response, error) {
		p := ""
		for name, host := range hosts {
			if r.URL.Host == host {
				p = name
				break
			}
		}
		if p == "" || r.URL.Scheme != "https" || r.URL.Path != paths[p] || r.Method != http.MethodPost ||
			r.Header.Get("Authorization") != "Bearer "+p+"-secret" {
			t.Error("unexpected upstream request")
			return nil, errors.New("test transport refused upstream request")
		}
		local := r.Clone(r.Context())
		local.URL.Scheme, local.URL.Host, local.Host = addr.Scheme, addr.Host, addr.Host
		local.Header.Set("X-Test-Provider", p)
		return mock.Client().Transport.RoundTrip(local)
	})
	var logs io.Writer = io.Discard
	if recordTraffic {
		logs = logWriter{f}
	}
	f.handler = newHandler(config, f.store, slog.New(slog.NewJSONHandler(logs, nil)), provider.Client{Transport: transport}, state)
	server := httptest.NewServer(f.handler)
	t.Cleanup(server.Close)
	f.addr, f.client = server.URL, server.Client()
	f.client.Timeout = 5 * time.Second
	return f
}

func (f *fixture) request(t *testing.T, method, path, key, body string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, f.addr+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header, string(data)
}

func chatBody(model, extra string) string {
	return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]%s}`, model, prompt, extra)
}

func (f *fixture) chat(t *testing.T, model, extra string) (int, http.Header, string) {
	t.Helper()
	return f.request(t, http.MethodPost, "/v1/chat/completions", routerKey, chatBody(model, extra))
}

func (f *fixture) assertCalls(t *testing.T, want ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	got := make([]string, 0, len(f.calls))
	for _, c := range f.calls {
		got = append(got, c.provider+"/"+c.model)
	}
	if !reflect.DeepEqual(got, append([]string{}, want...)) {
		t.Fatalf("provider calls = %v, want %v", got, want)
	}
}

func writeMockJSON(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, response)
}

func TestAuthModelsAndValidation(t *testing.T) {
	disabled, missing := openRouter, gemini
	disabled.enabled, missing.key = false, false
	f := newFixture(t, []testProvider{groq, disabled, missing}, func(w http.ResponseWriter, _ *http.Request, _ mockCall) {
		t.Error("unexpected provider call")
		w.WriteHeader(http.StatusInternalServerError)
	})
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, "/v1/models"},
		{http.MethodPost, "/v1/chat/completions"},
	} {
		for _, key := range []string{"", "wrong-key"} {
			if status, headers, _ := f.request(t, endpoint.method, endpoint.path, key, ""); status != 401 || headers.Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("unauthorized %s returned %d", endpoint.path, status)
			}
		}
	}
	status, _, data := f.request(t, http.MethodGet, "/v1/models", routerKey, "")
	if status != 200 || !strings.Contains(data, `"id":"free/auto"`) || !strings.Contains(data, `"id":"groq/alpha"`) ||
		!strings.Contains(data, `"object":"list"`) || strings.Contains(data, "openrouter") || strings.Contains(data, "gemini") {
		t.Fatalf("model list: %d %s", status, data)
	}
	for _, malformed := range []struct {
		body string
		want int
	}{
		{chatBody("free/auto", `,"tools":[]`), 400},
		{chatBody("free/auto", `,"provider":{"max_price":{"prompt":1}}`), 400},
		{chatBody("free/auto", `,"service_tier":"priority"`), 400},
		{chatBody("free/auto", `,"model":"groq/alpha"`), 400},
		{chatBody("free/auto", `,"MoDeL":"groq/alpha"`), 400},
		{chatBody("free/auto", `,"max_tokens":1,"max_completion_tokens":2`), 400},
		{chatBody("free/auto", `,"max_tokens":4097`), 400},
		{chatBody("free/auto", `,"stream":null`), 400},
		{chatBody("free/auto", `,"stream_options":{"include_usage":true}`), 400},
		{chatBody("free/auto", "") + "[]", 400},
		{`{"model":"free/auto","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://test.invalid"}}]}]}`, 400},
		{chatBody("openrouter/org/bravo:free", ""), 404},
		{chatBody("gemini/gamma", ""), 404},
		{chatBody(prompt, ""), 404},
		{strings.Repeat("x", maxBody+1), 413},
	} {
		got, _, body := f.request(t, http.MethodPost, "/v1/chat/completions", routerKey, malformed.body)
		if got != malformed.want || strings.Contains(body, prompt) {
			t.Errorf("invalid request returned %d, want %d: %s", got, malformed.want, body)
		}
	}
	f.assertCalls(t)
	empty := newFixture(t, nil, nil)
	if status, _, _ := empty.chat(t, "free/auto", ""); status != 503 {
		t.Fatalf("empty auto returned %d", status)
	}
	if status, _, body := empty.request(t, http.MethodGet, "/v1/models", routerKey, ""); status != 200 || body != "{\"data\":[],\"object\":\"list\"}\n" {
		t.Fatalf("empty listing: %d %s", status, body)
	}
}

func TestChatPinnedPayloadAndUsage(t *testing.T) {
	f := newFixture(t, []testProvider{groq, openRouter, gemini}, func(w http.ResponseWriter, _ *http.Request, c mockCall) {
		limitField := "max_tokens"
		if c.provider == "groq" {
			limitField = "max_completion_tokens"
		}
		if string(c.fields[limitField]) != "8" || string(c.fields["messages"]) != `[{"role":"user","content":"private-prompt"}]` {
			t.Errorf("unexpected token bound or normalized messages for %s", c.provider)
		}
		wantCount := 3
		if c.provider == "openrouter" {
			wantCount++
			if string(c.fields["provider"]) != `{"max_price":{"completion":0,"prompt":0},"require_parameters":true}` {
				t.Error("missing OpenRouter free/cap requirements")
			}
		}
		if len(c.fields) != wantCount {
			t.Errorf("unexpected request fields for %s", c.provider)
		}
		writeMockJSON(w)
	})
	for _, model := range []string{"openrouter/org/bravo:free", "gemini/gamma", "groq/alpha"} {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":[{"type":"text","text":%q}]}],"max_completion_tokens":8}`, model, prompt)
		status, headers, data := f.request(t, http.MethodPost, "/v1/chat/completions", routerKey, body)
		if status != 200 || headers.Get(routeHeader) != model || data != response {
			t.Fatalf("pinned chat %s: %d %s", model, status, data)
		}
	}
	f.assertCalls(t, "openrouter/org/bravo:free", "gemini/gamma", "groq/alpha")
	f.assertCharges(t, 3, 15, 0)
}

func TestPinnedFailureAndAutoFreeEligibility(t *testing.T) {
	first, missing := groq, gemini
	first.models = []string{"without-consent", "alpha"}
	missing.key = false
	f := newFixture(t, []testProvider{first, missing, openRouter}, func(w http.ResponseWriter, _ *http.Request, c mockCall) {
		if c.model == "alpha" {
			http.Error(w, upstream, http.StatusPaymentRequired)
			return
		}
		writeMockJSON(w)
	}, func(text string) string {
		return "version: 1\n" + strings.Replace(text, "data_use: no_train", "data_use: may_train", 1)
	})
	for _, model := range []string{"groq/without-consent", "gemini/gamma", "openrouter/org/bravo", "alpha"} {
		if status, _, _ := f.chat(t, model, ""); status != 404 {
			t.Errorf("ineligible or unqualified pin %s returned %d", model, status)
		}
	}
	if status, headers, body := f.chat(t, "groq/alpha", ""); status != 503 || headers.Get(routeHeader) != "" || strings.Contains(body, upstream) {
		t.Fatalf("failed pin: %d %s", status, body)
	}
	f.assertCalls(t, "groq/alpha")
	const free = "openrouter/org/bravo:free"
	if status, headers, body := f.chat(t, "free/auto", ""); status != 200 || headers.Get(routeHeader) != free || body != response {
		t.Fatalf("free fallback: %d %s", status, body)
	}
	f.assertCalls(t, "groq/alpha", "groq/alpha", free)
}

type registryProbe struct {
	discovered []catalog.Candidate
	seenModel  string
	eligible   int
	selectedID string
}

func (r *registryProbe) Discover(model string) []catalog.Candidate {
	r.seenModel = model
	return append([]catalog.Candidate(nil), r.discovered...)
}

func (r *registryProbe) Eligible(candidates []catalog.Candidate, req chatRequest, now time.Time) []catalog.Candidate {
	result := make([]catalog.Candidate, 0, len(candidates))
	for _, candidate := range candidates {
		if req.supported(candidate.Capabilities(now)) {
			r.eligible++
			if candidate.ID() == r.selectedID {
				result = append(result, candidate)
			}
		}
	}
	return result
}

func TestRegistryEligibilityIsIndependentOfSelection(t *testing.T) {
	f := newFixture(t, []testProvider{groq, openRouter}, func(w http.ResponseWriter, _ *http.Request, _ mockCall) { writeMockJSON(w) })
	g := f.handler.(*gateway)
	original := g.registry.Discover(catalog.Auto)
	probe := &registryProbe{discovered: original, selectedID: original[0].ID()}
	g.registry = probe
	selectorCalls := 0
	g.selector = selectorFunc(func(candidates []catalog.Candidate, _ string) {
		selectorCalls++
		if len(candidates) != 1 || candidates[0].ID() != original[0].ID() {
			t.Errorf("selector received unexpected eligible candidates: %v", candidateIDs(candidates))
		}
	})
	status, headers, _ := f.request(t, http.MethodPost, "/v1/chat/completions", routerKey, chatBody(catalog.Auto, ""))
	if status != http.StatusOK || probe.seenModel != catalog.Auto || probe.eligible != len(original) || selectorCalls != 1 {
		t.Fatalf("status=%d model=%q eligible=%d/%d selector calls=%d", status, probe.seenModel, probe.eligible, len(original), selectorCalls)
	}
	if headers.Get(routeHeader) != original[0].ID() {
		t.Fatalf("route=%q, want %q", headers.Get(routeHeader), original[0].ID())
	}
}

func candidateIDs(candidates []catalog.Candidate) []string {
	ids := make([]string, len(candidates))
	for i, candidate := range candidates {
		ids[i] = candidate.ID()
	}
	return ids
}

type selectorFunc func([]catalog.Candidate, string)

func (f selectorFunc) Select(candidates []catalog.Candidate, strategy string) {
	f(candidates, strategy)
}

func TestOrderedFallbackAndCooldown(t *testing.T) {
	first, second := groq, openRouter
	first.models = []string{"alpha", "alpha-2"}
	f := newFixture(t, []testProvider{first, second, gemini}, func(w http.ResponseWriter, _ *http.Request, c mockCall) {
		switch c.provider {
		case "groq":
			w.Header().Set("Retry-After", "120")
			http.Error(w, upstream, 429)
		case "openrouter":
			http.Error(w, upstream, 503)
		default:
			writeMockJSON(w)
		}
	})
	if status, header, body := f.chat(t, "free/auto", ""); status != 503 || header.Get(routeHeader) != "" ||
		!strings.Contains(body, "groq/alpha-2") || !strings.Contains(body, "upstream_unavailable") || strings.Contains(body, upstream) {
		t.Fatalf("attempt budget: %d %s", status, body)
	}
	f.assertCalls(t, "groq/alpha", "openrouter/org/bravo:free", "openrouter/org/bravo:free")
	if status, _, _ := f.chat(t, "groq/alpha-2", ""); status != 429 {
		t.Fatalf("persisted group cooldown returned %d", status)
	}
	other, err := quota.Open(f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.Reserve(t.Context(), "first", quota.Limits{RPM: 60}, 1); !errors.Is(err, quota.ErrLimited) {
		t.Fatalf("independent store missed cooldown: %v", err)
	}
	if status, header, _ := f.chat(t, "free/auto", ""); status != 200 || header.Get(routeHeader) != "gemini/gamma" {
		t.Fatalf("503 fallback returned %d, route %s", status, header.Get(routeHeader))
	}
	f.assertCalls(t, "groq/alpha", "openrouter/org/bravo:free", "openrouter/org/bravo:free", "openrouter/org/bravo:free", "openrouter/org/bravo:free", "gemini/gamma")
	estimate := defaultOutput + len(prompt) + 16 + 32
	f.assertCharges(t, 6, 5*estimate+5, 0)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, secret := range []string{routerKey, "groq-secret", "openrouter-secret", prompt, upstream, "mock response"} {
		if strings.Contains(f.log.String(), secret) {
			t.Error("sensitive text leaked into logs")
		}
	}
}

func TestCredentialDisableAndRequestErrors(t *testing.T) {
	f := newFixture(t, []testProvider{groq, openRouter, gemini}, func(w http.ResponseWriter, _ *http.Request, call mockCall) {
		if call.provider == "groq" {
			http.Error(w, upstream, 401)
			return
		}
		http.Error(w, upstream, 422)
	})
	for range 2 {
		if status, _, body := f.chat(t, "free/auto", ""); status != 422 || !strings.Contains(body, "upstream_rejected_request") || strings.Contains(body, upstream) {
			t.Fatalf("request-specific error: %d %s", status, body)
		}
	}
	if status, _, _ := f.chat(t, "groq/alpha", ""); status != 503 {
		t.Fatalf("disabled pinned route returned %d", status)
	}
	if _, _, body := f.request(t, http.MethodGet, "/v1/models", routerKey, ""); strings.Contains(body, "groq/alpha") {
		t.Fatal("disabled credential is still listed")
	}
	f.assertCalls(t, "groq/alpha", "openrouter/org/bravo:free", "openrouter/org/bravo:free")
}

func TestAutoAllLimited(t *testing.T) {
	third := gemini
	third.models = []string{"gamma", "gamma-2"}
	f := newFixture(t, []testProvider{groq, openRouter, third}, func(w http.ResponseWriter, _ *http.Request, _ mockCall) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, upstream, 429)
	})
	for range 2 {
		if status, header, body := f.chat(t, "free/auto", ""); status != 429 || header.Get(routeHeader) != "" ||
			!strings.Contains(body, "rate_limit_exceeded") || strings.Contains(body, upstream) {
			t.Fatalf("all limited: %d %s", status, body)
		}
	}
	f.assertCalls(t, "groq/alpha", "openrouter/org/bravo:free", "gemini/gamma")
}

func TestStreamingCommitAndAccounting(t *testing.T) {
	for _, tc := range []struct {
		name, first, want string
		calls             []string
		tokens            int
	}{
		{"fallback before first frame", "data: invalid\n\n", chunk + finish + usage + done, []string{"groq/alpha", "groq/alpha", "gemini/gamma"}, 2*(defaultOutput+len(prompt)+48) + 5},
		{"truncation after commit", chunk, chunk + "event: error\ndata: {\"error\":{\"message\":\"Upstream stream interrupted\",\"type\":\"upstream_error\"}}\n\n", []string{"groq/alpha"}, defaultOutput + len(prompt) + 48},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, []testProvider{groq, gemini}, func(w http.ResponseWriter, _ *http.Request, c mockCall) {
				w.Header().Set("Content-Type", "text/event-stream")
				if string(c.fields["stream_options"]) != `{"include_usage":true}` {
					t.Error("stream usage option did not reach mock")
				}
				if c.provider == "groq" {
					io.WriteString(w, tc.first)
					return
				}
				io.WriteString(w, chunk+finish+usage+done)
			})
			status, header, body := f.chat(t, "free/auto", `,"stream":true,"stream_options":{"include_usage":true}`)
			if status != 200 || header.Get("Content-Type") != "text/event-stream" || header.Get(routeHeader) != tc.calls[len(tc.calls)-1] || body != tc.want {
				t.Fatalf("stream: %d %v %s", status, header, body)
			}
			f.assertCalls(t, tc.calls...)
			f.assertCharges(t, len(tc.calls), tc.tokens, 0)
		})
	}
}

func TestCancellationChargesDispatchedAttempt(t *testing.T) {
	dispatched, canceled := make(chan struct{}), make(chan struct{})
	f := newFixture(t, []testProvider{groq, gemini}, func(_ http.ResponseWriter, r *http.Request, _ mockCall) {
		close(dispatched)
		<-r.Context().Done()
		close(canceled)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.addr+"/v1/chat/completions", strings.NewReader(chatBody("free/auto", "")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+routerKey)
	req.Header.Set("Content-Type", "application/json")
	finished := make(chan error, 1)
	go func() {
		res, err := f.client.Do(req)
		if res != nil {
			res.Body.Close()
		}
		finished <- err
	}()
	select {
	case <-dispatched:
	case <-time.After(3 * time.Second):
		t.Fatal("mock never received the request")
	}
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("client cancellation: %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not reach mock")
	}
	f.assertCharges(t, 1, defaultOutput+len(prompt)+48, 0)
	f.assertCalls(t, "groq/alpha")
}

func TestStreamCancellationAfterFirstEvent(t *testing.T) {
	canceled := make(chan struct{})
	f := newFixture(t, []testProvider{groq, gemini}, func(w http.ResponseWriter, r *http.Request, c mockCall) {
		if c.provider != "groq" {
			t.Error("canceled stream fell back")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(canceled)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.addr+"/v1/chat/completions", strings.NewReader(chatBody("free/auto", `,"stream":true`)))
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
	frame := make([]byte, len(chunk))
	if _, err := io.ReadFull(res.Body, frame); err != nil || string(frame) != chunk || res.Header.Get(routeHeader) != "groq/alpha" {
		t.Fatalf("first frame: %s (%v)", frame, err)
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("stream cancellation did not reach mock")
	}
	f.assertCharges(t, 1, defaultOutput+len(prompt)+48, 0)
	f.assertCalls(t, "groq/alpha")
}

func (f *fixture) assertCharges(t *testing.T, wantCount, wantTokens, wantPending int) {
	t.Helper()
	db, err := sql.Open("sqlite", f.db)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count, tokens, pending int
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := db.QueryRow(`SELECT count(*),coalesce(sum(tokens),0),coalesce(sum(pending),0) FROM quota_usage`).Scan(&count, &tokens, &pending)
		if err == nil && count == wantCount && tokens == wantTokens && pending == wantPending {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("quota charges = %d/%d/%d, want %d/%d/%d; error: %v", count, tokens, pending, wantCount, wantTokens, wantPending, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOfficialSDK(t *testing.T) {
	python, nodeDir := os.Getenv("PARA_SDK_PYTHON"), os.Getenv("PARA_SDK_NODE_DIR")
	if python == "" && nodeDir == "" {
		t.Skip("set PARA_SDK_PYTHON or PARA_SDK_NODE_DIR to run the official SDK smoke tests")
	}
	f := newFixture(t, []testProvider{groq}, func(w http.ResponseWriter, _ *http.Request, c mockCall) {
		if string(c.fields["stream"]) != "true" {
			writeMockJSON(w)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk)
		if !bytes.Contains(c.fields["messages"], []byte("truncate")) {
			io.WriteString(w, finish+usage+done)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	baseURL := f.addr + "/v1"
	if python != "" {
		t.Run("Python", func(t *testing.T) {
			cmd := exec.CommandContext(ctx, python, "testdata/openai_smoke.py", baseURL, routerKey)
			runSDK(t, cmd)
		})
	}
	if nodeDir != "" {
		t.Run("JavaScript", func(t *testing.T) {
			script, err := os.ReadFile("testdata/openai_smoke.mjs")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-", baseURL, routerKey)
			cmd.Dir = nodeDir
			cmd.Stdin = bytes.NewReader(script)
			runSDK(t, cmd)
		})
	}
}

func runSDK(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	cmd.Env = append(os.Environ(), "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("SDK smoke failed: %v\n%s", err, output)
	}
	t.Logf("%s", output)
}
