// Package gateway serves the free OpenAI-compatible chat API.
package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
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
	RequestTimeout  = 60 * time.Second
	attemptTimeout  = 25 * time.Second
	cleanupTimeout  = 2 * time.Second
	operatorTimeout = 2 * time.Second
	maxAttempts     = 3
	routeHeader     = "X-Para-Route"
)

type gateway struct {
	config            *catalog.Config
	store             *quota.Store
	client            provider.Client
	log               *slog.Logger
	key               [sha256.Size]byte
	operator          OperatorState
	nextID            atomic.Uint64
	succeeded, failed atomic.Uint64
	mu                sync.RWMutex
	// The catalog has one immutable credential per provider.
	disabled map[string]bool
	// Block dispatch immediately and keep blocking if SQLite cannot write it.
	localCooldown map[string]time.Time
	cooldownDirty map[string]bool
	circuits      map[string]breaker
	observed      map[string]observations
	mux           *http.ServeMux
	registry      candidateRegistry
	selector      routeSelector
}

// candidateRegistry owns discovery and request eligibility; routeSelector only
// orders already-eligible candidates for dispatch.
type candidateRegistry interface {
	EligibleCandidates(model string, required catalog.Requirements, now time.Time) catalog.Eligibility
}

type routeSelector interface {
	Select([]catalog.Candidate, string)
}

// Handler serves the OpenAI API and exposes a separate local state snapshot.
type Handler interface {
	http.Handler
	Snapshot() Snapshot
	ValidClientKey(context.Context, string) bool
}

// OperatorState supplies managed client authentication and a validated free/auto
// strategy override. An empty strategy or a read error uses the YAML default.
type OperatorState interface {
	Authenticate(ctx context.Context, token string) (bool, error)
	Strategy(ctx context.Context) (string, error)
}

// New wires a validated catalog and open quota store to fixed provider endpoints.
func New(config *catalog.Config, store *quota.Store, log *slog.Logger) Handler {
	return NewWithOperator(config, store, log, nil)
}

// NewWithOperator enables managed client keys and runtime free/auto strategy overrides.
func NewWithOperator(config *catalog.Config, store *quota.Store, log *slog.Logger, state OperatorState) Handler {
	return newHandler(config, store, log, provider.Client{}, state)
}

func newHandler(config *catalog.Config, store *quota.Store, log *slog.Logger, client provider.Client, state OperatorState) Handler {
	g := &gateway{
		config: config, store: store, client: client, log: log, operator: state,
		key: sha256.Sum256([]byte(config.RouterKey)), disabled: make(map[string]bool),
		localCooldown: make(map[string]time.Time),
		cooldownDirty: make(map[string]bool),
		circuits:      make(map[string]breaker), observed: make(map[string]observations), mux: http.NewServeMux(),
	}
	g.registry = config
	g.selector = g
	g.mux.HandleFunc("/v1/models", g.auth(http.MethodGet, g.models))
	g.mux.HandleFunc("/v1/chat/completions", g.auth(http.MethodPost, g.chat))
	g.mux.HandleFunc("/admin/routes/preview", g.auth(http.MethodPost, g.preview))
	return g
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.mux.ServeHTTP(w, r) }

