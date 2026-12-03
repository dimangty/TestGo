// Package config loads and validates the backend's process environment.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Config contains validated settings. It includes credentials and must not be logged.
type Config struct {
	GRPCAddr, HTTPAddr, PostgresURL, RedisAddr, RedisPassword, JWTSecret string
	RedisDB                                                              int
	RedisTLS, GRPCReflection                                             bool
	JWTTTL, RefreshTTL, RefreshGrace                                     time.Duration
}

// Load reads the process environment. Errors describe the setting without quoting its value.
func Load() (Config, error) {
	var production bool
	switch env("APP_ENV", "development") {
	case "production", "prod":
		production = true
	case "development", "dev", "local", "test":
	default:
		return Config{}, errors.New("APP_ENV must be development, local, test, or production")
	}

	// Do not let DNS or /etc/hosts decide where the plaintext listener binds.
	grpcHost := unbracket(env("GRPC_HOST", "127.0.0.1"))
	if grpcHost == "localhost" {
		grpcHost = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(grpcHost)
	if err != nil || ip.Zone() != "" || !ip.Unmap().IsLoopback() {
		return Config{}, errors.New("GRPC_HOST must be a loopback IP or localhost")
	}
	grpcPort, err := port("GRPC_PORT", env("GRPC_PORT", "50051"))
	if err != nil {
		return Config{}, err
	}
	reflection, err := boolean("GRPC_REFLECTION")
	if err != nil {
		return Config{}, err
	}
	if production && reflection {
		return Config{}, errors.New("GRPC_REFLECTION must be false in production")
	}

	httpHost := unbracket(env("HTTP_HOST", "0.0.0.0"))
	if !validHost(httpHost) {
		return Config{}, errors.New("HTTP_HOST must be an IP address or hostname")
	}
	httpPort, err := port("HTTP_PORT", env("HTTP_PORT", "8080"))
	if err != nil {
		return Config{}, err
	}

	postgresURL, err := loadPostgresURL(production)
	if err != nil {
		return Config{}, err
	}

	redisHost, redisPort, err := net.SplitHostPort(env("REDIS_ADDR", "127.0.0.1:6379"))
	if err != nil || !validHost(redisHost) {
		return Config{}, errors.New("REDIS_ADDR must be a host:port address")
	}
	redisPort, err = port("REDIS_ADDR", redisPort)
	if err != nil {
		return Config{}, err
	}
	redisDB, err := strconv.Atoi(env("REDIS_DB", "0"))
	if err != nil || redisDB < 0 {
		return Config{}, errors.New("REDIS_DB must be a non-negative integer")
	}
	redisTLS, err := boolean("REDIS_TLS")
	if err != nil {
		return Config{}, err
	}
	if production && !redisTLS {
		return Config{}, errors.New("REDIS_TLS must be true in production")
	}

	secret := os.Getenv("JWT_SECRET")
	if !validSecret(secret) {
		return Config{}, errors.New("JWT_SECRET must be a non-placeholder secret of at least 32 bytes")
	}
	jwtTTL, err := duration("JWT_TTL", "15m")
	if err != nil {
		return Config{}, err
	}
	if jwtTTL < time.Second {
		return Config{}, errors.New("JWT_TTL must be at least 1s")
	}
	refreshTTL, err := duration("REFRESH_TOKEN_TTL", "720h")
	if err != nil {
		return Config{}, err
	}
	grace, err := time.ParseDuration(env("REFRESH_GRACE_PERIOD", "5m"))
	if err != nil || grace != 5*time.Minute {
		return Config{}, errors.New("REFRESH_GRACE_PERIOD must be 5m")
	}

	return Config{
		GRPCAddr:       net.JoinHostPort(ip.Unmap().String(), grpcPort),
		HTTPAddr:       net.JoinHostPort(httpHost, httpPort),
		PostgresURL:    postgresURL,
		RedisAddr:      net.JoinHostPort(redisHost, redisPort),
		RedisPassword:  os.Getenv("REDIS_PASSWORD"),
		RedisDB:        redisDB,
		RedisTLS:       redisTLS,
		GRPCReflection: reflection,
		JWTSecret:      secret,
		JWTTTL:         jwtTTL,
		RefreshTTL:     refreshTTL,
		RefreshGrace:   grace,
	}, nil
}

func loadPostgresURL(production bool) (string, error) {
	host := unbracket(env("POSTGRES_HOST", "127.0.0.1"))
	if !validHost(host) {
		return "", errors.New("POSTGRES_HOST must be an IP address or hostname")
	}
	p, err := port("POSTGRES_PORT", env("POSTGRES_PORT", "5432"))
	if err != nil {
		return "", err
	}
	sslmode := env("POSTGRES_SSLMODE", "disable")
	switch sslmode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return "", errors.New("POSTGRES_SSLMODE is invalid")
	}
	if production && sslmode != "verify-full" {
		return "", errors.New("POSTGRES_SSLMODE must be verify-full in production")
	}

	db := env("POSTGRES_DB", "myposts")
	if strings.TrimSpace(db) == "" || strings.ContainsRune(db, '\x00') {
		return "", errors.New("POSTGRES_DB must be a non-empty database name")
	}
	username := env("POSTGRES_USER", "myposts")
	if strings.TrimSpace(username) == "" || strings.ContainsRune(username, '\x00') {
		return "", errors.New("POSTGRES_USER must be a non-empty username")
	}
	user := url.User(username)
	if password := os.Getenv("POSTGRES_PASSWORD"); password != "" {
		user = url.UserPassword(username, password)
	}
	u := url.URL{
		Scheme: "postgres", User: user, Host: net.JoinHostPort(host, p),
		Path: "/" + db, RawPath: "/" + url.PathEscape(db),
		RawQuery: url.Values{"sslmode": {sslmode}, "timezone": {"UTC"}}.Encode(),
	}
	return u.String(), nil
}

func env(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}

func unbracket(host string) string {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host[1 : len(host)-1]
	}
	return host
}

func validHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func port(name, value string) (string, error) {
	n, err := strconv.ParseUint(value, 10, 16)
	if err != nil || n == 0 {
		return "", fmt.Errorf("%s must specify a port from 1 to 65535", name)
	}
	return strconv.FormatUint(n, 10), nil
}

func boolean(name string) (bool, error) {
	v, err := strconv.ParseBool(env(name, "false"))
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean", name)
	}
	return v, nil
}

func duration(name, fallback string) (time.Duration, error) {
	v, err := time.ParseDuration(env(name, fallback))
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("%s must be a positive Go duration", name)
	}
	return v, nil
}

func validSecret(secret string) bool {
	if len(secret) < 32 || strings.TrimSpace(secret) != secret || strings.ContainsFunc(secret, unicode.IsControl) {
		return false
	}
	first, _ := utf8.DecodeRuneInString(secret)
	if strings.Trim(secret, string(first)) == "" {
		return false
	}
	normalized := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(secret))
	for _, marker := range []string{"changeme", "replaceme", "replacewith", "placeholder", "yourjwtsecret", "yoursecret", "examplejwtsecret"} {
		if strings.HasPrefix(normalized, marker) {
			return false
		}
	}
	return true
}
