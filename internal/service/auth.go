package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"myposts/internal/domain"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

type authRepository interface {
	CreateUser(context.Context, string, string) (uuid.UUID, error)
	FindUser(context.Context, string) (domain.User, error)
	LockUser(context.Context, uuid.UUID) error
	DeleteDeviceRefresh(context.Context, uuid.UUID, uuid.UUID) error
	DeleteLoginRefresh(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error
	InsertRefresh(context.Context, domain.RefreshToken) error
	FindRefreshUser(context.Context, string, uuid.UUID) (uuid.UUID, error)
	LockRefresh(context.Context, string, uuid.UUID, uuid.UUID) (domain.RefreshToken, error)
	UseRefresh(context.Context, uuid.UUID, time.Time) error
	CurrentRefresh(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Time) (string, error)
	Clock(context.Context) (time.Time, error)
}

type authTokens interface {
	GenerateRefreshToken() (string, error)
	IssueAccess(userID, device, loginID uuid.UUID) (string, error)
}

type AuthOptions struct {
	BcryptCost        int
	RefreshTTL, Grace time.Duration
	Logger            *slog.Logger
}

type AuthService struct {
	repo        authRepository
	tx          domain.TransactionManager
	tokens      authTokens
	stop        domain.AccessTokenStopList
	options     AuthOptions
	dummyHash   []byte
	bcryptSlots chan struct{}
}

func NewAuthService(repo authRepository, tx domain.TransactionManager, tokens authTokens, stop domain.AccessTokenStopList, options AuthOptions) (*AuthService, error) {
	if options.BcryptCost < bcrypt.MinCost || options.BcryptCost > bcrypt.MaxCost || options.RefreshTTL <= 0 || options.Grace != 5*time.Minute {
		return nil, errors.New("invalid auth options")
	}
	dummy, err := bcrypt.GenerateFromPassword([]byte("unused dummy bcrypt input"), options.BcryptCost)
	if err != nil {
		return nil, fmt.Errorf("prepare dummy bcrypt hash: %w", err)
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	return &AuthService{repo: repo, tx: tx, tokens: tokens, stop: stop, options: options, dummyHash: dummy, bcryptSlots: make(chan struct{}, 4)}, nil
}

func (s *AuthService) withBcrypt(ctx context.Context, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.bcryptSlots <- struct{}{}:
		defer func() { <-s.bcryptSlots }()
		err := fn()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	default:
		return domain.ErrResourceExhausted
	}
}

func (s *AuthService) CreateUser(ctx context.Context, login, password, rawDevice string) (domain.TokenPair, error) {
	login, device, err := validateCredentials(login, password, rawDevice)
	if err != nil {
		return domain.TokenPair{}, err
	}
	var hash []byte
	if err := s.withBcrypt(ctx, func() error {
		var err error
		hash, err = bcrypt.GenerateFromPassword([]byte(password), s.options.BcryptCost)
		return err
	}); err != nil {
		return domain.TokenPair{}, err
	}
	return s.tokenTransaction(ctx, func(txCtx context.Context) (domain.TokenPair, error) {
		user, err := s.repo.CreateUser(txCtx, login, string(hash))
		if err != nil {
			return domain.TokenPair{}, err
		}
		return s.newLogin(txCtx, user, device)
	})
}

func (s *AuthService) LoginUser(ctx context.Context, login, password, rawDevice string) (domain.TokenPair, error) {
	login, device, err := validateCredentials(login, password, rawDevice)
	if err != nil {
		return domain.TokenPair{}, err
	}
	user, err := s.repo.FindUser(ctx, login)
	missing := errors.Is(err, domain.ErrUserNotFound)
	if err != nil && !missing {
		return domain.TokenPair{}, err
	}
	hash := []byte(user.PasswordHash)
	if missing {
		hash = s.dummyHash
	}
	if err := s.withBcrypt(ctx, func() error {
		return bcrypt.CompareHashAndPassword(hash, []byte(password))
	}); err != nil {
		if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
			return domain.TokenPair{}, domain.ErrUnauthenticated
		}
		return domain.TokenPair{}, err
	}
	if missing {
		return domain.TokenPair{}, domain.ErrUnauthenticated
	}
	return s.tokenTransaction(ctx, func(txCtx context.Context) (domain.TokenPair, error) {
		if err := s.repo.LockUser(txCtx, user.ID); err != nil {
			return domain.TokenPair{}, authLookupError(err)
		}
		if err := s.repo.DeleteDeviceRefresh(txCtx, user.ID, device); err != nil {
			return domain.TokenPair{}, err
		}
		return s.newLogin(txCtx, user.ID, device)
	})
}

