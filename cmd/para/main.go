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
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"para/internal/admin"
	"para/internal/catalog"
	"para/internal/codex"
	"para/internal/codexlogin"
	"para/internal/gateway"
	"para/internal/operator"
	"para/internal/quota"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the PARA catalog")
	localAdmin := flag.Bool("local-admin", false, "deprecated: administration is always unauthenticated")
	codexGateway := flag.Bool("codex-gateway", true, "enable ChatGPT sign-in passthrough on an explicitly configured loopback listener")
	codexExecutable := flag.String("codex-executable", os.Getenv("PARA_CODEX_EXECUTABLE"), "absolute path to the official Codex executable for dashboard sign-in")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	stopped, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(stopped, *configPath, serverOptions{localAdmin: *localAdmin, disableCodex: !*codexGateway, codexExecutable: *codexExecutable}, logger); err != nil {
		logger.Error(err.Error())
		os.Exit(1)
	}
}

type serverOptions struct {
	localAdmin      bool
	disableCodex    bool
	codexTransport  http.RoundTripper
	codexExecutable string
}

func run(stopped context.Context, configPath string, opts serverOptions, logger *slog.Logger) error {
	config, err := catalog.Read(configPath)
	if err != nil {
		return err
	}
	public, err := net.Listen("tcp", config.Listen())
	if err != nil {
		return errors.New("cannot listen on configured gateway address")
	}
	defer public.Close()

	var management net.Listener
	if addr := config.AdminListen(); addr != "" {
		management, err = net.Listen("tcp", addr)
		if err != nil {
			return errors.New("cannot listen on configured management address")
		}
		defer management.Close()
		// The dashboard must advertise the inference port, including an assigned port.
		if config.ExplicitLoopback() {
			config.Server.Listen = public.Addr().String()
		}
	}
	handlers, closeStores, err := openHandlers(config, os.Getenv("PARA_ADMIN_KEY"), opts, logger)
	if err != nil {
		return err
	}
	defer closeStores()

	results := make(chan error, 2)
	start := func(name string, listener net.Listener, handler http.Handler) *http.Server {
		server := newServer(handler)
		logger.Info(name+" listening", "address", listener.Addr().String())
		go func() {
			if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
				results <- errors.New(name + " server failed")
				return
			}
			results <- nil
		}()
		return server
	}
	servers := []*http.Server{start("gateway", public, handlers.public)}
	if management != nil {
		servers = append(servers, start("management", management, handlers.management))
	}
	var serveErr error
	remaining := len(servers)
	select {
	case <-stopped.Done():
	case serveErr = <-results:
		remaining--
	}
	ctx, cancel := context.WithTimeout(context.Background(), servers[0].WriteTimeout)
	defer cancel()
	var drained sync.WaitGroup
	for _, server := range servers {
		drained.Go(func() {
			if server.Shutdown(ctx) != nil {
				server.Close()
			}
		})
	}
	drained.Wait()
	for range remaining {
		serveErr = errors.Join(serveErr, <-results)
	}
	return serveErr
}

func newServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      gateway.RequestTimeout + 15*time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
}

func openHandlers(config *catalog.File, adminKey string, opts serverOptions, logger *slog.Logger) (listenerHandlers, func(), error) {
	loopback := config.ExplicitLoopback()
	state, err := operator.Open(config.Server.DBPath + ".operator.db")
	if err != nil {
		return listenerHandlers{}, nil, errors.New("cannot open operator database")
	}
	hoj, err := state.HOJ(context.Background())
	if err != nil {
		state.Close()
		return listenerHandlers{}, nil, errors.New("cannot load saved HOJ settings")
	}
	credentials, err := state.Credentials(context.Background())
	if err != nil {
		state.Close()
		return listenerHandlers{}, nil, errors.New("cannot load provider credentials")
	}
	config = config.WithCredentials(credentials)
	cfg, err := config.Resolve(hoj)
	if err != nil {
		state.Close()
		return listenerHandlers{}, nil, err
	}
	store, err := quota.Open(cfg.DBPath)
	if err != nil {
		state.Close()
		return listenerHandlers{}, nil, errors.New("cannot open quota database")
	}
	api := gateway.NewWithOperator(cfg, store, logger, state)
	var login *codexlogin.Manager
	if opts.codexExecutable != "" {
		login, err = codexlogin.New(context.Background(), codexlogin.ProcessFactory(codexlogin.ProcessConfig{Executable: opts.codexExecutable, StateDir: config.Server.DBPath + ".codex-state"}), 15*time.Second)
		if err != nil {
			state.Close()
			store.Close()
			return listenerHandlers{}, nil, errors.New("cannot initialize configured Codex login runtime")
		}
	}
	var codexAPI http.Handler
	if loopback && !opts.disableCodex {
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
	handlers := routes(api, store, admin.Options{
		Key: adminKey, LocalOnly: opts.localAdmin, Operator: state, DefaultStrategy: cfg.Strategy,
		CredentialProviders: config.CredentialProviders(), EffectiveCredentials: credentials,
		ValidateCredentials: func(values map[string]string) error {
			savedHOJ, err := state.HOJ(context.Background())
			if err != nil {
				return err
			}
			_, err = config.WithCredentials(values).Resolve(savedHOJ)
			return err
		}, Catalog: cfg, ValidateHOJ: config.ValidateHOJ,
		Codex: admin.CodexOptions{Listen: cfg.Listen, ExplicitLoopback: loopback, DisabledByFlag: opts.disableCodex}, CodexLogin: login,
	}, codexAPI, config.AdminListen() != "")
	return handlers, func() {
		if login != nil {
			login.Close()
		}
		state.Close()
		store.Close()
	}, nil
}
