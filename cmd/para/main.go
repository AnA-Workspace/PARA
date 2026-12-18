package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"flag"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"para/internal/admin"
	"para/internal/catalog"
	"para/internal/codex"
	"para/internal/gateway"
	"para/internal/operator"
	"para/internal/quota"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the PARA catalog")
	localAdmin := flag.Bool("local-admin", false, "allow unauthenticated administration on an explicitly configured loopback listener")
	codexGateway := flag.Bool("codex-gateway", true, "enable ChatGPT sign-in passthrough on an explicitly configured loopback listener")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*configPath, serverOptions{localAdmin: *localAdmin, codexGateway: *codexGateway}, logger); err != nil {
		logger.Error(err.Error())
		os.Exit(1)
	}
}

type serverOptions struct {
	localAdmin     bool
	codexGateway   bool
	codexTransport http.RoundTripper
}

func run(configPath string, opts serverOptions, logger *slog.Logger) error {
	cfg, err := catalog.Load(configPath)
	if err != nil {
		return err // The catalog reports sanitized configuration diagnostics.
	}
	if opts.localAdmin && !explicitLoopback(configPath, cfg.Listen) {
		return errors.New("-local-admin requires an explicit loopback IP:port in server.listen")
	}
	opts.codexGateway = opts.codexGateway && explicitLoopback(configPath, cfg.Listen)
	handler, closeStores, err := openHandler(cfg, os.Getenv("PARA_ADMIN_KEY"), opts, logger)
	if err != nil {
		return err
	}
	defer closeStores()

	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return errors.New("cannot listen on configured address")
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      gateway.RequestTimeout + 15*time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	stopped, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-stopped.Done()
		ctx, cancel := context.WithTimeout(context.Background(), server.WriteTimeout)
		defer cancel()
		if server.Shutdown(ctx) != nil {
			server.Close()
		}
	}()
	logger.Info("gateway listening", "address", listener.Addr().String())
	err = server.Serve(listener)
	if !errors.Is(err, http.ErrServerClosed) {
		stop()
		<-drained
		return errors.New("gateway server failed")
	}
	<-drained
	return nil
}

// The catalog fills in a default, so verify that the validated address was
// explicitly set before enabling a loopback-only feature.
func explicitLoopback(configPath, listen string) bool {
	addr, err := netip.ParseAddrPort(listen)
	if err != nil || !addr.Addr().IsLoopback() {
		return false
	}
	f, err := os.Open(configPath)
	if err != nil {
		return false
	}
	defer f.Close()
	var raw struct{ Server struct{ Listen string } }
	return yaml.NewDecoder(f).Decode(&raw) == nil && raw.Server.Listen == listen
}

func openHandler(cfg *catalog.Config, adminKey string, opts serverOptions, logger *slog.Logger) (http.Handler, func(), error) {
	if adminKey != "" && adminKey == cfg.RouterKey {
		return nil, nil, errors.New("PARA_ADMIN_KEY must differ from the router key")
	}
	store, err := quota.Open(cfg.DBPath)
	if err != nil {
		return nil, nil, errors.New("cannot open quota database")
	}
	state, err := operator.Open(cfg.DBPath + ".operator.db")
	if err != nil {
		store.Close()
		return nil, nil, errors.New("cannot open operator database")
	}
	api := gateway.NewWithOperator(cfg, store, logger, state)
	var codexAPI http.Handler
	if opts.codexGateway {
		adminDigest := sha256.Sum256([]byte(adminKey))
		codexAPI = codex.New(func(ctx context.Context, key string) bool {
			digest := sha256.Sum256([]byte(key))
			return subtle.ConstantTimeCompare(digest[:], adminDigest[:]) == 0 && api.ValidClientKey(ctx, key)
		}, opts.codexTransport)
		upstream := codexAPI
		codexAPI = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enabled, err := state.CodexEnabled(r.Context())
			if err != nil || !enabled {
				http.NotFound(w, r)
				return
			}
			upstream.ServeHTTP(w, r)
		})
	}
	handler := routes(api, store, admin.Options{
		Key: adminKey, LocalOnly: opts.localAdmin, Operator: state, DefaultStrategy: cfg.Strategy,
	}, codexAPI)
	return handler, func() { state.Close(); store.Close() }, nil
}
