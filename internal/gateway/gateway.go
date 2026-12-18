// Package gateway serves the free, text-only OpenAI-compatible API.
package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"para/internal/catalog"
	"para/internal/provider"
	"para/internal/quota"
)

const (
	RequestTimeout = 60 * time.Second
	attemptTimeout = 25 * time.Second
	cleanupTimeout = 2 * time.Second
	maxAttempts    = 3
	routeHeader    = "X-Para-Route"
)

type gateway struct {
	config *catalog.Config
	store  *quota.Store
	client provider.Client
	log    *slog.Logger
	key    [sha256.Size]byte
	nextID atomic.Uint64
	mu     sync.RWMutex
	// The catalog has one immutable credential per provider.
	disabled map[string]bool
	// Block dispatch immediately and keep blocking if SQLite cannot write it.
	localCooldown map[string]time.Time
}

// New wires a validated catalog and open quota store to fixed provider endpoints.
func New(config *catalog.Config, store *quota.Store, log *slog.Logger) http.Handler {
	return newHandler(config, store, log, provider.Client{})
}

func newHandler(config *catalog.Config, store *quota.Store, log *slog.Logger, client provider.Client) http.Handler {
	g := &gateway{
		config: config, store: store, client: client, log: log,
		key: sha256.Sum256([]byte(config.RouterKey)), disabled: make(map[string]bool),
		localCooldown: make(map[string]time.Time),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", g.auth(http.MethodGet, g.models))
	mux.HandleFunc("/v1/chat/completions", g.auth(http.MethodPost, g.chat))
	return mux
}

func (g *gateway) auth(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		auth := r.Header.Values("Authorization")
		if len(auth) == 1 {
			scheme, token, ok := strings.Cut(auth[0], " ")
			hash := sha256.Sum256([]byte(token))
			if ok && strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare(hash[:], g.key[:]) == 1 {
				if r.Method != method {
					w.Header().Set("Allow", method)
					writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed.", nil)
					return
				}
				next(w, r)
				return
			}
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "A valid router Bearer key is required.", nil)
	}
}

func (g *gateway) models(w http.ResponseWriter, _ *http.Request) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int    `json:"created"`
		Owner   string `json:"owned_by"`
	}
	data := []model{}
	for _, candidate := range g.config.Candidates(catalog.Auto) {
		if g.isDisabled(candidate.Provider) {
			continue
		}
		if len(data) == 0 {
			data = append(data, model{ID: catalog.Auto, Object: "model", Owner: "para"})
		}
		data = append(data, model{ID: candidate.ID(), Object: "model", Owner: candidate.Provider})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

type routeSummary struct {
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, message string, routes []routeSummary) {
	kind := "invalid_request_error"
	if status >= 500 {
		kind = "server_error"
	} else if status == http.StatusTooManyRequests {
		kind = "rate_limit_error"
	}
	body := map[string]any{"code": code, "type": kind, "message": message}
	if len(routes) != 0 {
		body["routes"] = routes
	}
	w.Header().Del(routeHeader)
	writeJSON(w, status, map[string]any{"error": body})
}

func (g *gateway) chat(w http.ResponseWriter, r *http.Request) {
	req, status := readChat(w, r)
	if status != 0 {
		switch status {
		case http.StatusUnsupportedMediaType:
			writeError(w, status, "invalid_content_type", "Content-Type must be application/json.", nil)
		case http.StatusRequestEntityTooLarge:
			writeError(w, status, "request_too_large", "The request exceeds 1 MiB.", nil)
		default:
			writeError(w, status, "invalid_chat_request", "Invalid or unsupported text chat parameters.", nil)
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), RequestTimeout)
	defer cancel()
	id := g.nextID.Add(1)
	candidates := g.config.Candidates(req.model)
	if req.model != catalog.Auto && len(candidates) == 0 {
		writeError(w, http.StatusNotFound, "model_not_found", "The requested model is unavailable.", nil)
		return
	}

	var summaries []routeSummary
	attempts, limited := 0, 0
	for _, c := range candidates {
		if ctx.Err() != nil {
			break
		}
		if attempts >= maxAttempts {
			if g.blocked(c) != "rate_limited" {
				break
			}
			limited++
			if len(summaries) < 12 {
				summaries = append(summaries, routeSummary{c.ID(), "rate_limited"})
			}
			continue
		}
		var result provider.Result
		var state outcome
		for targetAttempt := 0; targetAttempt < 2; targetAttempt++ {
			result, state = g.attempt(ctx, w, c, req, id)
			if result.Dispatched {
				attempts++
			}
			if state.reason == "" {
				if !result.Started {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(result.Body)
				}
				return
			}
			if result.Started || r.Context().Err() != nil {
				return
			}
			if len(summaries) < 12 {
				summaries = append(summaries, routeSummary{c.ID(), state.reason})
			}
			if state.requestStatus != 0 {
				writeError(w, state.requestStatus, "upstream_rejected_request", "The upstream rejected the text chat request.", summaries)
				return
			}
			if targetAttempt != 0 || !state.retry || attempts >= maxAttempts || !retryWait(ctx) {
				break
			}
		}
		if state.reason == "rate_limited" {
			limited++
		}
	}
	if r.Context().Err() != nil {
		return
	}
	if limited > 0 && limited == len(candidates) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "All candidate routes are rate limited.", summaries)
		return
	}
	writeError(w, http.StatusServiceUnavailable, "no_available_route", "No verified free route is available.", summaries)
}

