package handlers

import (
	"context"

	"myposts/internal/domain"
	"myposts/pkg/myposts/auth"
)

type authService interface {
	CreateUser(ctx context.Context, login, password, device string) (domain.TokenPair, error)
	LoginUser(ctx context.Context, login, password, device string) (domain.TokenPair, error)
	RefreshTokens(ctx context.Context, token, device string) (domain.TokenPair, error)
	LogoutUser(ctx context.Context, principal domain.Principal, device string) error
}

type AuthHandler struct {
	auth.UnimplementedAuthServiceServer
	svc authService
}

var _ auth.AuthServiceServer = (*AuthHandler)(nil)

func NewAuthHandler(svc authService) *AuthHandler {
	return &AuthHandler{svc: svc}
}

func (h *AuthHandler) Register(ctx context.Context, req *auth.RegisterRequest) (*auth.RegisterResponse, error) {
	pair, err := h.svc.CreateUser(ctx, req.GetLogin(), req.GetPassword(), req.GetUserIdentifyString())
	if err != nil {
		return nil, serviceError(err)
	}
	return &auth.RegisterResponse{AccessToken: pair.AccessToken, RefreshToken: pair.RefreshToken}, nil
}

func (h *AuthHandler) Login(ctx context.Context, req *auth.LoginRequest) (*auth.LoginResponse, error) {
	pair, err := h.svc.LoginUser(ctx, req.GetLogin(), req.GetPassword(), req.GetUserIdentifyString())
	if err != nil {
		return nil, serviceError(err)
	}
	return &auth.LoginResponse{AccessToken: pair.AccessToken, RefreshToken: pair.RefreshToken}, nil
}

func (h *AuthHandler) Refresh(ctx context.Context, req *auth.RefreshRequest) (*auth.RefreshResponse, error) {
	pair, err := h.svc.RefreshTokens(ctx, req.GetRefreshToken(), req.GetUserIdentifyString())
	if err != nil {
		return nil, serviceError(err)
	}
	return &auth.RefreshResponse{AccessToken: pair.AccessToken, RefreshToken: pair.RefreshToken}, nil
}

func (h *AuthHandler) Logout(ctx context.Context, req *auth.LogoutRequest) (*auth.LogoutResponse, error) {
	principal, ok := domain.GetPrincipal(ctx)
	if !ok {
		return nil, serviceError(domain.ErrUnauthenticated)
	}
	if err := h.svc.LogoutUser(ctx, principal, req.GetUserIdentifyString()); err != nil {
		return nil, serviceError(err)
	}
	return &auth.LogoutResponse{}, nil
}
