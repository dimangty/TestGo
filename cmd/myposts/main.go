package main

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"myposts/internal/config"
	"myposts/internal/delivery/grpc/handlers"
	"myposts/internal/delivery/grpc/interceptors"
	httpdelivery "myposts/internal/delivery/http"
	"myposts/internal/repository/postgres"
	stopredis "myposts/internal/repository/redis"
	"myposts/internal/service"
	"myposts/pkg/myposts/auth"
	"myposts/pkg/myposts/posts"
	"myposts/tokens"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
		if attr.Key == slog.TimeKey && attr.Value.Kind() == slog.KindTime {
			attr.Value = slog.TimeValue(attr.Value.Time().UTC())
		}
		return attr
	}}))
	cfg, err := config.Load()
	if err != nil {
		logger.Error("invalid configuration", "reason", err.Error())
		os.Exit(1)
	}
	// Driver diagnostics can include endpoint and TLS details. Application
	// logs record only the sanitized dependency failure and request ID.
	redis.SetLogger(discardRedisLog{})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, logger); err != nil {
		logger.Error("backend failed", "reason", err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	pgCfg, err := pgxpool.ParseConfig(cfg.PostgresURL)
	if err != nil {
		return startupError("invalid PostgreSQL connection configuration")
	}
	pgCfg.ConnConfig.ConnectTimeout = 2 * time.Second
	pool, err := pgxpool.NewWithConfig(ctx, pgCfg)
	if err != nil {
		return startupError("initialize PostgreSQL pool")
	}
	defer pool.Close()
	cache := newRedisClient(cfg)
	defer cache.Close()
	stopList := stopredis.NewStopList(cache, time.Now)
	manager := tokens.NewTokenManager([]byte(cfg.JWTSecret), cfg.JWTTTL, time.Now)
	tx := postgres.NewTxManager(pool)
	authRepo := postgres.NewAuthRepository(pool)
	authService, err := service.NewAuthService(authRepo, tx, manager, stopList, service.AuthOptions{
		BcryptCost: 12, RefreshTTL: cfg.RefreshTTL, Grace: cfg.RefreshGrace, Logger: logger,
	})
	if err != nil {
		return startupError("initialize auth service")
	}
	postService := service.NewPostService(postgres.NewPostRepository(pool), tx)

	grpcServer := grpc.NewServer(grpc.MaxRecvMsgSize(512<<10), grpc.MaxHeaderListSize(32<<10), grpc.ChainUnaryInterceptor(
		interceptors.Logging(logger), interceptors.Auth(manager, stopList, logger),
	))
	auth.RegisterAuthServiceServer(grpcServer, handlers.NewAuthHandler(authService))
	posts.RegisterPostsServiceServer(grpcServer, handlers.NewPostHandler(postService))
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(grpcServer, healthServer)
	if cfg.GRPCReflection {
		reflection.Register(grpcServer)
	}

	grpcListener, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		return startupError("bind loopback gRPC listener")
	}
	defer grpcListener.Close()
	httpListener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return startupError("bind HTTP listener")
	}
	defer httpListener.Close()
	conn, err := grpc.NewClient("passthrough:///"+grpcListener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return startupError("initialize loopback gRPC connection")
	}
	defer conn.Close()
	handler, err := httpdelivery.NewGateway(ctx, conn, pool.Ping, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, stopredis.Timeout)
		defer cancel()
		return cache.Ping(ctx).Err()
	})
	if err != nil {
		return startupError("initialize HTTP gateway")
	}
	httpServer := &http.Server{
		Handler: handler, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 11 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10,
	}
	cleanupCtx, cancelCleanup := context.WithCancel(ctx)
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		cleanExpiredRefresh(cleanupCtx, authRepo, logger)
	}()
	defer func() { cancelCleanup(); <-cleanupDone }()
	return serve(ctx, logger, grpcServer, healthServer, grpcListener, httpServer, httpListener)
}

func newRedisClient(cfg config.Config) *redis.Client {
	opts := &redis.Options{
		Addr: cfg.RedisAddr, Password: cfg.RedisPassword, DB: cfg.RedisDB, MaxRetries: -1,
		DialTimeout: stopredis.Timeout, ReadTimeout: stopredis.Timeout, WriteTimeout: stopredis.Timeout,
		PoolTimeout: stopredis.Timeout, ContextTimeoutEnabled: true,
	}
	if cfg.RedisTLS {
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		dialer := &tls.Dialer{
			NetDialer: &net.Dialer{Timeout: stopredis.Timeout, KeepAlive: 5 * time.Minute},
			Config:    opts.TLSConfig,
		}
		opts.Dialer = dialer.DialContext
	}
	return redis.NewClient(opts)
}

type discardRedisLog struct{}

func (discardRedisLog) Printf(context.Context, string, ...interface{}) {}
