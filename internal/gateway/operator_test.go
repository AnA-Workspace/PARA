package gateway

import (
	"net/http"
	"path/filepath"
	"testing"

	"para/internal/catalog"
	"para/internal/operator"
)

func TestManagedKeysAndLiveStrategy(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "operator.db")
	state, err := operator.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	key, token, err := state.IssueKey(ctx, "Test client")
	if err != nil {
		t.Fatal(err)
	}
	f := newOperatorFixture(t, []testProvider{groq, openRouter}, func(w http.ResponseWriter, _ *http.Request, _ mockCall) {
		writeMockJSON(w)
	}, state, func(yaml string) string { return "routing: {strategy: weighted}\n" + yaml })
	if got := f.handler.Snapshot().Strategy; got != "weighted" {
		t.Fatalf("initial strategy = %q, want YAML default", got)
	}
	if err := state.SetStrategy(ctx, "ordered"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := f.request(t, http.MethodGet, "/v1/models", token, ""); code != 200 {
		t.Fatalf("managed key models returned %d", code)
	}
	if code, _, _ := f.request(t, http.MethodGet, "/admin/", token, ""); code != 404 {
		t.Fatalf("gateway should have no admin routes, got %d", code)
	}
	chat := func(credential, model, route string) {
		t.Helper()
		code, headers, _ := f.request(t, http.MethodPost, "/v1/chat/completions", credential, chatBody(model, ""))
		if code != 200 || headers.Get(routeHeader) != route {
			t.Fatalf("chat %s returned %d with route %q, want %s", model, code, headers.Get(routeHeader), route)
		}
	}
	const first, second = "groq/alpha", "openrouter/org/bravo:free"
	chat(token, second, second) // Give only the second route an observation.
	other, err := operator.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.SetStrategy(ctx, "adaptive"); err != nil {
		t.Fatal(err)
	}
	chat(token, catalog.Auto, second)
	chat(token, first, first) // Pinned routing ignores the strategy.
	if got := f.handler.Snapshot().Strategy; got != "adaptive" {
		t.Fatalf("updated strategy = %q, want adaptive", got)
	}
	if err := other.SetStrategy(ctx, "ordered"); err != nil {
		t.Fatal(err)
	}
	chat(routerKey, catalog.Auto, first)
	if err := other.RevokeKey(ctx, key.ID); err != nil {
		t.Fatal(err)
	}
	assertRevoked := func(credential string) {
		t.Helper()
		if code, _, _ := f.request(t, http.MethodGet, "/v1/models", credential, ""); code != 401 {
			t.Fatalf("unauthorized models returned %d", code)
		}
		if code, _, _ := f.request(t, http.MethodPost, "/v1/chat/completions", credential, chatBody(catalog.Auto, "")); code != 401 {
			t.Fatalf("unauthorized chat returned %d", code)
		}
	}
	assertRevoked(token)
	_, active, err := other.IssueKey(ctx, "Valid while store is open")
	if err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	assertRevoked(active)
	if code, _, _ := f.request(t, http.MethodGet, "/v1/models", routerKey, ""); code != 200 {
		t.Fatalf("legacy key models returned %d with closed store", code)
	}
	chat(routerKey, first, first)
	if got := f.handler.Snapshot().Strategy; got != "weighted" {
		t.Fatalf("strategy with closed store = %q, want YAML default", got)
	}
	f.assertCalls(t, second, second, first, first, first)
}