func (g *gateway) auth(method string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		auth := r.Header.Values("Authorization")
		if len(auth) == 1 {
			scheme, token, ok := strings.Cut(auth[0], " ")
			if ok && strings.EqualFold(scheme, "Bearer") && g.ValidClientKey(r.Context(), token) {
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

// ValidClientKey checks the legacy router key and active managed keys.
func (g *gateway) ValidClientKey(ctx context.Context, token string) bool {
	hash := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(hash[:], g.key[:]) == 1 {
		return true
	}
	if g.operator == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, operatorTimeout)
	defer cancel()
	valid, err := g.operator.Authenticate(ctx, token)
	return err == nil && valid
}

func (g *gateway) models(w http.ResponseWriter, _ *http.Request) {
	type model struct {
		ID           string               `json:"id"`
		Object       string               `json:"object"`
		Created      int                  `json:"created"`
		Owner        string               `json:"owned_by"`
		Capabilities catalog.Capabilities `json:"para_capabilities"`
	}
	data := []model{}
	now := time.Now()
	candidates := g.config.EligibleCandidates(catalog.Auto, catalog.Requirements{}, now).Candidates
	mergeFeatures := func(dst *catalog.Capabilities, features catalog.Capabilities) {
		dst.Tools = dst.Tools || features.Tools
		dst.ToolsStream = dst.ToolsStream || features.ToolsStream
		dst.JSONMode = dst.JSONMode || features.JSONMode
		dst.JSONModeStream = dst.JSONModeStream || features.JSONModeStream
	}
	for _, candidate := range candidates {
		if g.isDisabled(candidate.Provider) {
			continue
		}
		if len(data) == 0 {
			data = append(data, model{ID: catalog.Auto, Object: "model", Owner: "para"})
		}
		features := candidate.Capabilities(now)
		data = append(data, model{ID: candidate.ID(), Object: "model", Owner: candidate.Provider, Capabilities: features})
		mergeFeatures(&data[0].Capabilities, features)
	}
	for id := range g.config.Aliases() {
		alias := model{ID: id, Object: "model", Owner: "para"}
		available := false
		for _, candidate := range g.config.EligibleCandidates(id, catalog.Requirements{}, now).Candidates {
			if !g.isDisabled(candidate.Provider) {
				available = true
				mergeFeatures(&alias.Capabilities, candidate.Capabilities(now))
			}
		}
		if available {
			data = append(data, alias)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

type routeSummary struct {
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// preview is a read-only projection of the same catalog eligibility and ordering
// used by chat. It deliberately does not inspect/reserve quota or dispatch.
func (g *gateway) preview(w http.ResponseWriter, r *http.Request) {
	req, status := readChat(w, r)
	if status != 0 {
		writeError(w, status, "invalid_preview_request", "Invalid preview request.", nil)
		return
	}
	now := time.Now()
	strategy, alias := g.config.AliasStrategy(req.model)
	result := g.registry.EligibleCandidates(req.model, req.requirements(), now)
	if req.model != catalog.Auto && !alias && !result.Available {
		writeError(w, http.StatusNotFound, "model_not_found", "The requested model is unavailable.", nil)
		return
	}
	candidates := append([]catalog.Candidate(nil), result.Candidates...)
	selectedStrategy := "ordered"
	if req.model == catalog.Auto {
		selectedStrategy = g.strategy(r.Context())
	} else if alias {
		selectedStrategy = strategy
	}
	g.selector.Select(candidates, selectedStrategy)
	type item struct {
		Model  string `json:"model"`
		Reason string `json:"reason"`
	}
	items := make([]item, 0, len(candidates))
	for _, c := range candidates {
		reason := g.blocked(c)
		if reason == "" {
			reason = "eligible"
		}
		items = append(items, item{Model: c.ID(), Reason: reason})
	}
	writeJSON(w, http.StatusOK, map[string]any{"model": req.model, "snapshot_at": now.UTC(), "revision": "yaml-v1", "strategy": selectedStrategy, "candidates": items})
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
	id := g.nextID.Add(1)
	success := false
	defer func() {
		if success {
			g.succeeded.Add(1)
		} else {
			g.failed.Add(1)
		}
	}()
	req, status := readChat(w, r)
	if status != 0 {
		switch status {
		case http.StatusUnsupportedMediaType:
			writeError(w, status, "invalid_content_type", "Content-Type must be application/json.", nil)
		case http.StatusRequestEntityTooLarge:
			writeError(w, status, "request_too_large", "The request exceeds 1 MiB.", nil)
		default:
			writeError(w, status, "invalid_chat_request", "Invalid or unsupported chat parameters.", nil)
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), RequestTimeout)
	defer cancel()
	strategy, alias := g.config.AliasStrategy(req.model)
	result := g.registry.EligibleCandidates(req.model, req.requirements(), time.Now())
	candidates := result.Candidates
	if req.model != catalog.Auto && !alias && !result.Available {
		writeError(w, http.StatusNotFound, "model_not_found", "The requested model is unavailable.", nil)
		return
	}
	if len(candidates) == 0 && (result.Available || !alias && (req.tools || req.jsonMode)) {
		message := "요청한 기능과 스트리밍 모드를 지원하는 검증된 경로가 없습니다."
		if !req.tools && !req.jsonMode {
			message = "요청한 컨텍스트 크기를 지원하는 검증된 경로가 없습니다."
		}
		writeError(w, http.StatusBadRequest, "unsupported_capability", message, nil)
		return
	}
	if req.model == catalog.Auto {
		g.selector.Select(candidates, g.strategy(ctx))
	} else if alias {
		g.selector.Select(candidates, strategy)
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
				success = true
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
				writeError(w, state.requestStatus, "upstream_rejected_request", "The upstream rejected the chat request.", summaries)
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
	if g.cooldownDirty[c.Group] || time.Now().Before(g.localCooldown[c.Group]) {
		return "rate_limited"
	}
	b := g.circuits[c.Provider]
	if b.probe || time.Now().Before(b.until) {
		return "circuit_open"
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
	var t ticket
	acquired := false
	if reason := g.blocked(c); reason != "" {
		resultState.reason = reason
	} else if !c.Capabilities(start).Supports(req.requiredCapabilities()) {
		resultState.reason = "capability_expired"
	} else if t, resultState.reason = g.acquire(c, start); resultState.reason == "" {
		acquired = true
		w.Header().Set(routeHeader, c.ID())
		attemptCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		client := g.client
		client.ObserveQuota = func(hint provider.QuotaHint) {
			if delay := quotaDelay(c.Limits, hint); delay > 0 {
				cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
				defer done()
				g.cooldown(cleanup, c, id, delay)
			}
		}
		result, err = client.Chat(attemptCtx, w, c.Provider, c.APIKey, c.Model, req.payload(c.Provider))
		cancel()
		resultState = classify(err)
	}

	// Accounting must survive cancellation and precede any further dispatch.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	var upstream *provider.Error
	status := 0
	retryAfter := time.Duration(0)
	if errors.As(err, &upstream) {
		status = upstream.Status
		retryAfter = upstream.RetryAfter
		if status == http.StatusTooManyRequests && retryAfter <= 0 {
			retryAfter = 30 * time.Second
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			g.mu.Lock()
			g.disabled[c.Provider] = true
			g.mu.Unlock()
		}
	}
	if retryAfter > 0 {
		resultState.retry = false
		g.cooldown(cleanup, c, id, retryAfter)
	}
	if acquired {
		g.finish(c, t, result, resultState)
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
