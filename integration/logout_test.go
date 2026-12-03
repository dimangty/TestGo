//go:build integration

package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"myposts/internal/domain"
	stopredis "myposts/internal/repository/redis"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestAuthLateLogoutDoesNotDeleteNewLogin(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	old, previous := a.register(t, "late_logout", device)
	oldRotated, err := a.auth.RefreshTokens(a.ctx, old.RefreshToken, device)
	requireOK(t, "rotate before replacing session", err)
	newPair, err := a.auth.LoginUser(a.ctx, "late_logout", testPassword, device)
	requireOK(t, "log in again on same device", err)
	current := a.principal(t, newPair)
	if current.LoginID == previous.LoginID {
		t.Fatal("repeated login reused login_id")
	}
	a.cleanRevocation(t, previous.AccessTokenID)
	requireOK(t, "log out with previous generation JWT", a.auth.LogoutUser(a.ctx, previous, device))
	a.requireRevoked(t, previous.AccessTokenID, true)
	a.requireRevoked(t, current.AccessTokenID, false)
	a.requireNoGeneration(t, previous)
	a.requireActive(t, current, newPair.RefreshToken, 1)
	for _, raw := range []string{old.RefreshToken, oldRotated.RefreshToken} {
		pair, err := a.auth.RefreshTokens(a.ctx, raw, device)
		requireRejectedPair(t, "refresh from previous login", pair, err)
	}
	rotated, err := a.auth.RefreshTokens(a.ctx, newPair.RefreshToken, device)
	requireOK(t, "new login still refreshes after late logout", err)
	a.requireActive(t, current, rotated.RefreshToken, 2)
}

func TestAuthLogoutRevokesOnlyPresentedAccessAndDeviceGeneration(t *testing.T) {
	a := newAuthFixture(t)
	device1, device2 := uuid.NewString(), uuid.NewString()
	first, p1 := a.register(t, "two_devices", device1)
	second, err := a.auth.LoginUser(a.ctx, "two_devices", testPassword, device2)
	requireOK(t, "log in on second device", err)
	p2 := a.principal(t, second)
	if p2.UserID != p1.UserID || p2.UserIdentifyString.String() != device2 || p2.LoginID == p1.LoginID {
		t.Fatal("second device did not get an independent login for the same user")
	}
	rotated, err := a.auth.RefreshTokens(a.ctx, first.RefreshToken, device1)
	requireOK(t, "rotate on first device", err)
	logoutPrincipal := a.principal(t, rotated)
	a.cleanRevocation(t, logoutPrincipal.AccessTokenID)
	requireOK(t, "log out first device", a.auth.LogoutUser(a.ctx, logoutPrincipal, device1))
	a.requireNoGeneration(t, p1)
	a.requireRevoked(t, logoutPrincipal.AccessTokenID, true)
	a.requireRevoked(t, p1.AccessTokenID, false) // previously issued access survives until exp
	a.requireRevoked(t, p2.AccessTokenID, false)
	a.requireActive(t, p2, second.RefreshToken, 1)
	for _, raw := range []string{first.RefreshToken, rotated.RefreshToken} {
		pair, err := a.auth.RefreshTokens(a.ctx, raw, device1)
		requireRejectedPair(t, "first device refresh after logout", pair, err)
	}
	newSecond, err := a.auth.RefreshTokens(a.ctx, second.RefreshToken, device2)
	requireOK(t, "second device still refreshes", err)
	a.requireActive(t, p2, newSecond.RefreshToken, 2)
	newFirst, err := a.auth.LoginUser(a.ctx, "two_devices", testPassword, device1)
	requireOK(t, "login after logout on first device", err)
	if a.principal(t, newFirst).LoginID == p1.LoginID {
		t.Fatal("login after logout reused old generation")
	}
}

func TestAuthConcurrentLogoutAndRefreshCannotLeaveRefreshRows(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	initial, p := a.register(t, "logout_race", device)
	a.cleanRevocation(t, p.AccessTokenID)
	results := together(
		func() authResult { return authResult{err: a.auth.LogoutUser(a.ctx, p, device)} },
		func() authResult {
			pair, err := a.auth.RefreshTokens(a.ctx, initial.RefreshToken, device)
			return authResult{pair, err}
		},
	)
	requireOK(t, "racing logout", results[0].err)
	if refreshed := results[1]; refreshed.err == nil {
		a.principal(t, refreshed.pair)
		pair, err := a.auth.RefreshTokens(a.ctx, refreshed.pair.RefreshToken, device)
		requireRejectedPair(t, "refresh issued before racing logout was removed", pair, err)
	} else {
		requireRejectedPair(t, "refresh lost race to logout", refreshed.pair, refreshed.err)
	}
	pair, err := a.auth.RefreshTokens(a.ctx, initial.RefreshToken, device)
	requireRejectedPair(t, "initial refresh cannot be used after logout", pair, err)
	a.requireNoGeneration(t, p)
	a.requireRevoked(t, p.AccessTokenID, true)
}

