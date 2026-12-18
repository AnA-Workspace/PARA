package main

import (
	"context"
	"net/http"
	"strings"

	"para/assets"
	"para/internal/admin"
	"para/internal/gateway"
	"para/internal/quota"
)

func routes(api gateway.Handler, store *quota.Store, opts admin.Options, codexAPI http.Handler) http.Handler {
	opts.LogoSVG = []byte(assets.LogoSVG)
	opts.Source = admin.SnapshotFunc(func(ctx context.Context) (admin.Snapshot, error) {
		return operatorSnapshot(ctx, api.Snapshot(), store)
	})
	operator := admin.New(opts)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if codexAPI != nil && strings.HasPrefix(r.URL.Path, "/codex/") {
			codexAPI.ServeHTTP(w, r)
			return
		}
		if path := r.URL.Path; path == "/admin" || path == "/metrics" || path == "/healthz" || strings.HasPrefix(path, "/admin/") {
			operator.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
}

func operatorSnapshot(ctx context.Context, state gateway.Snapshot, store *quota.Store) (admin.Snapshot, error) {
	data := admin.Snapshot{Counters: &admin.Counters{
		Requests: state.Requests, Succeeded: state.Succeeded, Failed: state.Failed,
	}}
	providers := make(map[string]int)
	groups := make(map[string]int)
	for _, route := range state.Routes {
		ready := route.Status == "ready"
		i, exists := providers[route.Provider]
		if !exists {
			i = len(data.Providers)
			providers[route.Provider] = i
			data.Providers = append(data.Providers, admin.Provider{ID: route.Provider})
		}
		p := &data.Providers[i]
		p.Ready = p.Ready || ready
		switch route.Circuit {
		case "open":
			p.Health = admin.HealthOpen
		case "half_open":
			p.Health = admin.HealthHalfOpen
		case "closed":
			if route.Attempts > 0 {
				p.Health = admin.HealthClosed
			}
		}
		data.Counters.UpstreamAttempts += route.Attempts
		if route.Model != "" {
			data.Models = append(data.Models, admin.Model{
				ID: route.Provider + "/" + route.Model, ProviderID: route.Provider, Ready: ready,
			})
		}
		if route.Group == "" {
			continue
		}
		i, exists = groups[route.Group]
		if !exists {
			view, err := store.Snapshot(ctx, route.Group, quota.Limits{
				RPM: route.Limits.RPM, RPD: route.Limits.RPD, TPM: route.Limits.TPM,
			})
			if err != nil {
				return admin.Snapshot{}, err
			}
			i = len(data.Quotas)
			groups[route.Group] = i
			data.Quotas = append(data.Quotas, admin.Quota{Group: route.Group, Snapshot: view})
		}
		if route.CooldownUntil.After(data.Quotas[i].CooldownUntil) {
			data.Quotas[i].CooldownUntil = route.CooldownUntil
		}
	}
	return data, nil
}
