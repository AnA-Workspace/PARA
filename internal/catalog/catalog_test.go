package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T) string {
	t.Helper()
	return fixtureAt(t, time.Now().UTC())
}

func fixtureAt(t *testing.T, now time.Time) string {
	t.Helper()
	t.Setenv("SERVER_KEY", "secret-server")
	t.Setenv("KEY_A", "secret-A")
	t.Setenv("KEY_B", "secret-B")
	t.Setenv("KEY_C", "secret-C")
	return strings.ReplaceAll(`server: {db_path: test.db, api_key_env: SERVER_KEY}
providers:
- id: groq
  enabled: true
  api_key_env: KEY_A
  no_paid_overflow: true
  group: common
  limits: {rpm: 2, rpd: 50, tpm: 100}
  models:
  - {id: a, data_use: no_train, free_verified: true, evidence: https://console.groq.com/docs, verified_at: DATE}
  - {id: b, data_use: unknown, free_verified: true, evidence: https://console.groq.com/docs, verified_at: DATE}
- id: openrouter
  enabled: true
  api_key_env: KEY_B
  no_paid_overflow: true
  group: common
  limits: {rpm: 2, rpd: 50, tpm: 100}
  models:
  - {id: 'org/c:free', data_use: no_train, free_verified: true, evidence: https://openrouter.ai/docs, verified_at: DATE}
- id: gemini
  enabled: true
  api_key_env: KEY_C
  no_paid_overflow: true
  group: gemini
  limits: {rpm: 3, rpd: 60, tpm: 150}
  models:
  - {id: d, data_use: may_train, free_verified: true, evidence: https://aistudio.google.com/docs/pricing, verified_at: DATE}
`, "DATE", now.Format(time.DateOnly))
}

func load(t *testing.T, text string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestRoutes(t *testing.T) {
	text := fixture(t)
	c, err := load(t, text)
	if err != nil {
		t.Fatal(err)
	}
	const pin = "openrouter/org/c:free"
	if c.Listen != "127.0.0.1:8080" || c.DBPath != "test.db" || c.RouterKey != "secret-server" || !slices.Equal(c.Models(), []string{Auto, "groq/a", pin}) {
		t.Fatal(c.Models())
	}
	if len(c.Candidates("groq/b"))+len(c.Candidates("gemini/d"))+len(c.Candidates("org/c:free")) != 0 {
		t.Fatal("unexpected pin")
	}
	routes := c.Candidates(Auto)
	pinned := c.Candidates(pin)
	if len(routes) != 2 || routes[0].ID() != "groq/a" || routes[0].Group != "common" || routes[0].Limits != (Limits{2, 50, 100}) || len(pinned) != 1 || pinned[0] != routes[1] || pinned[0].APIKey != "secret-B" {
		t.Fatal("wrong routing or credentials")
	}
	routes[1] = Candidate{}
	if got := c.Candidates(pin); len(got) != 1 || got[0] != pinned[0] {
		t.Fatal("changing the returned candidates changed the catalog")
	}
	t.Setenv("KEY_B", "")
	c, err = load(t, strings.ReplaceAll(text, "data_use:", "allow_data_use: true, data_use:"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.Models(), []string{Auto, "groq/a", "groq/b", "gemini/d"}) {
		t.Fatal(c.Models())
	}
}

func TestSavedHOJEvidenceExpiresWithoutPreventingStartup(t *testing.T) {
	t.Setenv("SERVER_KEY", "secret-server")
	t.Setenv("HOJ_API_KEY", "secret-hoj")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`server: {db_path: test.db, api_key_env: SERVER_KEY}`), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := ParseHOJSettings(true, true, Limits{2, 50, 100}, `
- id: expired-model
  free_verified: true
  evidence: https://aiapi.hoj.kr/developers
  verified_at: '2025-01-01'
  data_use: no_train
`)
	if err != nil {
		t.Fatal(err)
	}
	verified, _ := time.Parse(time.DateOnly, "2025-01-01")
	if _, err := file.resolve(&settings, verified, false, true); err != nil {
		t.Fatalf("verification should be accepted before expiry: %v", err)
	}
	expired := verified.AddDate(0, 0, verificationDays)
	if _, err := file.resolve(&settings, expired, false, true); err == nil {
		t.Fatal("expired evidence accepted for a new save")
	}
	cfg, err := file.resolve(&settings, expired, false, false)
	if err != nil {
		t.Fatal(err)
	}
	review := cfg.Revalidate(expired)
	if len(cfg.Models()) != 0 || len(cfg.Candidates(Auto)) != 0 || len(review) != 1 || review[0].Status != "free_verification_required" {
		t.Fatal("expired model must be visible to administrators but not routed")
	}
	for _, id := range []string{Auto, "hoj/expired-model"} {
		count := 0
		for deployment, reason := range cfg.Registry().Evaluate(id, Requirements{}, expired) {
			count++
			if deployment.ID != "hoj/expired-model" || reason != FreeEvidenceExpired {
				t.Fatalf("unexpected decision for %s: %+v %s", id, deployment, reason)
			}
		}
		if count != 1 {
			t.Fatalf("expected one excluded deployment for %s, got %d", id, count)
		}
	}
}

func TestConfigVersion(t *testing.T) {
	text := fixture(t)
	legacy, err := load(t, text)
	if err != nil {
		t.Fatal(err)
	}
	v1, err := load(t, "version: 1\n"+text)
	if err != nil || !reflect.DeepEqual(legacy, v1) {
		t.Fatalf("explicit v1 must behave like an unversioned config, load error: %v", err)
	}
	for _, prefix := range []string{"version: 0\n", "version: 2\n", "version: -1\n", "version: '1'\n", "version: 1.0\n", "version: null\n", "version: secret-unexpected\n", "version: 1\nversion: 1\n"} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(prefix+text), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("Load: expected a sanitized rejection of %q", prefix)
		}
		if _, err := Inspect(path, time.Now()); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("Inspect: expected a sanitized rejection of %q", prefix)
		}
	}
}