func retryWait(ctx context.Context) bool {
	timer := time.NewTimer(40*time.Millisecond + rand.N(30*time.Millisecond))
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

type outcome struct {
	reason        string
	requestStatus int
	retry         bool
}

func (g *gateway) isDisabled(p string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.disabled[p]
}

func (g *gateway) blocked(c catalog.Candidate) string {
	if !c.Verified(time.Now()) {
		return "verification_expired"
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.disabled[c.Provider] {
		return "credential_disabled"
	}
	if time.Now().Before(g.localCooldown[c.Group]) {
		return "rate_limited"
	}
	return ""
}

func (g *gateway) attempt(ctx context.Context, w http.ResponseWriter, c catalog.Candidate, req chatRequest, id uint64) (provider.Result, outcome) {
	var result provider.Result
	if reason := g.blocked(c); reason != "" {
		return result, outcome{reason: reason}
	}
	reservation, err := g.store.Reserve(ctx, c.Group, quota.Limits(c.Limits), req.estimate)
	if errors.Is(err, quota.ErrLimited) {
		return result, outcome{reason: "rate_limited"}
	}
	if err != nil {
		g.log.Warn("quota reservation failed", "request_id", id, "route", c.ID())
		return result, outcome{reason: "quota_unavailable"}
	}

	start := time.Now()
	var resultState outcome
	if reason := g.blocked(c); reason != "" {
		resultState.reason = reason
	} else {
		w.Header().Set(routeHeader, c.ID())
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		result, err = g.client.Chat(attemptCtx, w, c.Provider, c.APIKey, c.Model, req.payload(c.Provider))
		cancel()
		resultState = classify(err)
	}

	// Accounting must survive cancellation and precede any further dispatch.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	var upstream *provider.Error
	status := 0
	if errors.As(err, &upstream) {
		status = upstream.Status
		retryAfter := upstream.RetryAfter
		if status == http.StatusTooManyRequests && retryAfter <= 0 {
			retryAfter = 30 * time.Second
		}
		// SQLite stores absolute deadlines as signed Unix nanoseconds.
		until := time.Now().Add(retryAfter)
		if latest := time.Unix(0, math.MaxInt64); until.After(latest) {
			until = latest
		}
		g.mu.Lock()
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			g.disabled[c.Provider] = true
		}
		if retryAfter > 0 {
			if until.After(g.localCooldown[c.Group]) {
				g.localCooldown[c.Group] = until
			}
		}
		g.mu.Unlock()
		if retryAfter > 0 {
			resultState.retry = false
			if g.store.Cooldown(cleanup, c.Group, until) != nil {
				g.log.Warn("quota cooldown persistence failed", "request_id", id, "route", c.ID())
			}
		}
	}
	if result.Dispatched {
		err = reservation.Settle(cleanup, result.TotalTokens)
	} else {
		err = reservation.Cancel(cleanup)
	}
	if err != nil {
		g.log.Warn("quota finalization failed", "request_id", id, "route", c.ID())
	}
	g.log.Info("provider attempt", "request_id", id, "route", c.ID(), "upstream_status", status,
		"reason", resultState.reason, "latency_ms", time.Since(start).Milliseconds(), "tokens", result.TotalTokens)
	return result, resultState
}

func classify(err error) outcome {
	if err == nil {
		return outcome{}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return outcome{reason: "upstream_timeout", retry: true}
	}
	if errors.Is(err, context.Canceled) {
		return outcome{reason: "canceled"}
	}
	var upstream *provider.Error
	if !errors.As(err, &upstream) {
		return outcome{reason: "upstream_unavailable"}
	}
	switch s := upstream.Status; {
	case s == http.StatusUnauthorized || s == http.StatusForbidden:
		return outcome{reason: "credential_rejected"}
	case s == http.StatusTooManyRequests:
		return outcome{reason: "rate_limited"}
	case s == http.StatusRequestTimeout || s >= 500:
		return outcome{reason: "upstream_unavailable", retry: true}
	case s == http.StatusPaymentRequired:
		return outcome{reason: "upstream_unavailable"}
	case s >= 400 && s < 500:
		return outcome{reason: "request_rejected", requestStatus: s}
	}
	switch upstream.Kind {
	case "transport", "invalid_response", "invalid_stream":
		return outcome{reason: upstream.Kind, retry: true}
	case "downstream":
		return outcome{reason: "downstream_closed"}
	default:
		return outcome{reason: "upstream_unavailable"}
	}
}
