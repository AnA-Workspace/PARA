package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"para/internal/catalog"
	"para/internal/operator"
)

func TestHOJDashboardRestart(t *testing.T) {
	const providerKey = "mock-hoj-secret"
	model := func(id, evidence string, verifiedAt time.Time) string {
		return fmt.Sprintf("- id: %s\n  free_verified: true\n  evidence: %s\n  verified_at: %s\n  data_use: no_train\n", id, evidence, verifiedAt.UTC().Format(time.DateOnly))
	}
	var calls atomic.Int32
	original := http.DefaultTransport
	http.DefaultTransport = mockTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.String() != "https://aiapi.hoj.kr/api/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer "+providerKey {
			return nil, fmt.Errorf("unexpected upstream request")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"mock","object":"chat.completion","created":1,"model":"saved-model","choices":[{"index":0,"message":{"role":"assistant","content":"mock HOJ completion"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	now := time.Now()
	const evidence = "https://aiapi.hoj.kr/developers"
	path := testCatalog(t)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := fmt.Fprint(f, `  - id: hoj
    api_key_env: HOJ_API_KEY
    group: hoj
    enabled: true
    no_paid_overflow: true
    limits: {rpm: 2, rpd: 20, tpm: 10000}
    models:
      `+strings.ReplaceAll(strings.TrimSpace(model("yaml-model", evidence, now)), "\n", "\n      ")+"\n")
	if closeErr := f.Close(); writeErr != nil || closeErr != nil {
		t.Fatalf("cannot write mock YAML: %v, %v", writeErr, closeErr)
	}
	t.Setenv("HOJ_API_KEY", providerKey)
	start := func() (*httptest.Server, func()) {
		t.Helper()
		cfg, err := catalog.Read(path)
		if err != nil {
			t.Fatal(err)
		}
		h, closeStores, err := openHandler(cfg, testAdminKey, serverOptions{disableCodex: true}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(h)
		stop := sync.OnceFunc(func() { server.Close(); closeStores() })
		t.Cleanup(stop)
		return server, stop
	}
	server, stop := start()
	request := func(method, path, body string, want int) string {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if path == "/admin/" {
			r.SetBasicAuth("admin", testAdminKey)
		} else {
			r.Header.Set("Authorization", "Bearer "+testAPIKey)
		}
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		resp, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s: got %d, want %d, read error %v", method, path, resp.StatusCode, want, err)
		}
		if strings.Contains(string(b), providerKey) {
			t.Fatal("response exposed HOJ key")
		}
		return string(b)
	}
	pageContains := func(fragments ...string) string {
		t.Helper()
		page := request("GET", "/admin/", "", 200)
		for _, fragment := range fragments {
			if !strings.Contains(page, fragment) {
				t.Errorf("dashboard missing %q", fragment)
			}
		}
		return page
	}
	modelsAre := func(want ...string) {
		t.Helper()
		var list struct{ Data []struct{ ID string } }
		if err := json.Unmarshal([]byte(request("GET", "/v1/models", "", 200)), &list); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, m := range list.Data {
			ids = append(ids, m.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("got model IDs %v, want %v", ids, want)
		}
	}
	form := url.Values{
		"enabled": {"true"}, "no_paid_overflow": {"true"}, "rpm": {"5"}, "rpd": {"50"}, "tpm": {"15000"},
		"models": {model("saved-model", evidence, now)},
	}
	post := func(body, origin string, want int) {
		t.Helper()
		text := adminPost(t, server, "/admin/hoj", testAdminKey, origin, "", body, want)
		if strings.Contains(text, providerKey) {
			t.Fatal("form response exposed HOJ key")
		}
	}
	otherModels := []string{"free/auto", "groq/alpha", "groq/beta"}
	withHOJ := func(id string) []string { return append(slices.Clone(otherModels), "hoj/"+id) }
	modelsAre(withHOJ("yaml-model")...)
	pageContains("YAML 기본 설정 <strong>활성화", "<code>HOJ_API_KEY</code> 설정됨", "id: yaml-model")
	post(form.Encode(), "https://other.example", 403)
	post(form.Encode(), "", 403)
	post(form.Encode(), server.URL, 303)
	pageContains("저장된 설정 <strong>활성화", "재시작 대기 중", "RPM 2 / RPD 20 / TPM 10000", "id: saved-model")
	modelsAre(withHOJ("yaml-model")...)

	stop()
	t.Setenv("HOJ_API_KEY", "")
	server, stop = start()
	modelsAre(otherModels...)
	page := pageContains("<code>HOJ_API_KEY</code> 미설정", "name=\"rpm\" min=\"0\" step=\"1\" value=\"5\"",
		"name=\"rpd\" min=\"0\" step=\"1\" value=\"50\"", "name=\"tpm\" min=\"0\" step=\"1\" value=\"15000\"")
	if strings.Contains(page, "재시작 대기 중") {
		t.Fatal("applied HOJ settings still marked pending")
	}
	// Invalid changes cannot replace the saved configuration, even without a key.
	valid := form.Get("models")
	for _, invalid := range []string{
		"", "- id: unverified\n", model("expired", evidence, now.AddDate(0, 0, -31)),
		model("future", evidence, now.AddDate(0, 0, 2)), model("auto", evidence, now),
		model("offsite", "https://untrusted.example/docs", now), model("query", evidence+"?secret="+providerKey, now),
		valid + valid, valid + "---\n[]\n", valid + "  api_key: " + providerKey + "\n",
	} {
		form.Set("models", invalid)
		post(form.Encode(), server.URL, 400)
	}
	form.Set("models", valid)
	form.Set("rpm", "0")
	post(form.Encode(), server.URL, 400)
	form.Set("rpm", "5")
	form.Set("no_paid_overflow", "false")
	post(form.Encode(), server.URL, 400)
	form.Set("no_paid_overflow", "true")
	pageContains("id: saved-model", "등록된 모델 없음")
	stop()
	t.Setenv("HOJ_API_KEY", providerKey)
	server, stop = start()
	modelsAre(withHOJ("saved-model")...)
	pageContains("<code>HOJ_API_KEY</code> 설정됨", "1개 모델 등록됨")
	request("POST", "/v1/chat/completions", strings.Replace(chatBody, "free/auto", "hoj/yaml-model", 1), 404)
	if body := request("POST", "/v1/chat/completions", strings.Replace(chatBody, "free/auto", "hoj/saved-model", 1), 200); !strings.Contains(body, "mock HOJ completion") {
		t.Fatal("expected completion from verified saved model")
	}

	form.Set("enabled", "false")
	post(form.Encode(), server.URL, 303)
	modelsAre(withHOJ("saved-model")...)
	stop()
	server, stop = start()
	modelsAre(otherModels...)
	pageContains("저장된 설정 <strong>비활성화", "등록된 모델 없음")
	stop()

	// Reopen a previously valid saved model after its evidence has expired.
	// Disable the other eligible provider's key so auto cannot mask dispatch.
	t.Setenv("GROQ_API_KEY", "")
	cfg, err := catalog.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := catalog.ParseHOJSettings(true, true, catalog.Limits{RPM: 5, RPD: 50, TPM: 15000}, model("saved-model", evidence, now.AddDate(0, 0, -31)))
	if err != nil {
		t.Fatal(err)
	}
	store, err := operator.Open(cfg.Server.DBPath + ".operator.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetHOJ(t.Context(), saved); err != nil {
		store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	server, _ = start()
	modelsAre()
	request("POST", "/v1/chat/completions", strings.Replace(chatBody, "free/auto", "hoj/saved-model", 1), 404)
	request("POST", "/v1/chat/completions", chatBody, 503)
	if calls.Load() != 1 {
		t.Fatalf("got %d upstream calls, want one for the verified saved model", calls.Load())
	}
}
