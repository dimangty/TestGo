package config

import (
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const testSecret = "36faa492da714b4f73f8b8ce01a0cc5ca5ecc84cb3698df4ffbc5ef931003d42"

func cleanEnv(t *testing.T) {
	t.Helper()
	for _, key := range strings.Fields(`APP_ENV GRPC_HOST GRPC_PORT GRPC_REFLECTION HTTP_HOST HTTP_PORT
		POSTGRES_HOST POSTGRES_PORT POSTGRES_DB POSTGRES_USER POSTGRES_PASSWORD POSTGRES_SSLMODE
		REDIS_ADDR REDIS_PASSWORD REDIS_DB REDIS_TLS JWT_SECRET JWT_TTL REFRESH_TOKEN_TTL REFRESH_GRACE_PERIOD`) {
		if _, ok := os.LookupEnv(key); ok {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("JWT_SECRET", testSecret)
}

func TestLoadDefaults(t *testing.T) {
	cleanEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GRPCAddr != "127.0.0.1:50051" || cfg.HTTPAddr != "0.0.0.0:8080" || cfg.GRPCReflection {
		t.Fatal("unexpected listener defaults")
	}
	if cfg.PostgresURL != "postgres://myposts@127.0.0.1:5432/myposts?sslmode=disable&timezone=UTC" {
		t.Fatal("unexpected PostgreSQL default")
	}
	if cfg.RedisAddr != "127.0.0.1:6379" || cfg.RedisDB != 0 || cfg.RedisPassword != "" || cfg.RedisTLS {
		t.Fatal("unexpected Redis defaults")
	}
	if cfg.JWTSecret != testSecret || cfg.JWTTTL != 15*time.Minute || cfg.RefreshTTL != 720*time.Hour || cfg.RefreshGrace != 5*time.Minute {
		t.Fatal("unexpected token defaults")
	}
}

func TestLoadProduction(t *testing.T) {
	cleanEnv(t)
	for key, value := range map[string]string{
		"APP_ENV": "production", "GRPC_HOST": "::1", "GRPC_PORT": "50052", "HTTP_HOST": "127.0.0.1", "HTTP_PORT": "8081",
		"POSTGRES_HOST": "db.example.test", "POSTGRES_PORT": "5433", "POSTGRES_SSLMODE": "verify-full",
		"POSTGRES_DB": "my/posts?#", "POSTGRES_USER": "my@user", "POSTGRES_PASSWORD": "s:/?#@ %",
		"REDIS_ADDR": "cache.example.test:6380", "REDIS_TLS": "true", "REDIS_DB": "7", "REDIS_PASSWORD": " redis secret ",
		"JWT_TTL": "20m", "REFRESH_TOKEN_TTL": "48h", "REFRESH_GRACE_PERIOD": "300s",
	} {
		t.Setenv(key, value)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GRPCAddr != "[::1]:50052" || cfg.HTTPAddr != "127.0.0.1:8081" || cfg.GRPCReflection {
		t.Fatal("unexpected production listener configuration")
	}
	u, err := url.Parse(cfg.PostgresURL)
	if err != nil {
		t.Fatal("invalid PostgreSQL URL")
	}
	password, _ := u.User.Password()
	if u.Host != "db.example.test:5433" || u.User.Username() != "my@user" || password != "s:/?#@ %" ||
		u.EscapedPath() != "/my%2Fposts%3F%23" || u.Query().Get("sslmode") != "verify-full" || u.Query().Get("timezone") != "UTC" {
		t.Fatal("PostgreSQL connection settings did not round-trip")
	}
	if cfg.RedisAddr != "cache.example.test:6380" || !cfg.RedisTLS || cfg.RedisDB != 7 || cfg.RedisPassword != " redis secret " {
		t.Fatal("unexpected production Redis configuration")
	}
	if cfg.JWTTTL != 20*time.Minute || cfg.RefreshTTL != 48*time.Hour || cfg.RefreshGrace != 5*time.Minute {
		t.Fatal("unexpected token lifetimes")
	}
}

func TestLoadRejectsUnsafeSettingsWithoutLeakingValues(t *testing.T) {
	const sensitive = "sensitive-value"
	for _, tt := range []struct {
		name, key, value string
		production       bool
	}{
		{"unknown environment", "APP_ENV", sensitive, false},
		{"gRPC wildcard", "GRPC_HOST", "0.0.0.0", false},
		{"gRPC IPv6 wildcard", "GRPC_HOST", "::", false},
		{"gRPC non-loopback hostname", "GRPC_HOST", sensitive, false},
		{"gRPC zero port", "GRPC_PORT", "0", false},
		{"HTTP invalid port", "HTTP_PORT", sensitive, false},
		{"Postgres URI injection", "POSTGRES_HOST", "db/" + sensitive, false},
		{"Postgres invalid sslmode", "POSTGRES_SSLMODE", sensitive, false},
		{"Redis invalid address", "REDIS_ADDR", "redis://" + sensitive + ":6379", false},
		{"Redis negative DB", "REDIS_DB", "-1", false},
		{"Redis invalid TLS flag", "REDIS_TLS", sensitive, false},
		{"empty JWT secret", "JWT_SECRET", "", false},
		{"short JWT secret", "JWT_SECRET", sensitive, false},
		{"example JWT secret", "JWT_SECRET", "replace-with-output-of-openssl-rand-hex-32", false},
		{"repeated JWT secret", "JWT_SECRET", strings.Repeat("a", 32), false},
		{"repeated Unicode JWT secret", "JWT_SECRET", strings.Repeat("é", 16), false},
		{"JWT zero duration", "JWT_TTL", "0s", false},
		{"JWT below claim precision", "JWT_TTL", "999ms", false},
		{"refresh invalid duration", "REFRESH_TOKEN_TTL", sensitive, false},
		{"refresh wrong grace", "REFRESH_GRACE_PERIOD", "6m", false},
		{"production no Postgres verification", "POSTGRES_SSLMODE", "require", true},
		{"production plaintext Redis", "REDIS_TLS", "false", true},
		{"production reflection", "GRPC_REFLECTION", "true", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cleanEnv(t)
			t.Setenv("POSTGRES_PASSWORD", sensitive)
			t.Setenv("REDIS_PASSWORD", sensitive)
			if tt.production {
				t.Setenv("APP_ENV", "production")
				t.Setenv("POSTGRES_SSLMODE", "verify-full")
				t.Setenv("REDIS_TLS", "true")
			}
			t.Setenv(tt.key, tt.value)
			cfg, err := Load()
			if err == nil || !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("expected validation error for %s", tt.key)
			}
			if strings.Contains(err.Error(), sensitive) || strings.Contains(err.Error(), testSecret) || cfg != (Config{}) {
				t.Fatal("validation leaked configuration")
			}
		})
	}
}

func TestLoadAllowsLocalReflectionAndCanonicalizesLocalhost(t *testing.T) {
	cleanEnv(t)
	t.Setenv("APP_ENV", "local")
	t.Setenv("GRPC_HOST", "localhost")
	t.Setenv("GRPC_REFLECTION", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GRPCAddr != "127.0.0.1:50051" || !cfg.GRPCReflection {
		t.Fatal("expected an explicit loopback address with local reflection")
	}
}
