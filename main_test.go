package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

type firstLog chan struct{}

func (log firstLog) Write(data []byte) (int, error) {
	select {
	case log <- struct{}{}:
	default:
	}
	return len(data), nil
}

func TestRun(t *testing.T) {
	env := map[string]string{
		"DATA_DIR": t.TempDir(), "INGEST_TOKEN": "write", "READ_TOKEN": "read",
	}
	get := func(key string) string { return env[key] }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	env["MAX_BODY_BYTES"] = "invalid"
	if err := run(t.Context(), get, logger); err == nil {
		t.Fatal("accepted an invalid body limit")
	}
	env["MAX_BODY_BYTES"] = "8192"
	env["READ_TOKEN"] = "write"
	if err := run(t.Context(), get, logger); err == nil {
		t.Fatal("accepted tokens with overlapping permissions")
	}
	env["READ_TOKEN"] = "read"
	env["LISTEN_ADDR"] = "invalid"
	if err := run(t.Context(), get, logger); err == nil {
		t.Fatal("accepted an invalid listen address")
	}
	env["LISTEN_ADDR"] = "127.0.0.1:0"
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	started := make(firstLog, 1)
	defer cancel()
	go func() { done <- run(ctx, get, slog.New(slog.NewTextHandler(started, nil))) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("server failed to start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("service did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("service did not stop after cancellation")
	}
}

func TestServeHTTPAndShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }),
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, server, listener) }()
	req, err := http.NewRequestWithContext(t.Context(), "GET", "http://"+listener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 204 {
		t.Fatalf("unexpected status: %d", response.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("service did not shut down")
	}
}

func TestRunDoesNotFallBackWithManagedConfiguration(t *testing.T) {
	env := map[string]string{"DATABASE_URL": "postgres://invalid", "INGEST_TOKEN": "write", "READ_TOKEN": "read", "DATA_DIR": t.TempDir()}
	get := func(key string) string { return env[key] }
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	env["MAX_TCX_BYTES"] = "invalid"
	if err := run(t.Context(), get, logger); err == nil {
		t.Fatal("invalid managed environment was accepted")
	}
	delete(env, "MAX_TCX_BYTES")
	if err := run(t.Context(), get, logger); err == nil {
		t.Fatal("incomplete managed storage configuration was accepted")
	}
}