func TestRejected(t *testing.T) {
	text := fixture(t)
	now := time.Now().UTC()
	for _, pair := range [][2]string{
		{"SERVER_KEY", "BAD-KEY"}, {"KEY_B", "KEY_A"}, {"KEY_B", "SERVER_KEY"}, {"test.db", ":memory:"},
		{"id: groq", "id: other"}, {"id: gemini", "id: groq"}, {"id: b,", "id: a,"},
		{"no_paid_overflow: true", "no_paid_overflow: false"}, {"no_paid_overflow: true", "no_paid_overflow: on"},
		{"free_verified: true", "free_verified: false"}, {"free_verified: true", "free_verified: 'true'"},
		{"no_train", "maybe"}, {"org/c:free", "org/c"}, {"org/c:free", "org/c:free:free"}, {"org/c:free", "org/c:freeX"},
		{"https://console.groq.com", "http://console.groq.com"}, {"console.groq.com", "console.groq.com.evil"}, {"console.groq.com", "openrouter.ai"},
		{now.Format(time.DateOnly), now.AddDate(0, 0, -30).Format(time.DateOnly)}, {now.Format(time.DateOnly), now.AddDate(0, 0, 1).Format(time.DateOnly)},
		{"rpm: 2", "rpm: 1"}, {"tpm: 150", "tpm: 0"}, {"tpm: 150", "tpm: 150.5"}, {"tpm: 150", "tpm: secret-invalid"},
		{"enabled: true", "enabled: true\n  base_url: https://secret-invalid"}, {"enabled: true", "enabled: true\n  enabled: true"}, {"providers:", "providers: []\n---\nproviders:"},
	} {
		_, err := load(t, strings.Replace(text, pair[0], pair[1], 1))
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("expected safe error for %s", pair[0])
		}
	}
	t.Setenv("SERVER_KEY", "")
	if _, err := load(t, text); err == nil {
		t.Fatal("missing router key accepted")
	}
}

