package interceptors

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"myposts/internal/domain"
)

// Logging belongs first in the unary chain so that authentication also runs
// under the RPC deadline and receives the request ID.
func Logging(logger *slog.Logger) grpc.UnaryServerInterceptor {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()

		var id string
		if ids := metadata.ValueFromIncomingContext(ctx, "x-request-id"); len(ids) == 1 {
			if _, ok := domain.ParseUUID(ids[0], false); ok {
				id = ids[0]
			}
		}
		if id == "" {
			id = uuid.NewString()
		}
		ctx = domain.WithRequestID(ctx, id)

		resp, err := handler(ctx, req)
		logger.InfoContext(ctx, "rpc completed", "rpc", info.FullMethod, "request_id", id,
			"duration", time.Since(start), "code", status.Code(err).String())
		return resp, err
	}
}
