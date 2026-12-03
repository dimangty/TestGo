package tokens

import (
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"myposts/internal/domain"
)

func TestAccessJWT(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_800_000_000, 250_000_000)
	key := []byte("dummy-key-only-for-tests-32-bytes")
	m := NewTokenManager(key, 15*time.Minute, func() time.Time { return now })
	user, device, login := uuid.New(), uuid.New(), uuid.New()
	value, err := m.IssueAccess(user, device, login)
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.VerifyAccess(value)
	if err != nil || p.UserID != user || p.UserIdentifyString != device || p.LoginID != login || p.AccessTokenID == uuid.Nil || !p.AccessExpiresAt.Equal(now.Add(15*time.Minute).Truncate(time.Second)) {
		t.Fatalf("unexpected principal: %+v, %v", p, err)
	}
	now = p.AccessExpiresAt
	if _, err := m.VerifyAccess(value); !errors.Is(err, domain.ErrAccessExpired) {
		t.Fatalf("at exp: %v", err)
	}
	for _, tc := range []struct {
		name   string
		method jwt.SigningMethod
		key    []byte
		user   string
	}{
		{"malformed user id", jwt.SigningMethodHS256, key, "invalid"},
		{"wrong algorithm", jwt.SigningMethodHS384, key, user.String()},
		{"wrong signature", jwt.SigningMethodHS256, []byte("different-key"), user.String()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, err := jwt.NewWithClaims(tc.method, jwt.MapClaims{"user_id": tc.user, "user_identify_string": device.String(), "login_id": login.String(), "jti": uuid.NewString(), "iss": domain.Issuer, "exp": now.Unix(), "iat": now.Add(-time.Minute).Unix()}).SignedString(tc.key)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.VerifyAccess(v); !errors.Is(err, domain.ErrUnauthenticated) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestRefreshEntropyEncoding(t *testing.T) {
	t.Parallel()
	m := NewTokenManager(nil, time.Minute, time.Now)
	a, err := m.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.GenerateRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(a)
	if err != nil || len(decoded) != 32 || len(a) != 43 || a == b {
		t.Fatal("invalid refresh generator output")
	}
}
