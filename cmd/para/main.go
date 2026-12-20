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
	if err := run(*configPath, serverOptions{localAdmin: *localAdmin, disableCodex: !*codexGateway, codexExecutable: *codexExecutable}, logger); err != nil {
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

func run(configPath string, opts serverOptions, logger *slog.Logger) error {
	config, err := catalog.Read(configPath)
	if err != nil {
		return err
	}
	handler, closeStores, err := openHandler(config, os.Getenv("PARA_ADMIN_KEY"), opts, logger)
	if err != nil {
		return err
	}
	defer closeStores()

	listener, err := net.Listen("tcp", config.Listen())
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

func openHandler(config *catalog.File, adminKey string, opts serverOptions, logger *slog.Logger) (http.Handler, func(), error) {
	loopback := config.ExplicitLoopback()
	state, err := operator.Open(config.Server.DBPath + ".operator.db")
	if err != nil {
		return nil, nil, errors.New("cannot open operator database")
	}
	hoj, err := state.HOJ(context.Background())
	if err != nil {
		state.Close()
		return nil, nil, errors.New("cannot load saved HOJ settings")
	}
	credentials, err := state.Credentials(context.Background())
	if err != nil {
		state.Close()
		return nil, nil, errors.New("cannot load provider credentials")
	}
	config = config.WithCredentials(credentials)
	cfg, err := config.Resolve(hoj)
	if err != nil {
		state.Close()
		return nil, nil, err
	}
	store, err := quota.Open(cfg.DBPath)
	if err != nil {
		state.Close()
		return nil, nil, errors.New("cannot open quota database")
	}
	api := gateway.NewWithOperator(cfg, store, logger, state)
	var login *codexlogin.Manager
	if opts.codexExecutable != "" {
		login, err = codexlogin.New(context.Background(), codexlogin.ProcessFactory(codexlogin.ProcessConfig{Executable: opts.codexExecutable, StateDir: config.Server.DBPath + ".codex-state"}), 15*time.Second)
		if err != nil {
			state.Close()
			store.Close()
			return nil, nil, errors.New("cannot initialize configured Codex login runtime")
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
	handler := routes(api, store, admin.Options{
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
	}, codexAPI)
	return handler, func() {
		if login != nil {
			login.Close()
		}
		state.Close()
		store.Close()
	}, nil
}