func TestRedisStopListUsesAbsoluteExpiryAndSkipsExpiredAccess(t *testing.T) {
	f := newFixture(t)
	now, err := f.redis.Time(f.ctx).Result()
	requireOK(t, "read Redis server clock", err)
	stop := stopredis.NewStopList(f.redis, func() time.Time { return now })
	active, expired := uuid.New(), uuid.New()
	f.cleanRevocation(t, active)
	f.cleanRevocation(t, expired)
	exp := now.Truncate(time.Second).Add(15 * time.Minute)
	for _, step := range []string{"initial revoke", "repeat revoke"} {
		requireOK(t, step, stop.Revoke(f.ctx, active, exp))
		found, err := stop.Contains(f.ctx, active)
		requireOK(t, "read active stop-list entry", err)
		if !found {
			t.Fatalf("%s: stop-list entry missing", step)
		}
		at, err := f.redis.Do(f.ctx, "PEXPIRETIME", stopKey(active)).Int64()
		requireOK(t, "read absolute Redis expiration", err)
		if at != exp.UnixMilli() {
			t.Fatalf("%s: Redis absolute expiry = %d, want JWT exp %d", step, at, exp.UnixMilli())
		}
	}
	// A no-op must succeed even if Redis is unavailable. Just inspecting the
	// key wouldn't catch a write with an already elapsed absolute deadline.
	options := *f.redis.Options()
	closed := redis.NewClient(&options)
	requireOK(t, "close dedicated Redis client", closed.Close())
	expiredStop := stopredis.NewStopList(closed, func() time.Time { return now })
	requireOK(t, "skip Redis for expired access", expiredStop.Revoke(f.ctx, expired, now.Add(-time.Second)))
	found, err := stop.Contains(f.ctx, expired)
	requireOK(t, "check expired access entry", err)
	if found {
		t.Fatal("expired access got a live stop-list entry")
	}
}

type revokeWrapper struct {
	domain.AccessTokenStopList
	revoke func(context.Context, uuid.UUID, time.Time) error
}

func (s revokeWrapper) Revoke(ctx context.Context, id uuid.UUID, exp time.Time) error {
	return s.revoke(ctx, id, exp)
}

func TestAuthLogoutRedisFailureOccursAfterPostgresCommit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wroteKey bool
	}{
		{"write_fails", false},
		{"reply_lost_after_write", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAuthFixture(t)
			device := uuid.NewString()
			initial, p := a.register(t, "partial_logout", device)
			active, err := a.auth.RefreshTokens(a.ctx, initial.RefreshToken, device)
			requireOK(t, "create refresh history before logout", err)
			a.cleanRevocation(t, p.AccessTokenID)
			failing := revokeWrapper{AccessTokenStopList: a.stop, revoke: func(ctx context.Context, id uuid.UUID, exp time.Time) error {
				// A pool read without the service's transaction context must see the
				// delete already committed when Redis is called, even on failure.
				a.requireNoGeneration(t, p)
				if id != p.AccessTokenID || !exp.Equal(p.AccessExpiresAt) {
					t.Error("logout asked Redis to revoke the wrong access ID or expiry")
				}
				if tc.wroteKey {
					requireOK(t, "write real stop-list entry before dropping response", a.stop.Revoke(ctx, id, exp))
				}
				return errors.New("injected Redis timeout")
			}}
			svc := a.newService(t, a.tokens, failing)
			requireError(t, "logout when Redis reply fails", svc.LogoutUser(a.ctx, p, device), domain.ErrUnavailable)
			a.requireNoGeneration(t, p)
			a.requireRevoked(t, p.AccessTokenID, tc.wroteKey)
			for _, raw := range []string{initial.RefreshToken, active.RefreshToken} {
				pair, err := a.auth.RefreshTokens(a.ctx, raw, device)
				requireRejectedPair(t, "refresh after partial logout commit", pair, err)
			}
			requireOK(t, "retry logout with restored Redis at the service boundary", a.auth.LogoutUser(a.ctx, p, device))
			a.requireRevoked(t, p.AccessTokenID, true)
		})
	}
}

func TestAuthLogoutDoesNotRevokeAccessWhenPostgresRejectsCommit(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	initial, p := a.register(t, "rejected_commit", device)
	a.cleanRevocation(t, p.AccessTokenID)
	// DELETE itself succeeds; the deferred trigger fails only at commit.
	a.exec(t, `CREATE FUNCTION reject_refresh_delete() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'injected commit failure' USING ERRCODE = '23514';
		END;
		$$;
		CREATE CONSTRAINT TRIGGER reject_refresh_delete AFTER DELETE ON refresh_tokens
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_refresh_delete()`)
	if err := a.auth.LogoutUser(a.ctx, p, device); err == nil {
		t.Fatal("logout succeeded despite PostgreSQL rejecting its commit")
	}
	a.requireActive(t, p, initial.RefreshToken, 1)
	a.requireRevoked(t, p.AccessTokenID, false)
}

func (a *authFixture) requireNoGeneration(t *testing.T, p domain.Principal) {
	t.Helper()
	if n := a.count(t, `SELECT count(*) FROM refresh_tokens
		WHERE user_id = $1 AND user_identify_string = $2 AND login_id = $3`,
		p.UserID, p.UserIdentifyString.String(), p.LoginID); n != 0 {
		t.Fatalf("revoked generation still has %d refresh rows", n)
	}
}

func (a *authFixture) requireRevoked(t *testing.T, id uuid.UUID, want bool) {
	t.Helper()
	got, err := a.stop.Contains(a.ctx, id)
	requireOK(t, "check Redis stop-list", err)
	if got != want {
		t.Fatalf("access %s: revocation = %t, want %t", id, got, want)
	}
}
