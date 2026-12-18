package catalog

import (
	"strings"
	"testing"
)

func TestHOJCatalogAttestations(t *testing.T) {
	// Reuse the existing operator-attestation fixture with a synthetic HOJ model.
	text := strings.Split(fixture(t), "- id: openrouter")[0]
	text = strings.ReplaceAll(text, "id: groq", "id: hoj")
	text = strings.ReplaceAll(text, "https://console.groq.com/docs", "https://aiapi.hoj.kr/developers")
	c, err := load(t, text)
	if err != nil || len(c.Candidates("hoj/a")) != 1 || len(c.Candidates("hoj/b")) != 0 {
		t.Fatal(c, err)
	}
	for _, bad := range []string{
		strings.ReplaceAll(text, "no_paid_overflow: true", "no_paid_overflow: false"),
		strings.ReplaceAll(text, "free_verified: true", "free_verified: false"),
		strings.ReplaceAll(text, "https://aiapi.hoj.kr/developers", "https://example.invalid/policy"),
		strings.ReplaceAll(text, "rpm: 2", "rpm: 0"),
		strings.ReplaceAll(text, "verified_at:", "verified_at: 2000-01-01 #"),
	} {
		if _, err := load(t, bad); err == nil {
			t.Fatal("accepted unverified HOJ route")
		}
	}
	t.Setenv("KEY_A", "")
	c, err = load(t, text)
	if err != nil || len(c.Models()) != 0 {
		t.Fatal(c, err)
	}
	c, err = load(t, strings.ReplaceAll(text, "enabled: true", "enabled: false"))
	if err != nil || len(c.Models()) != 0 {
		t.Fatal(c, err)
	}
}
