package main

import (
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"para/assets"
	"para/internal/catalog"
	"para/internal/gateway"
	"para/internal/quota"
)

const (
	testAPIKey   = "test-router-key"
	testAdminKey = "test-admin-key"
	testUpstream = "test-provider-key"
	testPrompt   = "private-test-prompt"
	chatBody     = `{"model":"free/auto","messages":[{"role":"user","content":"` + testPrompt + `"}],"max_tokens":8}`
)

type mockTransport func(*http.Request) (*http.Response, error)

func (f mockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testCatalog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	t.Setenv("PARA_API_KEY", testAPIKey)
	t.Setenv("GROQ_API_KEY", testUpstream)
	contents := fmt.Sprintf(`server:
  listen: 127.0.0.1:0
  db_path: %q
  api_key_env: PARA_API_KEY
providers:
  - id: groq
    enabled: true
    api_key_env: GROQ_API_KEY
    no_paid_overflow: true
    group: shared
    limits: {rpm: 1, rpd: 20, tpm: 10000}
    models:
      - id: alpha
        free_verified: true
        evidence: https://console.groq.com/docs/test-only
        verified_at: %q
        data_use: no_train
      - id: beta
        free_verified: true
        evidence: https://console.groq.com/docs/test-only
        verified_at: %q
        data_use: no_train
  - id: gemini
    enabled: false
    api_key_env: GEMINI_API_KEY
`, filepath.Join(dir, "quota.db"), time.Now().UTC().Format(time.DateOnly), time.Now().UTC().Format(time.DateOnly))
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAdminKeyCannotMatchRouterKey(t *testing.T) {
	path := testCatalog(t)
	t.Setenv("PARA_ADMIN_KEY", testAPIKey)
	err := run(path, slog.New(slog.DiscardHandler))
	if err == nil || err.Error() != "PARA_ADMIN_KEY must differ from the router key" {
		t.Fatal("expected startup to reject reused router key")
	}
}

func TestOperatorRoutesAndQuotaRestart(t *testing.T) {
	cfg, err := catalog.Load(testCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	original := http.DefaultTransport
	http.DefaultTransport = mockTransport(func(r *http.Request) (*http.Response, error) {
		// Never fall back to a real transport, even if the production URL changes.
		if r.URL.Host != "api.groq.com" || r.Header.Get("Authorization") != "Bearer "+testUpstream {
			return nil, fmt.Errorf("unexpected mock upstream request")
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"id":"mock","object":"chat.completion","created":1,"model":"alpha","choices":[{"index":0,"message":{"role":"assistant","content":"mock completion"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	start := func(key string) (*httptest.Server, func()) {
		t.Helper()
		store, err := quota.Open(cfg.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(routes(gateway.New(cfg, store, slog.New(slog.DiscardHandler)), store, key))
		stop := func() { server.Close(); store.Close() }
		t.Cleanup(stop)
		return server, stop
	}
	server, stop := start(testAdminKey)
	check := func(method, path, auth, body string, status int, contains ...string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if key, ok := strings.CutPrefix(auth, "basic:"); ok {
			req.SetBasicAuth("admin", key)
		} else if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s %s: status %d, want %d (read error: %v)", method, path, resp.StatusCode, status, err)
		}
		text := string(b)
		for _, fragment := range contains {
			if !strings.Contains(text, fragment) {
				t.Errorf("%s missing expected fragment %q", path, fragment)
			}
		}
		if path == "/admin/" || path == "/metrics" {
			for _, private := range []string{testAPIKey, testAdminKey, testUpstream, testPrompt, cfg.DBPath, "mock completion", "docs/test-only"} {
				if strings.Contains(text, private) {
					t.Errorf("%s contains private data", path)
				}
			}
		}
		return text
	}

	adminAuth := "basic:" + testAdminKey
	chatDone := make(chan error, 1)
	// The mock holds one chat in flight while the operator endpoints read state.
	go func() {
		if python := os.Getenv("PARA_SDK_PYTHON"); python != "" {
			cmd := exec.CommandContext(t.Context(), python, "-c", `
import sys
from openai import OpenAI
with OpenAI(base_url=sys.argv[1], api_key=sys.argv[2], max_retries=0) as client:
    result = client.chat.completions.create(model="free/auto", messages=[{"role":"user","content":sys.argv[3]}], max_tokens=8)
    assert result.choices[0].message.content == "mock completion"
`, server.URL+"/v1", testAPIKey, testPrompt)
			cmd.Env = append(os.Environ(), "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
			chatDone <- cmd.Run()
			return
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/v1/chat/completions", strings.NewReader(chatBody))
		if err != nil {
			chatDone <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.Client().Do(req)
		if err == nil {
			defer resp.Body.Close()
			var b []byte
			b, err = io.ReadAll(resp.Body)
			if err == nil && (resp.StatusCode != 200 || !strings.Contains(string(b), "mock completion")) {
				err = fmt.Errorf("unexpected chat response: status %d", resp.StatusCode)
			}
		}
		chatDone <- err
	}()
	select {
	case <-entered:
	case err := <-chatDone:
		t.Fatalf("chat ended before dispatch: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("chat did not enter mock provider")
	}
	if got := check("GET", "/healthz", "", "", 200); got != "ok\n" {
		t.Fatal("health response should contain only ok")
	}
	check("GET", "/v1/models", testAPIKey, "", 200, "groq/alpha")
	check("GET", "/v1/models", adminAuth, "", 401)
	for _, path := range []string{"/admin/", "/metrics"} {
		check("GET", path, "", "", 401)
		check("GET", path, testAPIKey, "", 401)
		check("GET", path, "basic:"+testAPIKey, "", 401)
		check("POST", path, adminAuth, "", 405)
	}
	page := check("GET", "/admin/", adminAuth, "", 200, "PARA 관리", "groq/alpha", "groq/beta", "gemini", "<td>1 / 1</td>")
	if !strings.Contains(html.UnescapeString(page), "data:image/svg+xml;base64,"+base64.StdEncoding.EncodeToString([]byte(assets.LogoSVG))) {
		t.Error("dashboard missing embedded logo")
	}
	check("GET", "/metrics", adminAuth, "", 200, "para_providers 2\n", "para_models 2\n", "para_requests_total 1\n", "para_requests_succeeded_total 0\n")
	unblock()
	if err := <-chatDone; err != nil {
		t.Fatal(err)
	}
	check("GET", "/metrics", adminAuth, "", 200, "para_requests_succeeded_total 1\n", "para_upstream_attempts_total 1\n")
	stop()
	if len(entered) != 0 {
		t.Fatal("unexpected additional upstream attempt")
	}

	server, _ = start(testAdminKey)
	check("GET", "/admin/", adminAuth, "", 200, "<td>1 / 1</td>", "<td>5 / 10000</td>")
	check("POST", "/v1/chat/completions", testAPIKey, chatBody, 429)
	check("GET", "/metrics", adminAuth, "", 200, "para_requests_failed_total 1\n", "para_upstream_attempts_total 0\n")
	if len(entered) != 0 {
		t.Fatal("upstream called despite persisted limit")
	}
	server, _ = start("")
	check("GET", "/admin/", adminAuth, "", 404)
	check("GET", "/metrics", adminAuth, "", 404)
	check("GET", "/healthz", "", "", 200)
}