func (s *AuthService) RefreshTokens(ctx context.Context, raw, rawDevice string) (domain.TokenPair, error) {
	device, err := validateDevice(rawDevice)
	if err != nil {
		return domain.TokenPair{}, err
	}
	if len(raw) != 43 {
		return domain.TokenPair{}, domain.ErrUnauthenticated
	}
	if b, err := base64.RawURLEncoding.Strict().DecodeString(raw); err != nil || len(b) != 32 {
		return domain.TokenPair{}, domain.ErrUnauthenticated
	}
	var grace bool
	pair, err := s.tokenTransaction(ctx, func(txCtx context.Context) (domain.TokenPair, error) {
		user, err := s.repo.FindRefreshUser(txCtx, raw, device)
		if err != nil {
			return domain.TokenPair{}, authLookupError(err)
		}
		if err := s.repo.LockUser(txCtx, user); err != nil {
			return domain.TokenPair{}, authLookupError(err)
		}
		old, err := s.repo.LockRefresh(txCtx, raw, user, device)
		if err != nil {
			return domain.TokenPair{}, authLookupError(err)
		}
		now, err := s.repo.Clock(txCtx)
		if err != nil {
			return domain.TokenPair{}, err
		}
		if !now.Before(old.ExpiresAt) {
			return domain.TokenPair{}, domain.ErrUnauthenticated
		}
		if old.UsedAt == nil {
			if err := s.repo.UseRefresh(txCtx, old.ID, now); err != nil {
				return domain.TokenPair{}, err
			}
			return s.issuePair(txCtx, user, device, old.LoginID, now)
		}
		if !now.Before(old.UsedAt.Add(s.options.Grace)) {
			return domain.TokenPair{}, domain.ErrUnauthenticated
		}
		active, err := s.repo.CurrentRefresh(txCtx, user, device, old.LoginID, now)
		if err != nil {
			return domain.TokenPair{}, authLookupError(err)
		}
		grace = true
		return s.withAccess(user, device, old.LoginID, active)
	})
	if err == nil {
		event := "refresh_rotated"
		if grace {
			event = "refresh_grace_reused"
		}
		s.options.Logger.InfoContext(ctx, event, "request_id", domain.RequestID(ctx))
	}
	return pair, err
}

func (s *AuthService) LogoutUser(ctx context.Context, p domain.Principal, rawDevice string) error {
	device, err := validateDevice(rawDevice)
	if err != nil {
		return err
	}
	if p.UserIdentifyString != device {
		return domain.ErrDeviceForbidden
	}
	if err := s.tx.WithinTransaction(ctx, func(txCtx context.Context) error {
		if err := s.repo.LockUser(txCtx, p.UserID); err != nil {
			if errors.Is(err, domain.ErrUserNotFound) {
				return nil
			}
			return err
		}
		return s.repo.DeleteLoginRefresh(txCtx, p.UserID, device, p.LoginID)
	}); err != nil {
		return err
	}
	if err := s.stop.Revoke(ctx, p.AccessTokenID, p.AccessExpiresAt); err != nil {
		s.options.Logger.WarnContext(ctx, "logout_redis_unconfirmed_after_commit", "request_id", domain.RequestID(ctx))
		return domain.ErrUnavailable
	}
	return nil
}

func authLookupError(err error) error {
	if errors.Is(err, domain.ErrUserNotFound) || errors.Is(err, domain.ErrRefreshNotFound) {
		return domain.ErrUnauthenticated
	}
	return err
}

func (s *AuthService) tokenTransaction(ctx context.Context, fn func(context.Context) (domain.TokenPair, error)) (domain.TokenPair, error) {
	var pair domain.TokenPair
	if err := s.tx.WithinTransaction(ctx, func(txCtx context.Context) error {
		var err error
		pair, err = fn(txCtx)
		return err
	}); err != nil {
		return domain.TokenPair{}, err
	}
	return pair, nil
}

func (s *AuthService) newLogin(ctx context.Context, user, device uuid.UUID) (domain.TokenPair, error) {
	loginID, err := uuid.NewRandom()
	if err != nil {
		return domain.TokenPair{}, fmt.Errorf("generate login ID: %w", err)
	}
	now, err := s.repo.Clock(ctx)
	if err != nil {
		return domain.TokenPair{}, err
	}
	return s.issuePair(ctx, user, device, loginID, now)
}

func (s *AuthService) issuePair(ctx context.Context, user, device, loginID uuid.UUID, now time.Time) (domain.TokenPair, error) {
	refresh, err := s.tokens.GenerateRefreshToken()
	if err != nil {
		return domain.TokenPair{}, err
	}
	if err := s.repo.InsertRefresh(ctx, domain.RefreshToken{
		UserID: user, LoginID: loginID, UserIdentifyString: device, Value: refresh, ExpiresAt: now.Add(s.options.RefreshTTL),
	}); err != nil {
		return domain.TokenPair{}, err
	}
	return s.withAccess(user, device, loginID, refresh)
}

func (s *AuthService) withAccess(user, device, loginID uuid.UUID, refresh string) (domain.TokenPair, error) {
	access, err := s.tokens.IssueAccess(user, device, loginID)
	if err != nil {
		return domain.TokenPair{}, err
	}
	return domain.TokenPair{AccessToken: access, RefreshToken: refresh}, nil
}
