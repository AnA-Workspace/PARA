// Package provider makes one OpenAI-compatible chat attempt per call.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxJSON   = 4 << 20
	maxEvent  = 1 << 20
	maxStream = 32 << 20
)

// Client's zero value uses the default HTTP transport.
type Client struct {
	Transport http.RoundTripper
	// ObserveQuota receives parsed headers before any response body is read.
	ObserveQuota func(QuotaHint)
}

// Result carries the downstream write state and quota information for one attempt.
type Result struct {
	Body        []byte        // Validated non-stream response; caller writes it.
	Started     bool          // Never retry or write a new response if true, even on error.
	Dispatched  bool          // A transport attempt began; delivery to the provider may be unknown.
	TotalTokens int           // Zero means unknown: retain the reservation.
	Latency     time.Duration // Time to a validated response or first SSE frame.
}

// Error never includes upstream diagnostics, request content or credentials.
type Error struct {
	// Kind is invalid_provider, invalid_model, invalid_request, invalid_destination,
	// transport, http, invalid_response, invalid_stream, or downstream.
	Kind       string
	Status     int // Non-200 upstream HTTP status, otherwise zero.
	RetryAfter time.Duration
}

func (e *Error) Error() string { return "provider: " + e.Kind }

func retryAfter(s string) time.Duration {
	if n, err := strconv.ParseUint(s, 10, 32); err == nil {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		return max(0, time.Until(t))
	}
	return 0
}

// Chat takes validated chat JSON and a catalog-approved upstream model.
// The caller controls deadlines via ctx. Only streaming requests write to w.
// Cancellation and deadline expiry return the corresponding context error.
func (c Client) Chat(ctx context.Context, w http.ResponseWriter, name, key, model string, body []byte) (Result, error) {
	var result Result
	if err := ctx.Err(); err != nil {
		return result, err
	}
	a, ok := adapters[name]
	if !ok {
		return result, &Error{Kind: "invalid_provider"}
	}
	if _, ok := ModelBase(name, model); !ok {
		return result, &Error{Kind: "invalid_model"}
	}
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return result, &Error{Kind: "invalid_request"}
	}
	return c.chat(ctx, w, a, key, model, body)
}

func (c Client) chat(ctx context.Context, w http.ResponseWriter, a adapter, key, model string, body []byte) (Result, error) {
	var result Result
	var fields map[string]json.RawMessage
	var stream bool
	if model == "" || !utf8.ValidString(model) || a.maxRequestBytes > 0 && len(body) > a.maxRequestBytes {
		return result, &Error{Kind: "invalid_request"}
	}
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return result, &Error{Kind: "invalid_request"}
	}
	if raw, ok := fields["stream"]; ok && (json.Unmarshal(raw, &stream) != nil || stream && w == nil) {
		return result, &Error{Kind: "invalid_request"}
	}
	for field := range fields {
		if field != "model" && strings.EqualFold(field, "model") {
			return result, &Error{Kind: "invalid_request"}
		}
		if a.requestFields != nil && !slices.Contains(a.requestFields, field) {
			return result, &Error{Kind: "invalid_request"}
		}
	}
	fields["model"], _ = json.Marshal(model)
	payload, err := json.Marshal(fields)
	if err != nil || a.maxRequestBytes > 0 && len(payload) > a.maxRequestBytes {
		return result, &Error{Kind: "invalid_request"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(payload))
	if err != nil {
		return result, &Error{Kind: "invalid_request"}
	}
	// Leave replay decisions to the router, including on a stale connection.
	req.GetBody = nil
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")
	want := "application/json"
	if stream {
		want = "text/event-stream"
	}
	req.Header.Set("Accept", want)
	transport := c.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	// RoundTrip returns the original response even when it advertises a redirect.
	if err := ctx.Err(); err != nil {
		return result, err
	}
	result.Dispatched = true
	start := time.Now()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, &Error{Kind: "transport"}
	}
	defer resp.Body.Close()
	headerLatency := time.Since(start)
	if a.quota != nil && c.ObserveQuota != nil {
		c.ObserveQuota(a.quota(resp.Header.Values))
	}
	// Exclude local quota processing from the latency used to rank providers.
	start = time.Now().Add(-headerLatency)
	if resp.StatusCode != http.StatusOK {
		return result, &Error{Kind: "http", Status: resp.StatusCode, RetryAfter: retryAfter(resp.Header.Get("Retry-After"))}
	}
	typ, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if typ != want {
		return result, &Error{Kind: "invalid_response"}
	}
	tools := fields["tools"] != nil
	if stream {
		err = relay(ctx, w, resp.Body, &result, start, tools)
		if err == nil {
			return result, nil
		}
		result.TotalTokens = 0 // Partial usage cannot settle a failed stream.
		if result.Started && err != errDownstream && ctx.Err() != context.Canceled {
			io.WriteString(w, "event: error\ndata: {\"error\":{\"message\":\"Upstream stream interrupted\",\"type\":\"upstream_error\"}}\n\n")
			http.NewResponseController(w).Flush()
		}
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, err
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxJSON+1))
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil || len(data) > maxJSON || !result.validate(data, false, tools, fields["response_format"] != nil) {
		return result, &Error{Kind: "invalid_response"}
	}
	result.Body = data
	result.Latency = time.Since(start)
	return result, nil
}

