package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHOJChat(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "sse"}[stream], func(t *testing.T) {
			c := Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var fields map[string]any
				if r.URL.String() != "https://aiapi.hoj.kr/api/v1/chat/completions" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer mock-hoj-key" || json.NewDecoder(r.Body).Decode(&fields) != nil {
					t.Fatal("wrong HOJ request")
				}
				// Synthetic ID: no production model or free eligibility is assumed.
				if fields["model"] != "fixture-chat" || fields["max_tokens"] != float64(8) {
					t.Fatal(fields)
				}
				if stream {
					if r.Header.Get("Accept") != "text/event-stream" {
						t.Fatal("missing SSE accept")
					}
					return response(200, "text/event-stream", "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"), nil
				}
				return response(200, "application/json", `{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":8}}`), nil
			})}
			fields := map[string]any{"stream": stream}
			Prepare("hoj", fields, 8)
			body, _ := json.Marshal(fields)
			w := httptest.NewRecorder()
			got, err := c.Chat(t.Context(), w, "hoj", "mock-hoj-key", "fixture-chat", body)
			if err != nil || !got.Dispatched || got.Started != stream {
				t.Fatal(got, err)
			}
			if stream && !strings.Contains(w.Body.String(), "[DONE]") || !stream && got.TotalTokens != 8 {
				t.Fatal(got, w.Body.String())
			}
		})
	}
}

func TestHOJErrorsAndCancellation(t *testing.T) {
	for _, status := range []int{401, 403, 404, 429, 503, 307} {
		calls := 0
		c := Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			resp := response(status, "application/json", `{"error":{"message":"private diagnostic"}}`)
			resp.Header.Set("Retry-After", "30")
			resp.Header.Set("Location", "https://example.invalid")
			return resp, nil
		})}
		got, err := c.Chat(t.Context(), nil, "hoj", "mock-key", "fixture", []byte(`{}`))
		var pe *Error
		if !errors.As(err, &pe) || pe.Status != status || pe.RetryAfter != 30*time.Second || calls != 1 || got.Started || got.Body != nil || strings.Contains(err.Error(), "private") {
			t.Fatal(got, err, calls)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	c := Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		cancel()
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	got, err := c.Chat(ctx, nil, "hoj", "mock-key", "fixture", []byte(`{}`))
	if !errors.Is(err, context.Canceled) || !got.Dispatched {
		t.Fatal(got, err)
	}
	got, err = c.Chat(ctx, nil, "hoj", "mock-key", "fixture", []byte(`{}`))
	if !errors.Is(err, context.Canceled) || got.Dispatched {
		t.Fatal(got, err)
	}
}

func TestHOJEvidence(t *testing.T) {
	for _, raw := range []string{"http://aiapi.hoj.kr/developers", "https://aiapi.hoj.kr.evil/developers", "https://user@aiapi.hoj.kr/developers", "https://aiapi.hoj.kr/"} {
		if OfficialEvidence("hoj", raw) {
			t.Fatal(raw)
		}
	}
	if !OfficialEvidence("hoj", "https://aiapi.hoj.kr/developers") {
		t.Fatal("official evidence rejected")
	}
}

func TestHOJStreamError(t *testing.T) {
	for _, prefix := range []string{"", "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"} {
		c := Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			return response(200, "text/event-stream", prefix+"data: {\"error\":{\"message\":\"private diagnostic\"}}\n\n"), nil
		})}
		w := httptest.NewRecorder()
		got, err := c.Chat(t.Context(), w, "hoj", "mock-key", "fixture", []byte(`{"stream":true}`))
		if err == nil || got.Started != (prefix != "") || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "[DONE]") {
			t.Fatal(got, err, w.Body.String())
		}
	}
}