func TestExample(t *testing.T) {
	t.Setenv("PARA_API_KEY", "router")
	t.Setenv("GROQ_API_KEY", "groq")
	t.Setenv("OPENROUTER_API_KEY", "openrouter")
	t.Setenv("GEMINI_API_KEY", "gemini")
	c, err := Load("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Models()) != 0 {
		t.Fatal("example should be disabled")
	}
}

func TestOfflineReviewAndCapabilityExpiry(t *testing.T) {
	text := fixture(t)
	now := time.Now().UTC()
	date := now.Format(time.DateOnly)
	expired := now.AddDate(0, 0, -30).Format(time.DateOnly)
	text = strings.Replace(text, "verified_at: "+date+"}", "verified_at: "+date+", capabilities: {tools: true, evidence: https://groq.com/docs/features, verified_at: "+expired+"}}", 1)
	c, err := load(t, text)
	if err != nil {
		t.Fatal(err)
	}
	routes := c.Candidates("groq/a")
	if len(routes) != 1 || routes[0].Capabilities(now).Tools {
		t.Fatal("expired feature evidence must leave only text")
	}
	if report := c.Revalidate(now); len(report) != 4 || report[0].FeatureEvidence != "renew_expired_evidence" || report[1].Status != "data_consent_required" {
		t.Fatalf("unexpected review: %+v", report)
	}
	text = strings.Replace(text, "verified_at: "+date, "verified_at: "+expired, 1)
	if _, err := load(t, text); err == nil {
		t.Fatal("expired free evidence was accepted")
	}
	path := filepath.Join(t.TempDir(), "audit.yaml")
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SERVER_KEY", "")
	report, err := Inspect(path, now)
	if err != nil || len(report) != 4 || report[0].Status != "free_verification_required" || report[0].FreeEvidence != "renew_expired_evidence" || report[0].FreeExpires.Format(time.DateOnly) != date {
		t.Fatalf("unexpected offline report: %+v, %v", report, err)
	}
	data, err := json.Marshal(report)
	if err != nil || strings.Contains(string(data), "https:") || strings.Contains(string(data), "secret") {
		t.Fatal("review contained unsanitized values")
	}
}

func TestAdminListenConfig(t *testing.T) {
	for _, tc := range []struct {
		name, field, want string
		invalid           bool
	}{
		{name: "omitted"},
		{name: "IPv4", field: "admin_listen: 127.0.0.1:8081", want: "127.0.0.1:8081"},
		{name: "IPv6", field: `admin_listen: "[::1]:8081"`, want: "[::1]:8081"},
		{name: "hostname", field: "admin_listen: localhost:8081", invalid: true},
		{name: "wildcard IPv4", field: "admin_listen: 0.0.0.0:8081", invalid: true},
		{name: "wildcard IPv6", field: `admin_listen: "[::]:8081"`, invalid: true},
		{name: "non-loopback", field: "admin_listen: 192.0.2.1:8081", invalid: true},
		{name: "no port", field: "admin_listen: 127.0.0.1", invalid: true},
		{name: "URL", field: "admin_listen: http://127.0.0.1:8081", invalid: true},
		{name: "empty", field: `admin_listen: ""`, invalid: true},
		{name: "null", field: "admin_listen: null", invalid: true},
		{name: "object", field: "admin_listen: {}", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("version: 1\nserver:\n  db_path: test.db\n  api_key_env: SERVER_KEY\n  "+tc.field+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Read(path)
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "server.admin_listen") {
					t.Fatalf("expected invalid admin_listen; got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.AdminListen() != tc.want || cfg.Listen() != "127.0.0.1:8080" {
				t.Fatalf("unexpected listeners: %q and %q", cfg.Listen(), cfg.AdminListen())
			}
		})
	}
}
