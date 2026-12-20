package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"para/internal/catalog"
	"para/internal/provider"
)

const (
	maxBody       = 1 << 20
	defaultOutput = 512
	maxOutput     = 4096
)

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	model                   string
	fields                  map[string]any
	output                  int
	estimate                int
	formatBytes             int
	tools, jsonMode, stream bool
}

func readChat(w http.ResponseWriter, r *http.Request) (chatRequest, int) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return chatRequest{}, http.StatusUnsupportedMediaType
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return chatRequest{}, http.StatusRequestEntityTooLarge
	}
	if err != nil || !utf8.Valid(raw) {
		return chatRequest{}, http.StatusBadRequest
	}
	req, ok := parseChat(raw)
	if !ok {
		return chatRequest{}, http.StatusBadRequest
	}
	return req, 0
}

func parseChat(raw []byte) (chatRequest, bool) {
	var req chatRequest
	fields, ok := object(raw)
	if !ok || !value(fields["model"], &req.model) || req.model == "" {
		return req, false
	}
	var inputs []json.RawMessage
	if !value(fields["messages"], &inputs) || len(inputs) == 0 {
		return req, false
	}
	messages := make([]any, 0, len(inputs))
	pending := make(map[string]bool)
	req.estimate = 32
	for _, input := range inputs {
		m, ok := parseMessage(input)
		if !ok {
			fields, valid := object(input)
			if !valid || !toolHistory(fields, pending) {
				return req, false
			}
			req.tools = true
			req.estimate += len(input) + 16
			messages = append(messages, input)
			continue
		}
		if len(pending) != 0 {
			return req, false
		}
		messages = append(messages, m)
		// One token per UTF-8 byte plus overhead for provider chat templates.
		req.estimate += len(m.Content) + 16
	}
	if len(pending) != 0 {
		return req, false
	}
	req.fields = map[string]any{"messages": messages}
	var stream bool
	if raw, ok := fields["stream"]; ok {
		if !value(raw, &stream) {
			return req, false
		}
		req.fields["stream"] = stream
	}
	req.stream = stream
	var names map[string]bool
	if raw, exists := fields["tools"]; exists {
		var valid bool
		names, valid = tools(raw)
		if !valid {
			return req, false
		}
	}
	for field, raw := range fields {
		switch field {
		case "model", "messages", "stream":
		case "tools":
			req.tools = true
			req.estimate += len(raw)
			req.fields[field] = raw
		case "tool_choice":
			if !toolChoice(raw, names) {
				return req, false
			}
			req.estimate += len(raw)
			req.fields[field] = raw
		case "response_format":
			format, ok := object(raw)
			if !ok || len(format) != 1 || !isString(format["type"], "json_object") {
				return req, false
			}
			req.jsonMode = true
			req.formatBytes = len(raw)
			req.fields[field] = raw
		case "stream_options":
			options, ok := object(raw)
			var usage bool
			if !stream || !ok || len(options) != 1 || !value(options["include_usage"], &usage) {
				return req, false
			}
			if usage {
				req.fields[field] = map[string]bool{"include_usage": true}
			}
		case "max_tokens", "max_completion_tokens":
			if req.output != 0 || !value(raw, &req.output) || req.output < 1 || req.output > maxOutput {
				return req, false
			}
		case "temperature", "top_p":
			var number float64
			upper := 1.0
			if field == "temperature" {
				upper = 2
			}
			if !value(raw, &number) || number < 0 || number > upper {
				return req, false
			}
			req.fields[field] = number
		case "n":
			var n int
			if !value(raw, &n) || n != 1 {
				return req, false
			}
		default:
			return req, false
		}
	}
	// Each feature is separately attested, so do not assume the combination is supported.
	if req.tools && req.jsonMode {
		return req, false
	}
	if req.output == 0 {
		req.output = defaultOutput
	}
	req.estimate += req.output
	return req, true
}

func parseMessage(raw json.RawMessage) (message, bool) {
	var m message
	fields, ok := object(raw)
	if !ok || len(fields) != 2 || !value(fields["role"], &m.Role) {
		return m, false
	}
	switch m.Role {
	case "system", "user", "assistant":
	default:
		return m, false
	}
	if value(fields["content"], &m.Content) {
		return m, true
	}
	var parts []json.RawMessage
	if !value(fields["content"], &parts) || len(parts) == 0 {
		return m, false
	}
	var content strings.Builder
	for _, part := range parts {
		fields, ok := object(part)
		var kind, text string
		if !ok || len(fields) != 2 || !value(fields["type"], &kind) || kind != "text" || !value(fields["text"], &text) {
			return m, false
		}
		content.WriteString(text)
	}
	m.Content = content.String()
	return m, true
}

func value(raw json.RawMessage, dst any) bool {
	return !bytes.Equal(raw, []byte("null")) && json.Unmarshal(raw, dst) == nil
}

// object keeps field matching exact and rejects duplicates before decoding values.
func object(raw []byte) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] != nil {
			return nil, false
		}
		var field json.RawMessage
		if dec.Decode(&field) != nil {
			return nil, false
		}
		fields[key] = field
	}
	if _, err := dec.Token(); err != nil {
		return nil, false
	}
	_, err := dec.Token()
	return fields, err == io.EOF
}

func (r chatRequest) requiredCapabilities() catalog.Capabilities {
	return catalog.Capabilities{
		Tools: r.tools, ToolsStream: r.tools && r.stream,
		JSONMode: r.jsonMode, JSONModeStream: r.jsonMode && r.stream,
	}
}

func (r chatRequest) requirements() catalog.Requirements {
	return catalog.Requirements{
		Capabilities: r.requiredCapabilities(),
		// Keep quota accounting unchanged. Include the response-format envelope
		// in the context estimate as well as input, template overhead and output.
		ContextTokens: r.estimate + r.formatBytes,
	}
}

func (r chatRequest) payload(id string) []byte {
	fields := maps.Clone(r.fields)
	provider.Prepare(id, fields, r.output)
	// Values are strings, booleans, bounded numbers, or containers of these types.
	body, _ := json.Marshal(fields)
	return body
}
