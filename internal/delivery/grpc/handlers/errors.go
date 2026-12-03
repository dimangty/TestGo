package handlers

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"

	"myposts/internal/delivery/rpcstatus"
	"myposts/internal/domain"
)

func serviceError(err error) error {
	var code codes.Code
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		code = codes.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		code = codes.DeadlineExceeded
	case errors.Is(err, domain.ErrInvalidArgument):
		code = codes.InvalidArgument
	case errors.Is(err, domain.ErrUnauthenticated), errors.Is(err, domain.ErrUserNotFound),
		errors.Is(err, domain.ErrRefreshNotFound), errors.Is(err, domain.ErrAccessExpired):
		code = codes.Unauthenticated
	case errors.Is(err, domain.ErrPostForbidden), errors.Is(err, domain.ErrDeviceForbidden):
		code = codes.PermissionDenied
	case errors.Is(err, domain.ErrPostNotFound):
		code = codes.NotFound
	case errors.Is(err, domain.ErrLoginAlreadyExists):
		code = codes.AlreadyExists
	case errors.Is(err, domain.ErrResourceExhausted):
		code = codes.ResourceExhausted
	case errors.Is(err, domain.ErrUnavailable):
		code = codes.Unavailable
	default:
		code = codes.Internal
	}
	return rpcstatus.New(code).Err()
}
