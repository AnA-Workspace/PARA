package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type listenerLog struct {
	slog.Handler
	addresses chan string
}

func (l listenerLog) Enabled(_ context.Context, level slog.Level) bool {
	return level == slog.LevelInfo
}

func (l listenerLog) Handle(_ context.Context, record slog.Record) error {
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "address" {
			l.addresses <- attr.Value.String()
		}
		return true
	})
	return nil
}

func listenerCatalog(t *testing.T, listen, managementField string) string {
	t.Helper()
	path := testCatalog(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(data), "  listen: 127.0.0.1:0\n", fmt.Sprintf("  listen: %q\n", listen)+managementField, 1)
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSeparateManagementListener(t *testing.T) {
	t.Setenv("PARA_ADMIN_KEY", testAdminKey)
	path := listenerCatalog(t, "127.0.0.1:0", "  admin_listen: 127.0.0.1:0\n")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ready := make(chan string, 2)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		entered <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"models":[]}`))}, nil
	})
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = run(ctx, path, serverOptions{codexTransport: transport}, slog.New(listenerLog{slog.DiscardHandler, ready}))
		close(done)
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("listeners did not stop")
		}
	}()
	address := func() string {
		t.Helper()
		select {
		case addr := <-ready:
			return addr
		case <-done:
			t.Fatalf("server stopped before startup: %v", runErr)
		case <-ctx.Done():
			t.Fatal("listener startup timed out")
		}
		return ""
	}
	public, management := address(), address()
	localTransport := &http.Transport{DisableKeepAlives: true}
	defer localTransport.CloseIdleConnections()
	client := &http.Client{Transport: localTransport, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(addr, method, path, body string) *http.Request {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	check := func(r *http.Request, status int, contains string) {
		t.Helper()
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status || !strings.Contains(string(data), contains) {
			t.Fatalf("%s %s: status %d, want %d and body containing %q (read error: %v)", r.Method, r.URL, resp.StatusCode, status, contains, err)
		}
	}
	const preview = "/admin/routes/preview"
	const codexModels = "/codex/models?client_version=0.178.0"
	for _, path := range []string{"/admin", "/admin/", "/metrics", "/admin/codex-login/status", "/admin/credentials"} {
		r := request(public, "GET", path, "")
		r.SetBasicAuth("admin", testAdminKey)
		check(r, 404, "")
	}
	for _, path := range []string{preview, "/admin/keys/issue", "/admin/strategy"} {
		r := request(public, "POST", path, chatBody)
		r.Header.Set("Authorization", "Bearer "+testAPIKey)
		r.Header.Set("Origin", "http://"+public)
		check(r, 404, "")
	}
	for _, path := range []string{"/v1/models", codexModels} {
		r := request(management, "GET", path, "")
		r.Header.Set("Authorization", "Bearer "+testAPIKey)
		r.Header.Set("X-PARA-Key", testAPIKey)
		check(r, 404, "")
	}
	check(request(management, "POST", "/v1/chat/completions", chatBody), 404, "")
	check(request(public, "GET", "/healthz", ""), 200, "ok\n")
	check(request(public, "GET", "/v1/models", ""), 401, "invalid_api_key")
	r := request(public, "GET", "/v1/models", "")
	r.Header.Set("Authorization", "Bearer "+testAPIKey)
	check(r, 200, "groq/alpha")
	check(request(management, "GET", "/admin/", ""), 200, "http://"+public+"/codex")
	r = request(management, "GET", "/admin/", "")
	r.Host = "foreign.example"
	r.Header.Set("X-Forwarded-Host", management)
	check(r, 403, "")
	check(request(management, "GET", "/metrics", ""), 401, "")
	r = request(management, "GET", "/metrics", "")
	r.SetBasicAuth("admin", testAdminKey)
	check(r, 200, "para_upstream_attempts_total 0")
	check(request(management, "POST", preview, chatBody), 401, "invalid_api_key")
	r = request(management, "POST", preview, chatBody)
	r.Header.Set("Authorization", "Bearer "+testAPIKey)
	r.Header.Set("Content-Type", "application/json")
	check(r, 200, `"reason":"eligible"`)
	for origin, status := range map[string]int{"": 403, "null": 403, "http://" + public: 403, "http://" + management: 303} {
		r := request(management, "POST", "/admin/strategy", "strategy=fastest")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		check(r, status, "")
	}

	// A request already in dispatch is allowed to finish after both sockets stop accepting.
	r = request(public, "GET", codexModels, "")
	r.Header.Set("Authorization", "Bearer chatgpt-test-token")
	r.Header.Set("X-PARA-Key", testAPIKey)
	response := make(chan error, 1)
	go func() {
		resp, err := client.Do(r)
		if err == nil {
			defer resp.Body.Close()
			data, readErr := io.ReadAll(resp.Body)
			if readErr != nil || resp.StatusCode != 200 || string(data) != `{"models":[]}` {
				err = fmt.Errorf("in-flight request did not finish: status %d, read error %v", resp.StatusCode, readErr)
			}
		}
		response <- err
	}()
	select {
	case <-entered:
	case err := <-response:
		t.Fatalf("public Codex did not dispatch: %v", err)
	case <-ctx.Done():
		t.Fatal("mock Codex did not start")
	}
	cancel()
	for _, addr := range []string{public, management} {
		deadline := time.Now().Add(2 * time.Second)
		for {
			conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
			if err != nil {
				break
			}
			conn.Close()
			if time.Now().After(deadline) {
				t.Fatalf("listener %s still accepts connections", addr)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	select {
	case <-done:
		t.Fatal("server stopped before the active request drained")
	default:
	}
	close(release)
	if err := <-response; err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if runErr != nil {
			t.Fatal(runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run did not return after draining")
	}
}

func TestListenerBindFailures(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	addr := occupied.Addr().String()
	for _, tc := range []struct{ name, public, failure string }{
		{"public", addr, "gateway"},
		{"management", "127.0.0.1:0", "management"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := listenerCatalog(t, tc.public, "  admin_listen: "+addr+"\n")
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			ready := make(chan string, 2)
			err := run(ctx, path, serverOptions{}, slog.New(listenerLog{slog.DiscardHandler, ready}))
			if err == nil || !strings.Contains(err.Error(), "configured "+tc.failure+" address") || len(ready) != 0 {
				t.Fatalf("expected startup failure before either server starts; got %v", err)
			}
		})
	}
}
