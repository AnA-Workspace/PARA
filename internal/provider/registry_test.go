package provider

import (
	"net/http"
	"testing"
	"time"
)

func TestAddOnAdapter(t *testing.T) {
	const id = "fixture"
	const endpoint = "https://api.fixture.invalid/v1/chat/completions"
	register(id, adapter{endpoint: endpoint, evidenceHosts: []string{"docs.fixture.invalid"}})
	t.Cleanup(func() { delete(adapters, id) })
	if !Registered(id) || !OfficialEvidence(id, "https://docs.fixture.invalid/policy") || OfficialEvidence(id, "https://docs.fixture.invalid.evil/policy") {
		t.Fatal("adapter evidence policy not registered")
	}
	fields := map[string]any{}
	Prepare(id, fields, 7)
	if fields["max_tokens"] != 7 {
		t.Fatal(fields)
	}
	c := Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != endpoint {
			t.Fatalf("unexpected destination %s", req.URL)
		}
		return response(200, "application/json", `{"choices":[{"message":{"content":"ok"}}]}`), nil
	})}
	if got, err := c.Chat(t.Context(), nil, id, "mock-key", "m", []byte(`{}`)); !got.Dispatched || err != nil {
		t.Fatalf("add-on dispatch: %+v, %v", got, err)
	}
}

func TestGroqQuotaHeaderUnitsAndAmbiguity(t *testing.T) {
	headers := make(http.Header)
	headers.Set("x-ratelimit-limit-requests", "14400")
	headers.Set("x-ratelimit-remaining-requests", "0")
	headers.Set("x-ratelimit-reset-requests", "2h59m")
	headers.Set("x-ratelimit-limit-tokens", "4")
	headers.Set("x-ratelimit-remaining-tokens", "5")
	hint := groqQuota(headers.Values)
	if hint.DailyRequests.Malformed || *hint.DailyRequests.Limit != 14400 || *hint.DailyRequests.Remaining != 0 || hint.DailyRequests.Reset != 2*time.Hour+59*time.Minute || !hint.MinuteTokens.Malformed {
		t.Fatalf("wrong quota metadata: %+v", hint)
	}
	headers.Add("x-ratelimit-remaining-requests", "1")
	if !groqQuota(headers.Values).DailyRequests.Malformed {
		t.Fatal("duplicate header treated as authoritative")
	}
}
