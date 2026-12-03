//go:build integration

package integration_test

import (
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"myposts/internal/domain"
	"myposts/internal/repository/postgres"
	stopredis "myposts/internal/repository/redis"
	"myposts/internal/service"
	"myposts/tokens"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

const (
	testPassword = "integration-password"
	testJWTKey   = "integration-only signing key: 32+ bytes"
)

type authFixture struct {
	*fixture
	auth   *service.AuthService
	tokens *tokens.TokenManager
	stop   domain.AccessTokenStopList
	logger *slog.Logger
}

func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	f := newFixture(t)
	a := &authFixture{
		fixture: f,
		tokens:  tokens.NewTokenManager([]byte(testJWTKey), 15*time.Minute, time.Now),
		stop:    stopredis.NewStopList(f.redis, time.Now),
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	a.auth = a.newService(t, a.tokens, a.stop)
	return a
}

// Keep all real token behavior except the signing failure a rollback test injects.
type tokenIssuer interface {
	IssueAccess(userID, device, loginID uuid.UUID) (string, error)
	GenerateRefreshToken() (string, error)
	VerifyAccess(string) (domain.Principal, error)
}

func (a *authFixture) newService(t *testing.T, issuer tokenIssuer, stop domain.AccessTokenStopList) *service.AuthService {
	t.Helper()
	svc, err := service.NewAuthService(postgres.NewAuthRepository(a.pool), postgres.NewTxManager(a.pool), issuer, stop,
		service.AuthOptions{BcryptCost: bcrypt.MinCost, RefreshTTL: 30 * 24 * time.Hour, Grace: 5 * time.Minute, Logger: a.logger})
	requireOK(t, "construct auth service", err)
	return svc
}

type authResult struct {
	pair domain.TokenPair
	err  error
}

func TestAuthConcurrentRegistrationNormalizesLogin(t *testing.T) {
	a := newAuthFixture(t)
	register := func(login, device string) func() authResult {
		return func() authResult {
			pair, err := a.auth.CreateUser(a.ctx, login, testPassword, device)
			return authResult{pair, err}
		}
	}
	devices := []string{uuid.NewString(), uuid.NewString()}
	results := together(register("  Alice_One  ", devices[0]), register("ALICE_ONE", devices[1]))
	successes, duplicates := 0, 0
	for i, result := range results {
		switch {
		case result.err == nil:
			successes++
			p := a.principal(t, result.pair)
			if p.UserIdentifyString.String() != devices[i] {
				t.Error("winning registration issued access for the wrong device")
			}
			a.requireActive(t, p, result.pair.RefreshToken, 1)
		case errors.Is(result.err, domain.ErrLoginAlreadyExists):
			duplicates++
			if result.pair != (domain.TokenPair{}) {
				t.Error("duplicate registration returned credentials")
			}
		default:
			t.Errorf("registration %d: unexpected error: %v", i, result.err)
		}
	}
	if successes != 1 || duplicates != 1 {
		t.Fatalf("registration race: got %d successes and %d duplicate errors, want one each", successes, duplicates)
	}
	if total, normalized := a.count(t, `SELECT count(*) FROM users`), a.count(t, `SELECT count(*) FROM users WHERE login = 'alice_one'`); total != 1 || normalized != 1 {
		t.Fatalf("registration race persisted %d users, %d normalized; want 1 and 1", total, normalized)
	}
	pair, err := a.auth.LoginUser(a.ctx, "  ALIce_One ", testPassword, uuid.NewString())
	requireOK(t, "login accepts normalized spelling", err)
	a.principal(t, pair)
}

func TestAuthRejectsWrongPasswordAndWrongDeviceWithoutChangingSession(t *testing.T) {
	a := newAuthFixture(t)
	device, other := uuid.NewString(), uuid.NewString()
	initial, p := a.register(t, "credentials_user", device)
	pair, err := a.auth.LoginUser(a.ctx, "credentials_user", "incorrect-password", device)
	requireRejectedPair(t, "wrong password", pair, err)
	pair, err = a.auth.RefreshTokens(a.ctx, initial.RefreshToken, other)
	requireRejectedPair(t, "refresh from different device", pair, err)
	a.cleanRevocation(t, p.AccessTokenID)
	requireError(t, "logout with mismatched device", a.auth.LogoutUser(a.ctx, p, other), domain.ErrDeviceForbidden)
	a.requireRevoked(t, p.AccessTokenID, false)
	a.requireActive(t, p, initial.RefreshToken, 1)
}

func TestAuthConcurrentRefreshAndLostResponseReuseOneActiveToken(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	initial, p := a.register(t, "rotate_user", device)
	refresh := func() authResult {
		pair, err := a.auth.RefreshTokens(a.ctx, initial.RefreshToken, device)
		return authResult{pair, err}
	}
	results := together(refresh, refresh)
	for _, result := range results {
		requireOK(t, "concurrent refresh", result.err)
	}
	active := results[0].pair.RefreshToken
	if active == initial.RefreshToken || active != results[1].pair.RefreshToken {
		t.Fatal("parallel refresh calls did not converge on the same new refresh token")
	}
	used, expiry := a.rotationTimes(t, initial.RefreshToken, active)
	// Replay the original request as if the first response never made it back.
	retry := refresh()
	requireOK(t, "retry original refresh within grace", retry.err)
	if retry.pair.RefreshToken != active {
		t.Fatal("grace replay did not return the existing active refresh token")
	}
	seen := map[uuid.UUID]bool{p.AccessTokenID: true}
	for _, result := range append(results, retry) {
		got := a.principal(t, result.pair)
		if got.UserID != p.UserID || got.LoginID != p.LoginID || got.UserIdentifyString != p.UserIdentifyString || seen[got.AccessTokenID] {
			t.Errorf("refresh must preserve the session and issue a fresh access ID: %+v", got)
		}
		seen[got.AccessTokenID] = true
	}
	a.requireActive(t, p, active, 2)
	afterUsed, afterExpiry := a.rotationTimes(t, initial.RefreshToken, active)
	if !afterUsed.Equal(used) || !afterExpiry.Equal(expiry) {
		t.Error("grace retry extended the used_at grace window or the active token TTL")
	}
}

func TestAuthGraceReturnsLatestTokenInSameGeneration(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	first, p := a.register(t, "latest_user", device)
	second, err := a.auth.RefreshTokens(a.ctx, first.RefreshToken, device)
	requireOK(t, "first rotation", err)
	third, err := a.auth.RefreshTokens(a.ctx, second.RefreshToken, device)
	requireOK(t, "second rotation", err)
	replay, err := a.auth.RefreshTokens(a.ctx, first.RefreshToken, device)
	requireOK(t, "replay first token after two rotations", err)
	if replay.RefreshToken != third.RefreshToken || replay.RefreshToken == second.RefreshToken {
		t.Fatal("grace returned an obsolete refresh instead of the current one")
	}
	a.requireActive(t, p, third.RefreshToken, 3)
}

func TestAuthRefreshRejectsElapsedGraceOrOriginalExpiry(t *testing.T) {
	const expire = `UPDATE refresh_tokens SET expires_at = clock_timestamp() WHERE token_value = $1`
	for _, tc := range []struct {
		name, ageSQL string
		rotate       bool
	}{
		{"used_at_plus_five_minutes", `UPDATE refresh_tokens SET used_at = clock_timestamp() - interval '5 minutes' WHERE token_value = $1`, true},
		{"original_expiry_while_in_grace", expire, true},
		{"active_token_expiry", expire, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAuthFixture(t)
			device := uuid.NewString()
			initial, p := a.register(t, "expired_user", device)
			var rotated domain.TokenPair
			if tc.rotate {
				var err error
				rotated, err = a.auth.RefreshTokens(a.ctx, initial.RefreshToken, device)
				requireOK(t, "rotate before aging used token", err)
			}
			// Auth uses the database clock. Put the token at the boundary in SQL
			// rather than sleeping or expecting the service clock to control it.
			a.exec(t, tc.ageSQL, initial.RefreshToken)
			pair, err := a.auth.RefreshTokens(a.ctx, initial.RefreshToken, device)
			requireRejectedPair(t, "refresh at or beyond its boundary", pair, err)
			if tc.rotate {
				a.requireActive(t, p, rotated.RefreshToken, 2)
			} else {
				a.requireActive(t, p, initial.RefreshToken, 1) // still unused, but expired
			}
		})
	}
}

