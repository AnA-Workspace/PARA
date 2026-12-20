package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOllamaOrigin(t *testing.T) {
	for _, origin := range []string{DefaultOllamaOrigin, "http://127.0.0.1:1", "http://[::1]:65535"} {
		t.Run(origin, func(t *testing.T) {
			o, err := NewOllama(origin)
			if err != nil || o.endpoint != origin+"/v1/chat/completions" || o.transport.(*http.Transport).Proxy != nil {
				t.Fatal(o, err)
			}
		})
	}
	for _, origin := range []string{
		"", "127.0.0.1:11434", "http://127.0.0.1", "http://127.0.0.1:0", "http://127.0.0.1:65536",
		"http://127.0.0.1:+11434", "http://127.0.0.1:11434\n", "https://127.0.0.1:11434",
		"http://localhost:11434", "http://localhost.:11434", "http://127.1:11434", "http://2130706433:11434",
		"http://127.0.0.2:11434", "http://[::ffff:127.0.0.1]:11434", "http://[::1%lo]:11434",
		"http://0.0.0.0:11434", "http://[::]:11434", "http://192.168.0.2:11434", "http://[fd00::1]:11434",
		"http://169.254.169.254:80", "http://100.100.100.200:80", "http://[fe80::1]:80",
		"http://example.invalid:11434", "http://203.0.113.1:11434",
		"http://secret@127.0.0.1:11434", "http://127.0.0.1:11434@192.168.0.2:11434",
		"http://127.0.0.1:11434/", "http://127.0.0.1:11434/v1/chat/completions", "http://127.0.0.1:11434/%2e%2e",
		"http://127.0.0.1:11434?", "http://127.0.0.1:11434?other=1", "http://127.0.0.1:11434#", "http://127.0.0.1:11434#secret",
		"http://127.0.0.1:11434\\@example.invalid", "http://%31%32%37.0.0.1:11434",
	} {
		t.Run(origin, func(t *testing.T) {
			o, err := NewOllama(origin)
			if o != nil || err == nil || err.Error() != "provider: invalid_destination" {
				t.Fatal(o, err)
			}
		})
	}
}

func ollamaForTest(t *testing.T, origin string) *Ollama {
	t.Helper()
	o, err := NewOllama(origin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(o.transport.(*http.Transport).CloseIdleConnections)
	return o
}

func TestOllamaChat(t *testing.T) {
	const reply = `{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":8}}`
	const usage = "data: {\"choices\":[],\"usage\":{\"total_tokens\":7}}\n\n"
	o := ollamaForTest(t, DefaultOllamaOrigin)
	o.transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var payload struct {
			Model, Temperature json.RawMessage
			Stream             bool
		}
		if r.Method != http.MethodPost || r.URL.String() != DefaultOllamaOrigin+"/v1/chat/completions" || r.GetBody != nil ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&payload) != nil || string(payload.Model) != `"coder:latest"` || string(payload.Temperature) != `0.2` {
			t.Fatal("unexpected local request")
		}
		if payload.Stream && r.Header.Get("Accept") == "text/event-stream" {
			return response(200, "text/event-stream", chunk+usage+done), nil
		}
		if !payload.Stream && r.Header.Get("Accept") == "application/json" {
			return response(200, "application/json; charset=utf-8", reply), nil
		}
		t.Fatal("unexpected Accept header")
		return nil, nil
	})
	got, err := o.Chat(t.Context(), nil, "coder:latest", []byte(`{"model":"https://example.invalid","temperature":0.2}`))
	if err != nil || !got.Dispatched || got.Started || string(got.Body) != reply || got.TotalTokens != 8 {
		t.Fatal(got, err)
	}
	w := httptest.NewRecorder()
	got, err = o.Chat(t.Context(), w, "coder:latest", []byte(`{"stream":true,"temperature":0.2}`))
	if err != nil || !got.Dispatched || !got.Started || got.Body != nil || got.TotalTokens != 7 || !w.Flushed || w.Body.String() != chunk+usage+done {
		t.Fatal(got, err, w.Body)
	}
}

