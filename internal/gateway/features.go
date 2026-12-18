package gateway

import (
	"bytes"
	"encoding/json"
	"regexp"
)

var functionName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// The router validates the envelope and forwards JSON Schema as data. Only
// the client can execute a tool; this router never evaluates schema references.
func tools(raw json.RawMessage) (map[string]bool, bool) {
	var list []json.RawMessage
	if !value(raw, &list) || len(list) == 0 || len(list) > 128 {
		return nil, false
	}
	names := make(map[string]bool, len(list))
	for _, entry := range list {
		outer, ok := object(entry)
		if !ok || len(outer) != 2 || !isString(outer["type"], "function") {
			return nil, false
		}
		fn, ok := object(outer["function"])
		var name string
		if !ok || !value(fn["name"], &name) || !functionName.MatchString(name) || names[name] {
			return nil, false
		}
		names[name] = true
		for key, field := range fn {
			switch key {
			case "name":
			case "description":
				if !value(field, new(string)) {
					return nil, false
				}
			case "parameters":
				schema, ok := object(field)
				if !ok || !isString(schema["type"], "object") {
					return nil, false
				}
				if properties, exists := schema["properties"]; exists {
					if _, ok := object(properties); !ok {
						return nil, false
					}
				}
			default:
				return nil, false
			}
		}
	}
	return names, true
}

func isString(raw json.RawMessage, want string) bool {
	var text string
	return value(raw, &text) && text == want
}

func toolChoice(raw json.RawMessage, names map[string]bool) bool {
	if len(names) == 0 {
		return false
	}
	if isString(raw, "none") || isString(raw, "auto") || isString(raw, "required") {
		return true
	}
	fields, ok := object(raw)
	fn, valid := object(fields["function"])
	var name string
	return ok && len(fields) == 2 && isString(fields["type"], "function") && valid && len(fn) == 1 && value(fn["name"], &name) && names[name]
}

// toolHistory accepts assistant call messages and the matching subsequent tool results.
func toolHistory(fields map[string]json.RawMessage, pending map[string]bool) bool {
	var id, text string
	if isString(fields["role"], "tool") {
		if len(fields) != 3 || !value(fields["content"], &text) || !value(fields["tool_call_id"], &id) || !pending[id] {
			return false
		}
		delete(pending, id)
		return true
	}
	if !isString(fields["role"], "assistant") || len(pending) != 0 || len(fields) < 2 || len(fields) > 3 ||
		(len(fields) == 3 && !bytes.Equal(fields["content"], []byte("null")) && !value(fields["content"], &text)) {
		return false
	}
	var calls []json.RawMessage
	if !value(fields["tool_calls"], &calls) || len(calls) == 0 || len(calls) > 128 {
		return false
	}
	for _, call := range calls {
		entry, ok := object(call)
		fn, valid := object(entry["function"])
		var name, args string
		if !ok || len(entry) != 3 || !isString(entry["type"], "function") || !value(entry["id"], &id) || id == "" || len(id) > 128 || pending[id] ||
			!valid || len(fn) != 2 || !value(fn["name"], &name) || !functionName.MatchString(name) || !value(fn["arguments"], &args) {
			return false
		}
		pending[id] = true
	}
	return true
}
