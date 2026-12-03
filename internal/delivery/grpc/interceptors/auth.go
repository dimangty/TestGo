package interceptors

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"myposts/internal/delivery/rpcstatus"
	"myposts/internal/domain"
	"myposts/pkg/myposts/auth"
)

type accessVerifier interface {
	VerifyAccess(string) (domain.Principal, error)
}

func Auth(verifier accessVerifier, stop domain.AccessTokenStopList, logger *slog.Logger) grpc.UnaryServerInterceptor {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		switch info.FullMethod {
		case auth.AuthService_Register_FullMethodName, auth.AuthService_Login_FullMethodName,
			auth.AuthService_Refresh_FullMethodName, healthpb.Health_Check_FullMethodName:
			return handler(ctx, req)
		}

		token, ok := bearerToken(metadata.ValueFromIncomingContext(ctx, "authorization"))
		if !ok {
			return nil, rpcstatus.New(codes.Unauthenticated).Err()
		}
		principal, err := verifier.VerifyAccess(token)
		if errors.Is(err, domain.ErrAccessExpired) {
			return nil, rpcstatus.AccessError(rpcstatus.AccessExpired).Err()
		}
		if err != nil {
			return nil, rpcstatus.New(codes.Unauthenticated).Err()
		}

		stopCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		revoked, err := stop.Contains(stopCtx, principal.AccessTokenID)
		cancel()
		if err != nil {
			logger.WarnContext(ctx, "access stop-list check failed", "event", "stoplist_check_failed",
				"rpc", info.FullMethod, "request_id", domain.RequestID(ctx))
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, rpcstatus.New(status.FromContextError(ctxErr).Code()).Err()
		}
		if err != nil {
			return nil, rpcstatus.New(codes.Unavailable).Err()
		}
		if revoked {
			return nil, rpcstatus.AccessError(rpcstatus.AccessRevoked).Err()
		}
		return handler(domain.WithPrincipal(ctx, principal), req)
	}
}

func bearerToken(values []string) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimLeft(token, " ")
	// RFC 6750 b64token permits trailing padding but no embedded whitespace,
	// delimiters (including commas), or non-ASCII characters.
	base := strings.TrimRight(token, "=")
	if base == "" || strings.ContainsFunc(base, func(c rune) bool {
		return !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~+/", c))
	}) {
		return "", false
	}
	return token, true
}
