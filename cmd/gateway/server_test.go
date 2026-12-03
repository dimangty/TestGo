package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

// An accepted HTTP request must be able to finish after shutdown starts.
func TestServeDrainsInFlightHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	httpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer httpListener.Close()
	entered, proceed, draining := make(chan struct{}), make(chan struct{}), make(chan struct{})
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-proceed:
		case <-ctx.Done():
			return
		}
		if r.Context().Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	httpServer.RegisterOnShutdown(func() { close(draining) })
	done := make(chan error, 1)
	go func() {
		done <- serve(runCtx, slog.New(slog.NewTextHandler(io.Discard, nil)), httpServer, httpListener)
	}()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+httpListener.Addr().String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	response := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			response <- err
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			response <- fmt.Errorf("status = %d, want %d", resp.StatusCode, http.StatusNoContent)
			return
		}
		response <- nil
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("HTTP did not start")
	}
	stop()
	select {
	case <-draining:
	case err := <-done:
		t.Fatalf("serve returned before draining the in-flight request: %v", err)
	case <-ctx.Done():
		t.Fatal("HTTP did not start shutting down")
	}
	select {
	case err := <-done:
		t.Fatalf("serve returned before the in-flight request finished: %v", err)
	default:
	}
	close(proceed)
	select {
	case err := <-response:
		if err != nil {
			t.Fatalf("in-flight HTTP request failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("HTTP request hung")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("HTTP server did not shut down")
	}
}
