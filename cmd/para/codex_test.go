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
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"para/internal/catalog"
)

func TestCodexRequiresExplicitLoopback(t *testing.T) {
	for name, listen := range map[string]string{
		"absent": "", "empty": "  listen: ''", "ipv4-wildcard": "  listen: 0.0.0.0:0",
		"ipv6-wildcard": "  listen: '[::]:0'", "non-loopback": "  listen: 192.0.2.1:0",
		"hostname": "  listen: localhost:0",
	} {
		t.Run(name, func(t *testing.T) {
			path := testCatalog(t)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			data = []byte(strings.Replace(string(data), "  listen: 127.0.0.1:0", listen, 1))
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if config, err := catalog.Read(path); err == nil && config.ExplicitLoopback() {
				t.Fatal("unsafe listener accepted")
			}
		})
	}
}

func TestCodexRoutesAndClientKeys(t *testing.T) {
	path := testCatalog(t)
	config, err := catalog.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !config.ExplicitLoopback() {
		t.Fatal("explicit loopback was rejected")
	}
	const chatGPT = "Bearer chatgpt-test-token"
	const models = `{"models":[{"slug":"mock-codex"}]}`
	var upstreamCalls atomic.Int32
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		if r.Method != http.MethodGet || r.URL.String() != "https://chatgpt.com/backend-api/codex/models?client_version=0.178.0" ||
			r.Header.Get("Authorization") != chatGPT || r.Header.Get("X-PARA-Key") != "" {
			t.Error("incorrect model-list upstream request")
			return nil, fmt.Errorf("unexpected request")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(models))}, nil
	})
	start := func(adminKey string, enabled bool) *httptest.Server {
		t.Helper()
		h, closeStores, err := openHandler(config, adminKey, serverOptions{
			disableCodex: !enabled, codexTransport: transport,
		}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeStores)
		server := httptest.NewServer(h)
		t.Cleanup(server.Close)
		return server
	}
	check := func(server *httptest.Server, method, path, key, auth string, status int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set("X-PARA-Key", key)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if resp.StatusCode != status || err != nil {
			t.Fatalf("%s %s: status %d, want %d, read error %v", method, path, resp.StatusCode, status, err)
		}
		return string(data)
	}
	const list = "/codex/models?client_version=0.178.0"
	adminAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+testAdminKey))
	pageContains := func(server *httptest.Server, fragments ...string) string {
		t.Helper()
		page := check(server, "GET", "/admin/", "", adminAuth, 200)
		for _, fragment := range fragments {
			if !strings.Contains(html.UnescapeString(page), fragment) {
				t.Errorf("dashboard missing %q", fragment)
			}
		}
		return page
	}
	disabled := start(testAdminKey, false)
	check(disabled, "GET", list, testAPIKey, chatGPT, 404)
	check(disabled, "POST", "/codex/responses", testAPIKey, chatGPT, 404)
	pageContains(disabled, "현재 라우팅 <strong>사용 불가", "-codex-gateway=false")
	enabled := start(testAdminKey, true)
	pageContains(enabled, "기본 설정 <strong>활성화", "현재 라우팅 <strong>사용 가능",
		"base_url = \""+enabled.URL+"/codex\"", "CODEX_PARA_KEY", "X-PARA-Key")
	check(enabled, "GET", list, "", chatGPT, 401)
	check(enabled, "GET", list, testAdminKey, chatGPT, 401)
	check(enabled, "GET", list, "invalid", chatGPT, 401)
	check(enabled, "GET", list, testAPIKey, "", 401)
	check(enabled, "POST", list, testAPIKey, chatGPT, 405)
	check(enabled, "GET", "/codex/responses", testAPIKey, chatGPT, 405)
	check(enabled, "POST", "/codex/responses/compact", testAPIKey, chatGPT, 404)
	check(enabled, "GET", "/v1/models", testAPIKey, chatGPT, 401)
	check(enabled, "POST", "/v1/chat/completions", testAPIKey, chatGPT, 401)
	if body := check(enabled, "GET", "/v1/models", "", "Bearer "+testAPIKey, 200); strings.Contains(body, "codex") || !strings.Contains(body, `"id":"free/auto"`) {
		t.Fatalf("unexpected common model listing with Codex enabled: %s", body)
	}
	check(enabled, "POST", "/v1/responses", testAPIKey, chatGPT, 404)
	check(enabled, "GET", "/admin/", "", "", 200)
	if upstreamCalls.Load() != 0 {
		t.Fatal("unsupported or unauthorized request reached the upstream")
	}
	if body := check(enabled, "GET", list, testAPIKey, chatGPT, 200); body != models {
		t.Fatal("model list was changed")
	}
	issued := adminPost(t, enabled, "/admin/keys/issue", testAdminKey, enabled.URL, "", "label=Codex", 200)
	managed := regexp.MustCompile(`<textarea id="issued-key"[^>]*>(para_[\w-]+)</textarea>`).FindStringSubmatch(issued)
	if managed == nil {
		t.Fatal("admin did not issue a managed key")
	}
	check(enabled, "GET", list, managed[1], chatGPT, 200)
	page := check(enabled, "GET", "/admin/", "", adminAuth, 200)
	id := regexp.MustCompile(`name="id" value="([a-f0-9]{32})"`).FindStringSubmatch(page)
	if id == nil {
		t.Fatal("admin did not display the public key ID")
	}
	// Even a valid managed key is rejected when configured as the admin credential.
	check(start(managed[1], true), "GET", list, managed[1], chatGPT, 401)
	adminPost(t, enabled, "/admin/keys/revoke", testAdminKey, enabled.URL, "", "id="+id[1], 303)
	check(enabled, "GET", list, managed[1], chatGPT, 401)
	adminPost(t, enabled, "/admin/codex", testAdminKey, enabled.URL, "", "enabled=false", 303)
	for _, body := range []string{"", "enabled=", "enabled=on", "enabled=true&enabled=false", "enabled=true&enabled=true"} {
		adminPost(t, enabled, "/admin/codex", testAdminKey, enabled.URL, "", body, 400)
	}
	adminPost(t, enabled, "/admin/codex?enabled=true", testAdminKey, enabled.URL, "", "enabled=true", 400)
	adminPost(t, enabled, "/admin/codex", testAdminKey, "https://other.example", "", "enabled=true", 403)
	check(enabled, "GET", list, testAPIKey, chatGPT, 404)
	pageContains(enabled, "저장된 설정 <strong>비활성화", "현재 라우팅 <strong>사용 불가")
	reopened := start(testAdminKey, true)
	check(reopened, "GET", list, testAPIKey, chatGPT, 404)
	adminPost(t, reopened, "/admin/codex", testAdminKey, reopened.URL, "", "enabled=true", 303)
	check(reopened, "GET", list, testAPIKey, chatGPT, 200)
	check(disabled, "GET", list, testAPIKey, chatGPT, 404)
	pageContains(disabled, "저장된 설정 <strong>활성화", "현재 라우팅 <strong>사용 불가", "-codex-gateway=false")

	for _, listen := range []string{"", "0.0.0.0:0", "192.0.2.1:0"} {
		config.Server.Listen = listen
		ineligible := start(testAdminKey, true)
		check(ineligible, "GET", list, testAPIKey, chatGPT, 404)
		check(ineligible, "POST", "/codex/responses", testAPIKey, chatGPT, 404)
		pageContains(ineligible, "저장된 설정 <strong>활성화", "현재 라우팅 <strong>사용 불가", "루프백 IP와 포트를 명시")
	}
	if upstreamCalls.Load() != 3 {
		t.Fatalf("got %d upstream calls, want 3", upstreamCalls.Load())
	}
}
