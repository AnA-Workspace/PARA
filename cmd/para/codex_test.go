package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
			err = run(path, serverOptions{codexGateway: true}, slog.New(slog.DiscardHandler))
			if err == nil || (!strings.Contains(err.Error(), "-codex-gateway requires an explicit loopback") &&
				!(name == "hostname" && strings.Contains(err.Error(), "requires IP:port"))) {
				t.Fatalf("expected listen rejection, got %v", err)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(path), "quota.db")); !os.IsNotExist(err) {
				t.Fatal("invalid loopback configuration opened the database")
			}
		})
	}
}

func TestCodexRoutesAndClientKeys(t *testing.T) {
	path := testCatalog(t)
	cfg, err := catalog.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !explicitLoopback(path, cfg.Listen) {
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
		h, closeStores, err := openHandler(cfg, adminKey, serverOptions{
			codexGateway: enabled, codexTransport: transport,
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
	disabled := start(testAdminKey, false)
	check(disabled, "GET", list, testAPIKey, chatGPT, 404)
	check(disabled, "POST", "/codex/responses", testAPIKey, chatGPT, 404)
	enabled := start(testAdminKey, true)
	check(enabled, "GET", list, "", chatGPT, 401)
	check(enabled, "GET", list, testAdminKey, chatGPT, 401)
	check(enabled, "GET", list, "invalid", chatGPT, 401)
	check(enabled, "GET", list, testAPIKey, "", 401)
	check(enabled, "POST", list, testAPIKey, chatGPT, 405)
	check(enabled, "GET", "/codex/responses", testAPIKey, chatGPT, 405)
	check(enabled, "POST", "/codex/responses/compact", testAPIKey, chatGPT, 404)
	check(enabled, "GET", "/v1/models", testAPIKey, chatGPT, 401)
	check(enabled, "GET", "/v1/models", "", "Bearer "+testAPIKey, 200)
	check(enabled, "POST", "/v1/responses", testAPIKey, chatGPT, 404)
	check(enabled, "GET", "/admin/", "", "", 401)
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
	adminAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+testAdminKey))
	page := check(enabled, "GET", "/admin/", "", adminAuth, 200)
	id := regexp.MustCompile(`name="id" value="([a-f0-9]{32})"`).FindStringSubmatch(page)
	if id == nil {
		t.Fatal("admin did not display the public key ID")
	}
	// Even a valid managed key is rejected when configured as the admin credential.
	check(start(managed[1], true), "GET", list, managed[1], chatGPT, 401)
	adminPost(t, enabled, "/admin/keys/revoke", testAdminKey, enabled.URL, "", "id="+id[1], 303)
	check(enabled, "GET", list, managed[1], chatGPT, 401)
	if upstreamCalls.Load() != 2 {
		t.Fatalf("got %d upstream calls, want 2", upstreamCalls.Load())
	}
}
