package main

import (
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"para/assets"
	"para/internal/catalog"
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
	err := run(path, serverOptions{}, slog.New(slog.DiscardHandler))
	if err == nil || err.Error() != "PARA_ADMIN_KEY must differ from the router key" {
		t.Fatal("expected startup to reject reused router key")
	}
}

func TestOperatorRoutesAndQuotaRestart(t *testing.T) {
	config, err := catalog.Read(testCatalog(t))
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
		h, closeStores, err := openHandler(config, key, serverOptions{disableCodex: true}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(h)
		stop := sync.OnceFunc(func() { server.Close(); closeStores() })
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
			for _, private := range []string{testAPIKey, testAdminKey, testUpstream, testPrompt, config.Server.DBPath, "mock completion", "docs/test-only"} {
				if strings.Contains(text, private) {
					t.Errorf("%s contains private data", path)
				}
			}
		}
		return text
	}

	adminAuth := "basic:" + testAdminKey
	for _, path := range []string{"/admin/hoj", "/admin/codex", "/admin/strategy", "/admin/keys/issue", "/admin/keys/revoke"} {
		check("POST", path, "", "", 401)
		check("POST", path, testAPIKey, "", 401)
		check("GET", path, adminAuth, "", 405)
	}
	check("GET", "/admin/", adminAuth, "", 200, "현재 전략: <code>ordered</code>", "YAML 기본값: <code>ordered</code>")
	adminPost(t, server, "/admin/strategy", testAdminKey, "https://other.example", "cross-site", "strategy=adaptive", 403)
	adminPost(t, server, "/admin/codex", testAdminKey, "https://other.example", "cross-site", "enabled=true", 403)
	adminPost(t, server, "/admin/codex", testAdminKey, server.URL, "", "enabled=true", 303)
	adminPost(t, server, "/admin/strategy", testAdminKey, server.URL, "", "strategy=adaptive", 303)
	adminPost(t, server, "/admin/strategy", testAdminKey, server.URL, "", "strategy=unknown", 400)
	adminPost(t, server, "/admin/keys/issue", testAdminKey, server.URL, "", "label="+strings.Repeat("x", 1024), 413)
	// Public HTTP Chromium sends Origin without Fetch Metadata. Null/missing
	// origins must still fail rather than weakening CSRF validation.
	for _, origin := range []string{"null", "", "http://foreign.example", server.URL + ".evil"} {
		adminPost(t, server, "/admin/keys/issue", testAdminKey, origin, "", "label=blocked", 403)
	}
	adminPost(t, server, "/admin/keys/issue", testAdminKey, server.URL, "", "label="+url.QueryEscape(strings.Repeat("한", 43)), 400)
	issued := adminPost(t, server, "/admin/keys/issue", testAdminKey, server.URL, "", "label="+url.QueryEscape("테스트 <SDK>"), 200)
	match := regexp.MustCompile(`<textarea id="issued-key"[^>]*>(para_[\w-]+)</textarea>`).FindStringSubmatch(issued)
	if match == nil || !strings.Contains(issued, "테스트 &lt;SDK&gt;") {
		t.Fatal("issuance did not display the credential and escaped label")
	}
	managedKey := match[1]
	check("GET", "/v1/models", managedKey, "", 200, "groq/alpha")
	check("GET", "/admin/", "basic:"+managedKey, "", 401)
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
`, server.URL+"/v1", managedKey, testPrompt)
			cmd.Env = append(os.Environ(), "NO_PROXY=127.0.0.1", "no_proxy=127.0.0.1")
			chatDone <- cmd.Run()
			return
		}
		req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/v1/chat/completions", strings.NewReader(chatBody))
		if err != nil {
			chatDone <- err
			return
		}
		req.Header.Set("Authorization", "Bearer "+managedKey)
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
	page = check("GET", "/admin/", adminAuth, "", 200, "<td>1 / 1</td>", "<td>5 / 10000</td>",
		"현재 전략: <code>adaptive</code>", "YAML 기본값: <code>ordered</code>", "테스트 &lt;SDK&gt;")
	if strings.Contains(page, managedKey) {
		t.Fatal("dashboard displayed the issued secret on a later request")
	}
	check("GET", "/v1/models", managedKey, "", 200, "groq/alpha")
	check("POST", "/v1/chat/completions", testAPIKey, chatBody, 429)
	check("GET", "/metrics", adminAuth, "", 200, "para_requests_failed_total 1\n", "para_upstream_attempts_total 0\n")
	match = regexp.MustCompile(`name="id" value="([a-f0-9]{32})"`).FindStringSubmatch(page)
	if match == nil {
		t.Fatal("dashboard did not list the public key ID")
	}
	adminPost(t, server, "/admin/keys/revoke", testAdminKey, server.URL, "", "id="+match[1], 303)
	check("GET", "/v1/models", managedKey, "", 401)
	check("POST", "/v1/chat/completions", managedKey, chatBody, 401)
	check("GET", "/v1/models", testAPIKey, "", 200, "groq/alpha")
	if len(entered) != 0 {
		t.Fatal("upstream called despite persisted limit")
	}
	server, _ = start("")
	check("GET", "/admin/", adminAuth, "", 404)
	check("GET", "/metrics", adminAuth, "", 404)
	check("GET", "/healthz", "", "", 200)
}

func adminPost(t *testing.T, server *httptest.Server, path, key, origin, fetchSite, body string, status int) string {
	t.Helper()
	client := *server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.SetBasicAuth("admin", key)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if fetchSite != "" {
		req.Header.Set("Sec-Fetch-Site", fetchSite)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != status || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("POST %s: status %d, want %d and no-store", path, resp.StatusCode, status)
	}
	if location := resp.Header.Get("Location"); (status == 303 && location != "/admin/") || (status != 303 && location != "") {
		t.Fatal("unexpected redirect for admin action")
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestLocalAdminRequiresExplicitLoopback(t *testing.T) {
	for name, listen := range map[string]string{
		"absent": "", "empty": "  listen: ''", "ipv4-wildcard": "  listen: 0.0.0.0:0",
		"ipv6-wildcard": "  listen: '[::]:0'", "hostname": "  listen: localhost:0",
	} {
		t.Run(name, func(t *testing.T) {
			path := testCatalog(t)
			contents, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			updated := strings.Replace(string(contents), "  listen: 127.0.0.1:0", listen, 1)
			if err := os.WriteFile(path, []byte(updated), 0600); err != nil {
				t.Fatal(err)
			}
			err = run(path, serverOptions{localAdmin: true}, slog.New(slog.DiscardHandler))
			if err == nil || (!strings.Contains(err.Error(), "explicit loopback") && !strings.Contains(err.Error(), "requires IP:port")) {
				t.Fatalf("expected listen rejection, got %v", err)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(path), "quota.db")); !os.IsNotExist(err) {
				t.Fatal("invalid local mode must fail before opening databases")
			}
		})
	}
}

func TestLocalAdminRoutes(t *testing.T) {
	path := testCatalog(t)
	config, err := catalog.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !config.ExplicitLoopback() {
		t.Fatal("local mode denied for explicit loopback")
	}
	h, closeStores, err := openHandler(config, "", serverOptions{localAdmin: true}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer closeStores()
	server := httptest.NewServer(h)
	defer server.Close()
	for _, path := range []string{"/admin/", "/metrics", "/v1/models"} {
		want := 200
		if path == "/v1/models" {
			want = 401
		}
		resp, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s: status %d, want %d", path, resp.StatusCode, want)
		}
	}
	adminPost(t, server, "/admin/keys/issue", "", "https://other.example", "", "label=local", 403)
	adminPost(t, server, "/admin/keys/issue", "", strings.Replace(server.URL, "http:", "https:", 1), "", "label=local", 403)
	adminPost(t, server, "/admin/keys/issue", "", "", "", "label=local", 403)
	adminPost(t, server, "/admin/strategy", "", "", "same-origin", "strategy=fastest", 303)
	req := httptest.NewRequest("GET", "http://example.test/admin/", nil)
	req.Header.Set("X-Forwarded-Host", "127.0.0.1")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Errorf("external Host in local mode: status %d, want 403", w.Code)
	}
}
