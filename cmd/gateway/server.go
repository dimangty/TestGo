package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// startupError is constructed only from fixed diagnostic text. Do not pass
// driver/listener errors through to the process logger.
type startupError string

func (e startupError) Error() string { return string(e) }

func serve(ctx context.Context, logger *slog.Logger, httpServer *http.Server, httpListener net.Listener) error {
	serveDone := make(chan struct{})
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
		case <-serveDone:
		}

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
		}
	}()

	logger.Info("HTTP listener started", "http", httpListener.Addr().String())
	err := httpServer.Serve(httpListener)
	close(serveDone)
	// Serve returns as soon as the listener closes; wait for active requests too.
	<-shutdownDone
	if !errors.Is(err, http.ErrServerClosed) {
		return startupError("HTTP listener stopped unexpectedly")
	}
	return nil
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
			// Bound work on each tick. Rows locked by a request are skipped.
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
