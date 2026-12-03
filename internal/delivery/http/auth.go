package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"myposts/internal/domain"
)

type authService interface {
	CreateUser(ctx context.Context, login, password, device string) (domain.TokenPair, error)
	LoginUser(ctx context.Context, login, password, device string) (domain.TokenPair, error)
	RefreshTokens(ctx context.Context, token, device string) (domain.TokenPair, error)
	LogoutUser(ctx context.Context, principal domain.Principal, device string) error
}

type accessVerifier interface {
	VerifyAccess(string) (domain.Principal, error)
}

var errAccessRevoked = errors.New("access token revoked")

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func (s *api) credentials(call func(context.Context, string, string, string) (domain.TokenPair, error)) endpoint {
	return func(r *http.Request) (action, error) {
		input, err := decodeFields(r, "login", "password", "user_identify_string")
		if err != nil {
			return nil, err
		}
		return func(ctx context.Context, _ domain.Principal) (any, error) {
			pair, err := call(ctx, field(input["login"]), field(input["password"]), field(input["user_identify_string"]))
			return tokenResponse(pair), err
		}, nil
	}
}

func (s *api) refresh(r *http.Request) (action, error) {
	input, err := decodeFields(r, "refresh_token", "user_identify_string")
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, _ domain.Principal) (any, error) {
		pair, err := s.auth.RefreshTokens(ctx, field(input["refresh_token"]), field(input["user_identify_string"]))
		return tokenResponse(pair), err
	}, nil
}

func (s *api) logout(r *http.Request) (action, error) {
	input, err := decodeFields(r, "user_identify_string")
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, p domain.Principal) (any, error) {
		return struct{}{}, s.auth.LogoutUser(ctx, p, field(input["user_identify_string"]))
	}, nil
}

func (s *api) authenticate(r *http.Request) (domain.Principal, error) {
	var empty domain.Principal
	token, ok := bearerToken(r.Header.Values("Authorization"))
	if !ok {
		return empty, domain.ErrUnauthenticated
	}
	p, err := s.verify.VerifyAccess(token)
	if errors.Is(err, domain.ErrAccessExpired) {
		return empty, domain.ErrAccessExpired
	}
	if err != nil {
		return empty, domain.ErrUnauthenticated
	}
	ctx := r.Context()
	stopCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	revoked, err := s.stop.Contains(stopCtx, p.AccessTokenID)
	if err != nil {
		s.log.WarnContext(ctx, "access stop-list check failed", "route", r.Pattern, "request_id", domain.RequestID(ctx))
	}
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil {
		return empty, domain.ErrUnavailable
	}
	if revoked {
		return empty, errAccessRevoked
	}
	return p, nil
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
	// RFC 6750 permits trailing padding, but not embedded whitespace or commas.
	base := strings.TrimRight(token, "=")
	if base == "" || strings.ContainsFunc(base, func(c rune) bool {
		return !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~+/", c))
	}) {
		return "", false
	}
	return token, true
}