func TestAuthConcurrentLoginAndRefreshKeepOnlyNewGeneration(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	old, oldPrincipal := a.register(t, "racing_user", device)
	results := together(
		func() authResult {
			pair, err := a.auth.LoginUser(a.ctx, "racing_user", testPassword, device)
			return authResult{pair, err}
		},
		func() authResult {
			pair, err := a.auth.RefreshTokens(a.ctx, old.RefreshToken, device)
			return authResult{pair, err}
		},
	)
	requireOK(t, "concurrent login", results[0].err)
	current := a.principal(t, results[0].pair)
	if current.UserID != oldPrincipal.UserID || current.UserIdentifyString != oldPrincipal.UserIdentifyString || current.LoginID == oldPrincipal.LoginID {
		t.Fatal("login did not replace the generation on the existing user and device")
	}
	if refresh := results[1]; refresh.err == nil {
		if a.principal(t, refresh.pair).LoginID != oldPrincipal.LoginID {
			t.Error("refresh that finished before login did not retain its old generation")
		}
		pair, err := a.auth.RefreshTokens(a.ctx, refresh.pair.RefreshToken, device)
		requireRejectedPair(t, "login removed token issued by racing refresh", pair, err)
	} else {
		requireRejectedPair(t, "refresh lost race to login", refresh.pair, refresh.err)
	}
	pair, err := a.auth.RefreshTokens(a.ctx, old.RefreshToken, device)
	requireRejectedPair(t, "old refresh after login", pair, err)
	a.requireActive(t, current, results[0].pair.RefreshToken, 1)
}

