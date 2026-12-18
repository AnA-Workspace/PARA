package main

import (
	"context"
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

	"para/internal/catalog"
	"para/internal/gateway"
	"para/internal/quota"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to the PARA catalog")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*configPath, logger); err != nil {
		logger.Error(err.Error())
		os.Exit(1)
	}
}

func run(configPath string, logger *slog.Logger) error {
	cfg, err := catalog.Load(configPath)
	if err != nil {
		return err // The catalog reports sanitized configuration diagnostics.
	}
	adminKey := os.Getenv("PARA_ADMIN_KEY")
	if adminKey != "" && adminKey == cfg.RouterKey {
		return errors.New("PARA_ADMIN_KEY must differ from the router key")
	}
	store, err := quota.Open(cfg.DBPath)
	if err != nil {
		return errors.New("cannot open quota database")
	}
	defer store.Close()

	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return errors.New("cannot listen on configured address")
	}
	server := &http.Server{
		Handler:           routes(gateway.New(cfg, store, logger), store, adminKey),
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
