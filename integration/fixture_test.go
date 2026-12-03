//go:build integration

package integration_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

const cleanupTimeout = 5 * time.Second

type fixture struct {
	ctx    context.Context
	pool   *pgxpool.Pool
	redis  *redis.Client
	schema string
}

// Each test owns its schema. An outer rollback would hide commits and prevent
// exercising the application's real transaction and locking behavior.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	pgURL, redisAddr := os.Getenv("TEST_POSTGRES_URL"), os.Getenv("TEST_REDIS_ADDR")
	if pgURL == "" || redisAddr == "" {
		t.Skip("set TEST_POSTGRES_URL and TEST_REDIS_ADDR to run real integration tests")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)

	rdb := redis.NewClient(&redis.Options{
		Addr: redisAddr, Password: os.Getenv("TEST_REDIS_PASSWORD"),
		ContextTimeoutEnabled: true, DialTimeout: 2 * time.Second,
		ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second, MaxRetries: -1,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	requireOK(t, "ping TEST_REDIS_ADDR", rdb.Ping(ctx).Err())

	f := &fixture{ctx: ctx, redis: rdb, schema: "myposts_it_" + strings.ReplaceAll(uuid.NewString(), "-", "")}
	quoted := pgx.Identifier{f.schema}.Sanitize()
	config, err := pgxpool.ParseConfig(pgURL)
	if err != nil {
		t.Fatal("invalid TEST_POSTGRES_URL")
	}
	config.MaxConns = 6
	config.MinConns = 0
	config.ConnConfig.ConnectTimeout = 3 * time.Second
	config.ConnConfig.RuntimeParams["search_path"] = quoted // no fallback to public
	config.ConnConfig.RuntimeParams["timezone"] = "UTC"
	config.ConnConfig.RuntimeParams["statement_timeout"] = "4000"
	config.ConnConfig.RuntimeParams["lock_timeout"] = "3000"
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		// Enforce the private path even if the URL passed -c search_path in options.
		_, err := conn.Exec(ctx, "SET search_path TO "+quoted)
		return err
	}
	f.pool, err = pgxpool.NewWithConfig(ctx, config)
	requireOK(t, "open PostgreSQL pool", err)
	t.Cleanup(f.pool.Close)
	up, down := migrationFile(t, "up"), migrationFile(t, "down")
	migrated := false
	// Register before CREATE to handle an ambiguous create/commit failure as well.
	t.Cleanup(func() {
		if migrated {
			ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			defer cancel()
			if err := applyMigration(ctx, f.pool, down); err != nil {
				t.Errorf("down migration for %s: %v", f.schema, err)
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		if _, err := f.pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop private schema %s: %v", f.schema, err)
		}
	})
	_, err = f.pool.Exec(ctx, "CREATE SCHEMA "+quoted)
	requireOK(t, "create private schema", err)
	requireOK(t, "apply up migration", applyMigration(ctx, f.pool, up))
	migrated = true
	return f
}

func migrationFile(t *testing.T, direction string) string {
	t.Helper()
	path := filepath.Join("..", "scripts", "migrations", "000001_init_schema."+direction+".sql")
	contents, err := os.ReadFile(path)
	requireOK(t, "read "+path, err)
	return string(contents)
}

func applyMigration(ctx context.Context, pool *pgxpool.Pool, sql string) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql)
		return err
	})
}

func (f *fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := f.pool.Exec(f.ctx, sql, args...)
	requireOK(t, "execute fixture SQL", err)
}

func (f *fixture) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	requireOK(t, "query persisted row count", f.pool.QueryRow(f.ctx, sql, args...).Scan(&n))
	return n
}

func requireOK(t *testing.T, operation string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", operation, err)
	}
}

func requireError(t *testing.T, operation string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got error %v, want %v", operation, err, want)
	}
}

// Release concurrent API callers together, then assert in the test goroutine.
func together[T any](calls ...func() T) []T {
	start := make(chan struct{})
	var ready, done sync.WaitGroup
	ready.Add(len(calls))
	done.Add(len(calls))
	results := make([]T, len(calls))
	for i, call := range calls {
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			results[i] = call()
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
	return results
}

func stopKey(id uuid.UUID) string { return "stoplist:token:myposts:" + id.String() }

func (f *fixture) cleanRevocation(t *testing.T, id uuid.UUID) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		if err := f.redis.Del(ctx, stopKey(id)).Err(); err != nil {
			t.Errorf("delete test stop-list key: %v", err)
		}
	})
}