func TestOllamaRejectBeforeDispatch(t *testing.T) {
	o := ollamaForTest(t, DefaultOllamaOrigin)
	o.transport = roundTrip(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected dispatch")
		return nil, nil
	})
	for _, body := range []string{
		`{"base_url":"http://169.254.169.254"}`, `{"url":"http://192.168.0.2"}`, `{"api_key":"secret"}`,
		`{"authorization":"Bearer secret"}`, `{"Model":"foo"}`, `{"stream":true}`,
		`{}` + strings.Repeat(" ", maxJSON),
		`{"messages":[{"role":"user","content":"` + strings.Repeat("<", maxJSON/2) + `"}]}`,
	} {
		got, err := o.Chat(t.Context(), nil, "m", []byte(body))
		if got.Dispatched || err == nil || err.Error() != "provider: invalid_request" {
			t.Fatal(got, err)
		}
	}
	for _, unconfigured := range []*Ollama{nil, {}} {
		got, err := unconfigured.Chat(t.Context(), nil, "m", []byte(`{}`))
		if got.Dispatched || err == nil || err.Error() != "provider: invalid_destination" {
			t.Fatal(got, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := o.Chat(ctx, nil, "m", []byte(`{}`)); !errors.Is(err, context.Canceled) || got.Dispatched {
		t.Fatal(got, err)
	}
}

func TestOllamaErrorsAndResponseLimits(t *testing.T) {
	for _, tc := range []struct {
		name, kind, contentType, body string
		status                        int
		stream, started               bool
	}{
		{name: "transport", kind: "transport"},
		{name: "http", kind: "http", status: 429, body: "secret"},
		{name: "oversized JSON", kind: "invalid_response", status: 200, contentType: "application/json", body: `{"choices":[{"message":{"content":"ok"}}]}` + strings.Repeat(" ", maxJSON)},
		{name: "wrong content type", kind: "invalid_response", status: 200, contentType: "text/plain"},
		{name: "malformed SSE", kind: "invalid_stream", status: 200, contentType: "text/event-stream", body: chunk + "data: {\"error\":\"secret\"}\n\n", stream: true, started: true},
		{name: "oversized event", kind: "invalid_stream", status: 200, contentType: "text/event-stream", body: "data: " + strings.Repeat("x", maxEvent) + "\n\n", stream: true},
		{name: "oversized stream", kind: "invalid_stream", status: 200, contentType: "text/event-stream", body: chunk + strings.Repeat(":"+strings.Repeat("x", (1<<16)-2)+"\n", maxStream/(1<<16)) + done, stream: true, started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ollamaForTest(t, DefaultOllamaOrigin)
			o.transport = roundTrip(func(*http.Request) (*http.Response, error) {
				if tc.status == 0 {
					return nil, errors.New("secret")
				}
				resp := response(tc.status, tc.contentType, tc.body)
				resp.Header.Set("Retry-After", "10")
				return resp, nil
			})
			body := []byte(`{}`)
			if tc.stream {
				body = []byte(`{"stream":true}`)
			}
			w := httptest.NewRecorder()
			got, err := o.Chat(t.Context(), w, "m", body)
			var classified *Error
			if !errors.As(err, &classified) || classified.Kind != tc.kind || !got.Dispatched || got.Started != tc.started || got.TotalTokens != 0 || got.Body != nil || strings.Contains(err.Error()+w.Body.String(), "secret") {
				t.Fatal(got, err)
			}
			if tc.status == 429 && (classified.Status != 429 || classified.RetryAfter != 10*time.Second) {
				t.Fatal(classified)
			}
			if !tc.started && (w.Flushed || w.Body.Len() != 0) || tc.started && !strings.HasPrefix(w.Body.String(), chunk+"event: error\n") {
				t.Fatal(w.Body)
			}
		})
	}
}

func TestOllamaDirectNoRedirect(t *testing.T) {
	var unexpected atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unexpected.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer other.Close()
	t.Setenv("HTTP_PROXY", other.URL)
	t.Setenv("ALL_PROXY", other.URL)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/chat/completions" || r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "" {
			t.Error("unexpected request to local upstream")
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer upstream.Close()
	o := ollamaForTest(t, upstream.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := o.Chat(ctx, nil, "m", []byte(`{}`))
	var classified *Error
	if !errors.As(err, &classified) || classified.Kind != "http" || classified.Status != http.StatusTemporaryRedirect || !got.Dispatched || got.Started || unexpected.Load() != 0 {
		t.Fatal(got, err, unexpected.Load())
	}
}

type cancelOnFlush struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w cancelOnFlush) Flush() {
	w.ResponseRecorder.Flush()
	w.cancel()
}

func TestOllamaStreamCancellation(t *testing.T) {
	stopped := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk)
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(stopped)
	}))
	defer upstream.Close()
	o := ollamaForTest(t, upstream.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := cancelOnFlush{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	got, err := o.Chat(ctx, w, "m", []byte(`{"stream":true}`))
	if !errors.Is(err, context.Canceled) || !got.Dispatched || !got.Started || w.Body.String() != chunk {
		t.Fatal(got, err, w.Body)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not observe cancellation")
	}
}
