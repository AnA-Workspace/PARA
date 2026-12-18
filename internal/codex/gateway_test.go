package codex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	paraKey     = "mock-para-key"
	chatGPTAuth = "Bearer mock-chatgpt-token"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockGateway(transport transportFunc) http.Handler {
	return New(func(_ context.Context, key string) bool { return key == paraKey }, transport)
}

func authenticate(r *http.Request) {
	r.Header.Set("X-PARA-Key", paraKey)
	r.Header.Set("Authorization", chatGPTAuth)
}

func TestRejectInvalidRequestsBeforeUpstream(t *testing.T) {
	h := mockGateway(func(*http.Request) (*http.Response, error) {
		t.Fatal("rejected request reached the upstream")
		return nil, nil
	})
	for _, tc := range []struct {
		name, header string
		values       []string
		status       int
	}{
		{"missing bearer", "Authorization", nil, 401},
		{"empty bearer", "Authorization", []string{"Bearer "}, 401},
		{"basic auth", "Authorization", []string{"Basic abc"}, 401},
		{"whitespace in token", "Authorization", []string{"Bearer a b"}, 401},
		{"two bearer headers", "Authorization", []string{chatGPTAuth, chatGPTAuth}, 401},
		{"comma joined bearer", "Authorization", []string{chatGPTAuth + ", " + chatGPTAuth}, 401},
		{"shared credential", "Authorization", []string{"Bearer " + paraKey}, 401},
		{"two PARA keys", "X-PARA-Key", []string{paraKey, paraKey}, 401},
		{"two account IDs", "ChatGPT-Account-ID", []string{"acct-1", "acct-2"}, 400},
		{"comma joined IDs", "ChatGPT-Account-ID", []string{"acct-1, acct-2"}, 400},
		{"upgrade", "Upgrade", []string{"websocket"}, 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/codex/models", nil)
			authenticate(r)
			r.Header[http.CanonicalHeaderKey(tc.header)] = tc.values
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d", w.Code, tc.status)
			}
		})
	}
	t.Run("oversized upload", func(t *testing.T) {
		r := httptest.NewRequest("POST", "/codex/responses", strings.NewReader(strings.Repeat("x", maxBody+1)))
		authenticate(r)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 413 {
			t.Fatalf("got %d, want 413", w.Code)
		}
	})
}

func TestResponsesStreamsToolPayload(t *testing.T) {
	const payload = `{"model":"mock-codex","input":[{"type":"function_call_output","call_id":"call_1","output":"sample"}],"stream":true}`
	const first = "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\",\"call_id\":\"call_2\",\"name\":\"mock_tool\"}}\n\n"
	const last = "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	reader, producer := io.Pipe()
	h := mockGateway(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.URL.String() != "https://chatgpt.com/backend-api/codex/responses" || r.Host != "chatgpt.com" {
			t.Error("upstream destination was not the official Responses URL")
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || string(body) != payload {
			t.Error("Responses payload was changed")
		}
		for name, want := range map[string]string{
			"Authorization": chatGPTAuth, "ChatGPT-Account-ID": "acct-mock",
			"Content-Type": "application/json", "Accept": "text/event-stream",
			"X-Codex-Turn-State": "turn-1", "Session-Id": "session-1",
			"X-PARA-Key": "", "Cookie": "", "X-Forwarded-Host": "", "Forwarded": "", "X-Unrelated": "",
		} {
			if r.Header.Get(name) != want {
				t.Errorf("unexpected upstream %s header", name)
			}
		}
		return &http.Response{StatusCode: 202, Body: reader, Header: http.Header{
			"Content-Type": {"text/event-stream; charset=utf-8"}, "X-Codex-Turn-State": {"turn-2"},
			"Set-Cookie": {"unrelated=1"},
		}}, nil
	})
	server := httptest.NewServer(h)
	defer server.Close()
	defer producer.Close()
	defer reader.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/codex/responses?target=https://elsewhere.test/", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	authenticate(req)
	req.Host = "elsewhere.test"
	for name, value := range map[string]string{
		"ChatGPT-Account-ID": "acct-mock", "Content-Type": "application/json", "Accept": "text/event-stream",
		"X-Codex-Turn-State": "turn-1", "Session-Id": "session-1", "Cookie": "private=1",
		"X-Forwarded-Host": "elsewhere.test", "Forwarded": "host=elsewhere.test", "X-Unrelated": "private",
	} {
		req.Header.Set(name, value)
	}
	finish := make(chan struct{})
	go func() {
		defer producer.Close()
		if _, err := io.WriteString(producer, first); err == nil {
			select {
			case <-finish:
				io.WriteString(producer, last)
			case <-ctx.Done():
			}
		}
	}()
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 202 || resp.Header.Get("X-Codex-Turn-State") != "turn-2" || resp.Header.Get("Set-Cookie") != "" {
		t.Fatal("unexpected stream status or headers")
	}
	data := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, data); err != nil || string(data) != first {
		t.Fatalf("first SSE event was changed or buffered: %v", err)
	}
	close(finish)
	data, err = io.ReadAll(resp.Body)
	if err != nil || string(data) != last {
		t.Fatalf("terminal SSE event was changed: %v", err)
	}
}

func TestErrorsAndRedirects(t *testing.T) {
	for _, tc := range []struct {
		name             string
		upstream, status int
		err              error
	}{
		{"quota", 429, 429, nil},
		{"upstream unauthorized", 401, 401, nil},
		{"redirect", 307, 307, nil},
		{"network failure", 0, 502, errors.New(chatGPTAuth)},
		{"deadline", 0, 504, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			h := mockGateway(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != "https://chatgpt.com/backend-api/codex/models?client_version=0.178.0" {
					t.Fatal("unexpected upstream URL")
				}
				if tc.err != nil {
					return nil, tc.err
				}
				return &http.Response{StatusCode: tc.upstream, Body: io.NopCloser(strings.NewReader("upstream body")),
					Header: http.Header{"Retry-After": {"10"}, "Location": {"https://elsewhere.test/"}}}, nil
			})
			r := httptest.NewRequest("GET", "/codex/models?client_version=0.178.0&irrelevant=1", nil)
			authenticate(r)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if calls != 1 || w.Code != tc.status || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), chatGPTAuth) {
				t.Fatal("unexpected error response, credential leak or redirect")
			}
			if tc.err == nil && (w.Body.String() != "upstream body" || w.Header().Get("Retry-After") != "10") {
				t.Fatal("upstream status metadata or body was changed")
			}
		})
	}
}

func TestClientCancellationReachesUpstream(t *testing.T) {
	started := make(chan struct{})
	upstreamDone := make(chan error, 1)
	h := mockGateway(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		upstreamDone <- r.Context().Err()
		return nil, r.Context().Err()
	})
	server := httptest.NewServer(h)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/codex/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	authenticate(r)
	go func() {
		if res, err := server.Client().Do(r); err == nil {
			res.Body.Close()
		}
	}()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("mock upstream never started")
	}
	select {
	case err := <-upstreamDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected upstream error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not observe client cancellation")
	}
}
