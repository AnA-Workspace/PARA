// Package codex serves the local ChatGPT sign-in gateway for Codex HTTP requests.
package codex

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	upstream       = "https://chatgpt.com/backend-api/codex"
	maxBody        = 8 << 20
	requestTimeout = 5 * time.Minute
)

var bearer = regexp.MustCompile(`^(?i:Bearer) +([A-Za-z0-9._~+/-]+=*)$`)

// New serves the two first-party Codex endpoints using an independent PARA key check.
func New(validKey func(context.Context, string) bool, transport http.RoundTripper) http.Handler {
	if transport == nil {
		direct := http.DefaultTransport.(*http.Transport).Clone()
		direct.Proxy = nil
		direct.ResponseHeaderTimeout = time.Minute
		transport = direct
	}
	return &gateway{validKey: validKey, transport: transport}
}

type gateway struct {
	validKey  func(context.Context, string) bool
	transport http.RoundTripper
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var method, path string
	switch r.URL.EscapedPath() {
	case "/codex/models":
		method, path = http.MethodGet, "/models"
	case "/codex/responses":
		method, path = http.MethodPost, "/responses"
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != method || r.Header.Get("Upgrade") != "" {
		w.Header().Set("Allow", method)
		http.Error(w, "Only the specified HTTP method is supported.", http.StatusMethodNotAllowed)
		return
	}
	if !g.authorize(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	controller := http.NewResponseController(w)
	// Give Codex streams their own deadline and leave the /v1 server deadline in place.
	_ = controller.SetWriteDeadline(time.Now().Add(requestTimeout + 5*time.Second))
	var body []byte
	if method == http.MethodPost {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			var exceeded *http.MaxBytesError
			if errors.As(err, &exceeded) {
				http.Error(w, "Request body is too large.", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "Cannot read request body.", http.StatusBadRequest)
			}
			return
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, upstream+path, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "Cannot construct upstream request.", http.StatusBadGateway)
		return
	}
	if version := r.URL.Query().Get("client_version"); version != "" && path == "/models" {
		req.URL.RawQuery = url.Values{"client_version": {version}}.Encode()
	}
	copyHeaders(req.Header, r.Header,
		"Authorization", "ChatGPT-Account-ID", "Accept", "Content-Type", "Content-Encoding",
		"If-None-Match", "User-Agent", "Originator", "Version", "OpenAI-Beta",
		"Session-Id", "Session_Id", "Thread-Id", "X-Client-Request-Id", "X-OpenAI-Subagent",
		"X-Codex-Turn-State", "X-Codex-Turn-Metadata", "X-Codex-Installation-Id",
		"X-Codex-Window-Id", "X-Codex-Parent-Thread-Id", "X-Codex-Routing-Hint")
	// RoundTrip issues a single request. The response allowlist also drops Location.
	resp, err := g.transport.RoundTrip(req)
	if errors.Is(err, context.DeadlineExceeded) {
		http.Error(w, "Codex upstream timed out.", http.StatusGatewayTimeout)
		return
	}
	if err != nil {
		http.Error(w, "Codex upstream unavailable.", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusSwitchingProtocols {
		http.Error(w, "Codex upstream attempted a protocol upgrade.", http.StatusBadGateway)
		return
	}
	copyHeaders(w.Header(), resp.Header,
		"Content-Type", "Content-Encoding", "Content-Length", "ETag", "Retry-After",
		"WWW-Authenticate", "X-Request-Id", "OpenAI-Model", "X-Models-ETag",
		"X-Codex-Turn-State", "X-Reasoning-Included",
		"X-Codex-Primary-Used-Percent", "X-Codex-Primary-Window-Minutes", "X-Codex-Primary-Reset-At",
		"X-Codex-Secondary-Used-Percent", "X-Codex-Secondary-Window-Minutes", "X-Codex-Secondary-Reset-At",
		"X-Codex-Credits-Has-Credits", "X-Codex-Credits-Unlimited", "X-Codex-Credits-Balance",
		"X-Codex-Active-Limit", "X-Codex-Limit-Name", "X-Codex-Plan-Type", "X-Codex-Rate-Limit-Reached-Type")
	w.WriteHeader(resp.StatusCode)
	var dst io.Writer = w
	if media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); media == "text/event-stream" {
		if err := controller.Flush(); err != nil {
			return
		}
		dst = streamWriter{w, controller}
	}
	if _, err := io.Copy(dst, resp.Body); err != nil {
		panic(http.ErrAbortHandler) // Signal a truncated response without logging its contents.
	}
}

func (g *gateway) authorize(w http.ResponseWriter, r *http.Request) bool {
	keys := r.Header.Values("X-PARA-Key")
	if len(keys) != 1 || keys[0] == "" || !g.validKey(r.Context(), keys[0]) {
		http.Error(w, "A valid X-PARA-Key is required.", http.StatusUnauthorized)
		return false
	}
	auth := r.Header.Values("Authorization")
	if len(auth) == 1 {
		if match := bearer.FindStringSubmatch(auth[0]); match != nil && match[1] != keys[0] {
			account := r.Header.Values("ChatGPT-Account-ID")
			if len(account) == 0 || (len(account) == 1 && account[0] != "" && !strings.ContainsAny(account[0], ", \t")) {
				return true
			}
			http.Error(w, "Invalid ChatGPT-Account-ID header.", http.StatusBadRequest)
			return false
		}
	}
	w.Header().Set("WWW-Authenticate", "Bearer")
	http.Error(w, "A separate ChatGPT Bearer credential is required.", http.StatusUnauthorized)
	return false
}

func copyHeaders(dst, src http.Header, names ...string) {
	for _, name := range names {
		if values := src.Values(name); len(values) > 0 {
			dst[http.CanonicalHeaderKey(name)] = values
		}
	}
}

type streamWriter struct {
	io.Writer
	controller *http.ResponseController
}

func (s streamWriter) Write(p []byte) (int, error) {
	n, err := s.Writer.Write(p)
	if err == nil {
		err = s.controller.Flush()
	}
	return n, err
}