func (r *Result) validate(data []byte, stream, tools, jsonMode bool) bool {
	type usage struct {
		Total int `json:"total_tokens"`
	}
	type content struct {
		Content *string
		Calls   []struct {
			Index    *int
			ID, Type string
			Function *struct {
				Name      string
				Arguments *string
			}
		} `json:"tool_calls"`
	}
	var v struct {
		Error   json.RawMessage
		Choices []struct {
			Error   json.RawMessage
			Message *content
			Delta   *content
			Finish  string `json:"finish_reason"`
		}
		Usage *usage
		Groq  struct{ Usage *usage } `json:"x_groq"`
	}
	if !utf8.Valid(data) || json.Unmarshal(data, &v) != nil || hasError(v.Error) || v.Choices == nil {
		return false
	}
	if len(v.Choices) == 0 && (!stream || v.Usage == nil && v.Groq.Usage == nil || !r.Started) {
		return false
	}
	for _, choice := range v.Choices {
		if hasError(choice.Error) || choice.Finish == "error" || choice.Finish == "function_call" || choice.Finish == "tool_calls" && !tools {
			return false
		}
		message := choice.Message
		if stream {
			if choice.Delta == nil && choice.Finish == "" {
				return false
			}
			message = choice.Delta
		} else if message == nil || (message.Content == nil && len(message.Calls) == 0 && choice.Finish != "content_filter") {
			return false
		}
		if message == nil {
			continue
		}
		if len(message.Calls) > 0 && !tools || !stream && choice.Finish == "tool_calls" && len(message.Calls) == 0 {
			return false
		}
		for _, call := range message.Calls {
			if stream {
				if call.Index == nil || *call.Index < 0 || (call.Type != "" && call.Type != "function") {
					return false
				}
			} else if call.ID == "" || call.Type != "function" || call.Function == nil ||
				call.Function.Name == "" || call.Function.Arguments == nil {
				return false
			}
		}
		if jsonMode && choice.Finish == "stop" {
			var payload map[string]json.RawMessage
			if message.Content == nil || json.Unmarshal([]byte(*message.Content), &payload) != nil || payload == nil {
				return false
			}
		}
	}
	for _, u := range []*usage{v.Usage, v.Groq.Usage} {
		if u != nil {
			r.TotalTokens = max(r.TotalTokens, u.Total)
		}
	}
	return true
}

func hasError(raw json.RawMessage) bool { return raw != nil && !bytes.Equal(raw, []byte("null")) }

var errDownstream = &Error{Kind: "downstream"}

func relay(ctx context.Context, w http.ResponseWriter, body io.Reader, result *Result, start time.Time, tools bool) error {
	scanner := bufio.NewScanner(io.LimitReader(body, maxStream))
	scanner.Buffer(nil, maxEvent)
	// A CR ends the line immediately. Ignore a following LF even when it
	// arrives in the next upstream read.
	skipLF := false
	scanner.Split(func(input []byte, _ bool) (int, []byte, error) {
		start := 0
		if skipLF && len(input) > 0 && input[0] == '\n' {
			start = 1
		}
		skipLF = false
		if end := bytes.IndexAny(input[start:], "\r\n"); end >= 0 {
			end += start
			skipLF = input[end] == '\r'
			return end + 1, input[start:end], nil
		}
		return start, nil, nil
	})
	controller := http.NewResponseController(w)
	var data []byte
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Bytes()
		if len(line) > 0 {
			if bytes.HasPrefix(line, []byte("event:")) && string(bytes.TrimSpace(line[6:])) == "error" {
				break
			}
			if bytes.HasPrefix(line, []byte("data:")) {
				if len(data)+len(line) > maxEvent {
					break
				}
				data = append(data, line[5:]...)
				data = append(data, '\n')
			}
			continue
		}
		if len(data) == 0 {
			continue
		}
		chunk := bytes.TrimSpace(data)
		done := bytes.Equal(chunk, []byte("[DONE]"))
		if done && !result.Started || !done && !result.validate(chunk, true, tools, false) {
			break
		}
		// Compact multiline JSON so every output event has a single data line.
		var frame bytes.Buffer
		frame.WriteString("data: ")
		if done {
			frame.WriteString("[DONE]")
		} else {
			json.Compact(&frame, chunk)
		}
		frame.WriteString("\n\n")
		if !result.Started {
			result.Latency = time.Since(start)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			result.Started = true
		}
		if _, err := frame.WriteTo(w); err != nil || controller.Flush() != nil {
			return errDownstream
		}
		if done {
			return nil
		}
		data = data[:0]
	}
	return &Error{Kind: "invalid_stream"}
}
