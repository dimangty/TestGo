package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// An already accepted gateway request must be able to reach gRPC even after
// the shutdown signal arrives. The gRPC listener is the last to stop.
func TestServeDrainsHTTPBeforeGRPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	httpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer httpListener.Close()
	grpcListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer grpcListener.Close()
	grpcServer := grpc.NewServer()
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(grpcServer, healthServer)
	conn, err := grpc.NewClient(grpcListener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	entered, proceed, closing := make(chan struct{}), make(chan struct{}), make(chan struct{})
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-proceed:
		case <-ctx.Done():
			return
		}
		result, err := healthpb.NewHealthClient(conn).Check(r.Context(), &healthpb.HealthCheckRequest{})
		if err != nil || result.GetStatus() != healthpb.HealthCheckResponse_SERVING {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	httpServer.RegisterOnShutdown(func() { close(closing) })
	done := make(chan error, 1)
	go func() {
		done <- serve(runCtx, slog.New(slog.NewTextHandler(io.Discard, nil)), grpcServer, healthServer, grpcListener, httpServer, httpListener)
	}()
	response := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+httpListener.Addr().String(), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			response <- 0
			return
		}
		defer resp.Body.Close()
		response <- resp.StatusCode
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("HTTP did not start")
	}
	stop()
	select {
	case <-closing:
	case <-ctx.Done():
		t.Fatal("HTTP did not start shutting down")
	}
	close(proceed)
	select {
	case status := <-response:
		if status != http.StatusNoContent {
			t.Fatalf("in-flight HTTP status = %d", status)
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
		t.Fatal("servers did not shut down")
	}
}
