// Package tokens issues and verifies MyPosts access and refresh tokens.
package tokens

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"time"

	"myposts/internal/domain"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type claims struct {
	UserID  string `json:"user_id"`
	Device  string `json:"user_identify_string"`
	LoginID string `json:"login_id"`
	jwt.RegisteredClaims
}

type TokenManager struct {
	secret []byte
	ttl    time.Duration
	now    func() time.Time
	parser *jwt.Parser
}

func NewTokenManager(secret []byte, ttl time.Duration, now func() time.Time) *TokenManager {
	return &TokenManager{
		secret: append([]byte(nil), secret...), ttl: ttl, now: now,
		// Verify the signature first, then distinguish malformed claims from expiry.
		parser: jwt.NewParser(jwt.WithValidMethods([]string{"HS256"}), jwt.WithoutClaimsValidation(), jwt.WithStrictDecoding()),
	}
}

func (m *TokenManager) IssueAccess(userID, device, loginID uuid.UUID) (string, error) {
	if len(m.secret) < 32 {
		return "", fmt.Errorf("invalid signing key")
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("generate access ID: %w", err)
	}
	now := m.now()
	c := claims{
		UserID: userID.String(), Device: device.String(), LoginID: loginID.String(),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: domain.Issuer, ID: id.String(), IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(m.ttl)),
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(m.secret)
}

func (m *TokenManager) VerifyAccess(raw string) (domain.Principal, error) {
	var empty domain.Principal
	if len(m.secret) < 32 {
		return empty, domain.ErrUnauthenticated
	}
	c := new(claims)
	t, err := m.parser.ParseWithClaims(raw, c, func(t *jwt.Token) (any, error) {
		return m.secret, nil
	})
	if err != nil || !t.Valid {
		return empty, domain.ErrUnauthenticated
	}
	user, userOK := domain.ParseUUID(c.UserID, false)
	device, deviceOK := domain.ParseUUID(c.Device, true)
	login, loginOK := domain.ParseUUID(c.LoginID, true)
	id, idOK := domain.ParseUUID(c.ID, true)
	now := m.now()
	if !userOK || !deviceOK || !loginOK || !idOK || c.Issuer != domain.Issuer || c.IssuedAt == nil || c.ExpiresAt == nil ||
		c.IssuedAt.After(now) || !c.ExpiresAt.After(c.IssuedAt.Time) || c.NotBefore != nil && c.NotBefore.After(now) {
		return empty, domain.ErrUnauthenticated
	}
	if !now.Before(c.ExpiresAt.Time) {
		return empty, domain.ErrAccessExpired
	}
	return domain.Principal{UserID: user, UserIdentifyString: device, LoginID: login, AccessTokenID: id, AccessExpiresAt: c.ExpiresAt.Time}, nil
}

func (m *TokenManager) GenerateRefreshToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate refresh entropy: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