func (a *authFixture) register(t *testing.T, login, device string) (domain.TokenPair, domain.Principal) {
	t.Helper()
	pair, err := a.auth.CreateUser(a.ctx, login, testPassword, device)
	requireOK(t, "register user", err)
	p := a.principal(t, pair)
	if p.UserIdentifyString.String() != device {
		t.Fatal("registration JWT does not identify the requested device")
	}
	return pair, p
}

func (a *authFixture) principal(t *testing.T, pair domain.TokenPair) domain.Principal {
	t.Helper()
	if pair.RefreshToken == "" {
		t.Fatal("successful authentication did not return a refresh token")
	}
	p, err := a.tokens.VerifyAccess(pair.AccessToken)
	requireOK(t, "verify issued access JWT", err)
	return p
}

func (a *authFixture) requireActive(t *testing.T, p domain.Principal, token string, wantHistory int) {
	t.Helper()
	var history, unused, exact int
	err := a.pool.QueryRow(a.ctx, `SELECT count(*), count(*) FILTER (WHERE used_at IS NULL),
		count(*) FILTER (WHERE used_at IS NULL AND token_value = $3 AND login_id = $4)
		FROM refresh_tokens WHERE user_id = $1 AND user_identify_string = $2`,
		p.UserID, p.UserIdentifyString.String(), token, p.LoginID).Scan(&history, &unused, &exact)
	requireOK(t, "read refresh history", err)
	if history != wantHistory || unused != 1 || exact != 1 {
		t.Fatalf("persisted refresh history/unused/matching = %d/%d/%d, want %d/1/1", history, unused, exact, wantHistory)
	}
}

func (a *authFixture) rotationTimes(t *testing.T, old, active string) (time.Time, time.Time) {
	t.Helper()
	var used, expires time.Time
	err := a.pool.QueryRow(a.ctx, `SELECT previous.used_at, replacement.expires_at
		FROM refresh_tokens previous CROSS JOIN refresh_tokens replacement
		WHERE previous.token_value = $1 AND replacement.token_value = $2`, old, active).Scan(&used, &expires)
	requireOK(t, "read used_at and active expiry", err)
	return used, expires
}

func requireRejectedPair(t *testing.T, operation string, pair domain.TokenPair, err error) {
	t.Helper()
	requireError(t, operation, err, domain.ErrUnauthenticated)
	if pair != (domain.TokenPair{}) {
		t.Fatalf("%s: returned credentials despite rejection", operation)
	}
}
