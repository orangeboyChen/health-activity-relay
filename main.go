package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/orangeboyChen/health-activity-relay/internal/relay"
)

const defaultLimit = 32 * 1024 * 1024

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.Default()
	if err := run(ctx, os.Getenv, logger); err != nil {
		logger.Error("relay stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, env func(string) string, logger *slog.Logger) error {
	addr := env("LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	dataDir := env("DATA_DIR")
	if dataDir == "" {
		dataDir = "data"
	}
	limit := int64(defaultLimit)
	if size := env("MAX_BODY_BYTES"); size != "" {
		var err error
		limit, err = strconv.ParseInt(size, 10, 64)
		if err != nil || limit <= 0 {
			return errors.New("MAX_BODY_BYTES must be a positive integer")
		}
	}
	config := relay.Config{
		DataDir: dataDir, IngestToken: env("INGEST_TOKEN"),
		ReadToken: env("READ_TOKEN"), MaxBodyBytes: limit,
	}
	management, err := relay.ManagementFromEnv(env)
	if err != nil {
		return err
	}
	var handler http.Handler
	if management.DatabaseURL != "" {
		var closeDatabase func()
		handler, closeDatabase, err = relay.NewManaged(ctx, config, management, logger)
		if closeDatabase != nil {
			defer closeDatabase()
		}
	} else {
		handler, err = relay.NewWithWorker(ctx, config, logger)
	}
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	logger.Info("relay is listening", "address", listener.Addr().String())
	return serve(ctx, server, listener)
}

func serve(ctx context.Context, server *http.Server, listener net.Listener) error {
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return err
		}
		err := <-done
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
