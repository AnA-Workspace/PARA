package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func response(status int, typ, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {typ}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestChat(t *testing.T) {
	const reply = `{"choices":[{"message":{"content":"ok"}}],"usage":{"total_tokens":9}}`
	for name, url := range map[string]string{
		"groq":       "https://api.groq.com/openai/v1/chat/completions",
		"openrouter": "https://openrouter.ai/api/v1/chat/completions",
		"gemini":     "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions",
	} {
		c := Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			var data struct {
				Model       string
				Temperature float64
			}
			if r.Method != "POST" || r.URL.String() != url || r.Header.Get("Authorization") != "Bearer secret" || json.NewDecoder(r.Body).Decode(&data) != nil || data.Model != "org/foo:free" || data.Temperature != 0.2 {
				t.Fatal(name, "unexpected request")
			}
			return response(200, "application/json; charset=utf-8", reply), nil
		})}
		got, err := c.Chat(t.Context(), nil, name, "secret", "org/foo:free", []byte(`{"model":"free/auto","temperature":0.2}`))
		if err != nil || !got.Dispatched || got.Started || string(got.Body) != reply || got.TotalTokens != 9 {
			t.Fatal(name, got, err)
		}
	}
}

func TestFailures(t *testing.T) {
	for _, status := range []int{0, 200, 302, 307, 429, 503} {
		calls := 0
		c := Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls > 1 {
				t.Fatal("followed redirect or retried")
			}
			if status == 0 {
				return nil, errors.New("secret")
			}
			resp := response(status, "application/json", "secret")
			resp.Header.Set("Location", "https://example.org")
			if status == 302 {
				resp.Header.Set("Location", "https://%broken.example")
			}
			resp.Header.Set("Retry-After", "45")
			return resp, nil
		})}
		got, err := c.Chat(t.Context(), nil, "groq", "secret", "m", []byte(`{}`))
		var e *Error
		if !errors.As(err, &e) || strings.Contains(err.Error(), "secret") || got.Body != nil || got.Started || calls != 1 {
			t.Fatal(status, err)
		}
		if status > 200 && (e.Status != status || e.RetryAfter != 45*time.Second) {
			t.Fatal(e)
		}
	}
	if d := retryAfter(time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)); d < 55*time.Second || d > time.Minute {
		t.Fatal(d)
	}
}

func TestRejectBeforeDispatch(t *testing.T) {
	c := Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected dispatch"); return nil, nil })}
	for _, name := range []string{"https://example.org", "openrouter"} {
		if _, err := c.Chat(t.Context(), nil, name, "key", "paid", []byte(`{}`)); err == nil {
			t.Fatal(name)
		}
	}
	for _, key := range []string{"", "two words", "line\nbreak", "control\x01"} {
		if _, err := c.Chat(t.Context(), nil, "groq", key, "m", []byte(`{}`)); err == nil {
			t.Fatal("accepted invalid bearer secret")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := c.Chat(ctx, nil, "groq", "key", "m", []byte(`{}`)); !errors.Is(err, context.Canceled) || got.Dispatched {
		t.Fatal(got, err)
	}
}

func TestJSONValidation(t *testing.T) {
	const filtered = `{"choices":[{"message":{"content":null},"finish_reason":"content_filter"}],"usage":{"total_tokens":5},"error":null}`
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{body: filtered, ok: true},
		{body: `{"choices":[{"message":{"content":"ok"},"error":{"message":"secret"}}]}`},
		{body: `{"choices":[{"message":{"content":null}}]}`},
		{body: filtered + " {}"},
		{body: filtered + strings.Repeat(" ", maxJSON)},
	} {
		c := Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return response(200, "application/json", tc.body), nil
		})}
		got, err := c.Chat(t.Context(), nil, "groq", "key", "m", []byte(`{}`))
		if tc.ok {
			if err != nil || got.TotalTokens != 5 || string(got.Body) != tc.body {
				t.Fatal(got, err)
			}
		} else {
			var e *Error
			if !errors.As(err, &e) || e.Kind != "invalid_response" || got.Body != nil || got.TotalTokens != 0 {
				t.Fatal(got, err)
			}
		}
	}
}

func TestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		cancel()
		if r.Context().Err() == nil {
			t.Fatal("missing cancellation")
		}
		return nil, r.Context().Err()
	})}
	if _, err := c.Chat(ctx, nil, "gemini", "key", "m", []byte(`{}`)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

const chunk = "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n"
const done = "data: [DONE]\n\n"

type writer struct {
	*httptest.ResponseRecorder
	flushes int
	fail    bool
}

func (w *writer) Flush() { w.flushes++ }
func (w *writer) Write(b []byte) (int, error) {
	if w.fail {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(b)
}

func stream(t *testing.T, input string, w http.ResponseWriter) (Result, error) {
	c := Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { return response(200, "text/event-stream", input), nil })}
	return c.Chat(t.Context(), w, "groq", "key", "m", []byte(`{"stream":true}`))
}

func TestStream(t *testing.T) {
	const usage = "data: {\"choices\":[],\"usage\":{\"total_tokens\":7}}\n\n"
	w := &writer{ResponseRecorder: httptest.NewRecorder()}
	got, err := stream(t, ": heartbeat\n\n"+strings.ReplaceAll(chunk, "\n", "\r\n")+usage+done, w)
	if err != nil || !got.Started || got.TotalTokens != 7 || w.flushes != 3 || w.Body.String() != chunk+usage+done {
		t.Fatal(got, err, w.Body)
	}
	w = &writer{ResponseRecorder: httptest.NewRecorder()}
	zeroUsage := strings.Replace(usage, "7", "0", 1)
	got, err = stream(t, chunk+zeroUsage+done, w)
	if err != nil || got.TotalTokens != 0 || w.Body.String() != chunk+zeroUsage+done {
		t.Fatal(got, err, w.Body)
	}
	w = &writer{ResponseRecorder: httptest.NewRecorder()}
	const multiline = "data: {\rdata: \"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\r\r"
	const groqUsage = "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"x_groq\":{\"usage\":{\"total_tokens\":8}}}\n\n"
	got, err = stream(t, multiline+groqUsage+done, w)
	if err != nil || !got.Started || got.TotalTokens != 8 || w.Body.String() != chunk+groqUsage+done {
		t.Fatal(got, err, w.Body)
	}
	w = &writer{ResponseRecorder: httptest.NewRecorder(), fail: true}
	if got, err := stream(t, chunk+done, w); err == nil || !got.Started {
		t.Fatal(got, err)
	}
}

func TestStreamFailure(t *testing.T) {
	badStreams := []string{
		"",
		"data: [DONE]\n",
		"data: {\"error\":\"secret\"}\n\n",
		"data: {\"choices\":[{\"delta\":{},\"error\":\"secret\"}]}\n\n",
		"data: " + strings.Repeat("x", maxEvent) + "\n\n",
		"event: error\n" + chunk,
	}
	for _, prefix := range []string{"", chunk} {
		for _, bad := range badStreams {
			w := httptest.NewRecorder()
			got, err := stream(t, prefix+bad, w)
			if err == nil || got.Started != (prefix != "") || strings.Contains(w.Body.String(), "secret") {
				t.Fatal(got, err)
			}
			if prefix == "" && (w.Body.Len() != 0 || w.Flushed) {
				t.Fatal("committed before first chunk")
			}
			if prefix != "" && (!strings.HasPrefix(w.Body.String(), chunk+"event: error\n") || strings.Contains(w.Body.String(), "[DONE]")) {
				t.Fatal(w.Body)
			}
		}
	}
	const usage = "data: {\"choices\":[],\"usage\":{\"total_tokens\":7}}\n\n"
	got, err := stream(t, chunk+usage, httptest.NewRecorder())
	if err == nil || !got.Started || got.TotalTokens != 0 {
		t.Fatal(got, err)
	}
}

func TestHTTPStreamFlushAndCancellation(t *testing.T) {
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chunk)
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host, r.Host = target.Scheme, target.Host, target.Host
		return upstream.Client().Transport.RoundTrip(r)
	})}
	type attempt struct {
		result Result
		err    error
	}
	finished := make(chan attempt, 1)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		result, err := c.Chat(ctx, w, "groq", "key", "m", []byte(`{"stream":true}`))
		finished <- attempt{result, err}
	}))
	defer gateway.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := gateway.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if first, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil || first != strings.SplitAfterN(chunk, "\n", 2)[0] {
		t.Fatal(first, err)
	}
	cancel()
	deadline := time.After(5 * time.Second)
	select {
	case <-upstreamCanceled:
	case <-deadline:
		t.Fatal("upstream continued after the caller disconnected")
	}
	select {
	case got := <-finished:
		if !got.result.Started || !errors.Is(got.err, context.Canceled) {
			t.Fatal(got)
		}
	case <-deadline:
		t.Fatal("gateway continued after the caller disconnected")
	}
}
