package provider

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// DefaultOllamaOrigin is Ollama's usual IPv4 loopback origin. It must still be
// explicitly approved by the operator before constructing a connection.
const DefaultOllamaOrigin = "http://127.0.0.1:11434"

// Only the gateway's validated chat fields may reach the Ollama endpoint.
var ollamaChatFields = []string{
	"model", "messages", "stream", "stream_options", "tools", "tool_choice",
	"response_format", "max_tokens", "temperature", "top_p", "n",
}

// Ollama is an operator-approved, unauthenticated local chat connection.
// Its zero value cannot dispatch requests. It is safe for concurrent use.
type Ollama struct {
	endpoint  string
	transport http.RoundTripper
}

// NewOllama accepts only an origin from trusted operator configuration. It must
// be plain HTTP to literal 127.0.0.1 or [::1] with an explicit nonzero port and
// no path, user information, query, or fragment. There is no implicit fallback.
// The operator must ensure that the selected port actually serves local Ollama.
// To keep inference local, approve only local models and disable Ollama's cloud
// features at the server; this transport constrains PARA's own connection.
func NewOllama(origin string) (*Ollama, error) {
	authority, ok := strings.CutPrefix(origin, "http://")
	addr, err := netip.ParseAddrPort(authority)
	local := addr.Addr() == netip.AddrFrom4([4]byte{127, 0, 0, 1}) || addr.Addr() == netip.IPv6Loopback()
	if !ok || err != nil || addr.Port() == 0 || !local {
		return nil, &Error{Kind: "invalid_destination"}
	}
	return &Ollama{
		endpoint: "http://" + addr.String() + "/v1/chat/completions",
		// A private transport with no proxy callback ignores environment proxies.
		// The canonical literal IP requires no DNS lookup.
		transport: &http.Transport{IdleConnTimeout: 90 * time.Second},
	}, nil
}

// Chat sends validated chat JSON for an operator-approved upstream model. The
// caller controls deadlines via ctx. Only streaming requests write to w. Requests
// carry no credentials, and the original and encoded JSON are each capped at 4 MiB.
func (o *Ollama) Chat(ctx context.Context, w http.ResponseWriter, model string, body []byte) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if o == nil || o.transport == nil {
		return Result{}, &Error{Kind: "invalid_destination"}
	}
	a := adapter{endpoint: o.endpoint, maxRequestBytes: maxJSON, requestFields: ollamaChatFields}
	return (Client{Transport: o.transport}).chat(ctx, w, a, "", model, body)
}
