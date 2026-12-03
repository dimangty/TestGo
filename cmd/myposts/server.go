package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
)

// startupError is constructed only from fixed diagnostic text. Do not pass
// driver/listener errors through to the process logger.
type startupError string

func (e startupError) Error() string { return string(e) }

func serve(ctx context.Context, logger *slog.Logger, grpcServer *grpc.Server, health *health.Server, grpcListener net.Listener, httpServer *http.Server, httpListener net.Listener) error {
	result := make(chan error, 2)
	go func() {
		if err := grpcServer.Serve(grpcListener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			result <- startupError("gRPC listener stopped unexpectedly")
		}
	}()
	go func() {
		if err := httpServer.Serve(httpListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			result <- startupError("HTTP listener stopped unexpectedly")
		}
	}()
	logger.Info("listeners started", "http", httpListener.Addr().String(), "grpc", grpcListener.Addr().String())
	var err error
	select {
	case <-ctx.Done():
	case err = <-result:
	}

	// Do not close the local gRPC server or its connection while HTTP may
	// still be forwarding an accepted request.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	if httpServer.Shutdown(shutdownCtx) != nil {
		_ = httpServer.Close()
	}
	cancel()
	health.Shutdown()
	stopped := make(chan struct{})
	go func() { grpcServer.GracefulStop(); close(stopped) }()
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	select {
	case <-stopped:
	case <-timer.C:
		grpcServer.Stop()
		<-stopped
	}
	return err
}

type refreshCleaner interface {
	DeleteExpiredRefresh(context.Context, int) (int64, error)
}

func cleanExpiredRefresh(ctx context.Context, repo refreshCleaner, logger *slog.Logger) {
	const batchSize = 500
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Bound work on each tick. Rows locked by an RPC are skipped.
			for range 4 {
				batchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				n, err := repo.DeleteExpiredRefresh(batchCtx, batchSize)
				cancel()
				if err != nil {
					if ctx.Err() == nil {
						logger.Warn("refresh_cleanup_failed")
					}
					break
				}
				if n < batchSize {
					break
				}
			}
		}
	}
}
