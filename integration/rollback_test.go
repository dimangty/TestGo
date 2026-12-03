//go:build integration

package integration_test

import (
	"errors"
	"testing"

	"myposts/internal/domain"
	"myposts/tokens"

	"github.com/google/uuid"
)

type failingSigner struct {
	*tokens.TokenManager
	fail func() error
}

func (s failingSigner) IssueAccess(uuid.UUID, uuid.UUID, uuid.UUID) (string, error) {
	return "", s.fail()
}

func TestAuthRegistrationRollsBackAfterSigningFailure(t *testing.T) {
	a := newAuthFixture(t)
	svc := a.newService(t, signerFailureAfterInsert(t, a), a.stop)
	device := uuid.NewString()
	pair, err := svc.CreateUser(a.ctx, "rollback_register", testPassword, device)
	if err == nil || pair != (domain.TokenPair{}) {
		t.Fatal("registration with a failed signer must return an error and no credentials")
	}
	if users, refresh := a.count(t, `SELECT count(*) FROM users`), a.count(t, `SELECT count(*) FROM refresh_tokens`); users != 0 || refresh != 0 {
		t.Fatalf("failed register left %d users and %d refresh rows", users, refresh)
	}
	pair, p := a.register(t, "rollback_register", device)
	a.requireActive(t, p, pair.RefreshToken, 1)
}

func TestAuthRefreshRollsBackAfterSigningFailure(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	initial, p := a.register(t, "rollback_refresh", device)
	svc := a.newService(t, signerFailureAfterInsert(t, a), a.stop)
	pair, err := svc.RefreshTokens(a.ctx, initial.RefreshToken, device)
	if err == nil || pair != (domain.TokenPair{}) {
		t.Fatal("refresh with a failed signer must return an error and no credentials")
	}
	a.requireActive(t, p, initial.RefreshToken, 1)
	pair, err = a.auth.RefreshTokens(a.ctx, initial.RefreshToken, device)
	requireOK(t, "retry original refresh after rollback", err)
	if pair.RefreshToken == initial.RefreshToken {
		t.Fatal("retry did not rotate the original token")
	}
	a.requireActive(t, p, pair.RefreshToken, 2)
}

// A PostgreSQL sequence records a tentative INSERT even if its transaction
// rolls back. Read it from a separate connection at the signing boundary to
// rule out a false pass caused by failing before any repository writes.
func signerFailureAfterInsert(t *testing.T, a *authFixture) failingSigner {
	t.Helper()
	a.exec(t, `CREATE SEQUENCE signing_insert_probe;
		CREATE FUNCTION signing_insert_probe() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM nextval('signing_insert_probe');
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER signing_insert_probe AFTER INSERT ON refresh_tokens
		FOR EACH ROW EXECUTE FUNCTION signing_insert_probe()`)
	called := false
	t.Cleanup(func() {
		if !called {
			t.Error("operation failed before reaching the signer")
		}
	})
	return failingSigner{TokenManager: a.tokens, fail: func() error {
		called = true
		var inserted bool
		err := a.pool.QueryRow(a.ctx, `SELECT is_called FROM signing_insert_probe`).Scan(&inserted)
		if err != nil || !inserted {
			t.Errorf("signer ran before the replacement refresh INSERT: inserted=%t, err=%v", inserted, err)
		}
		return errors.New("test signer failure")
	}}
}
