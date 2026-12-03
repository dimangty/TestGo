package domain

import "errors"

var (
	ErrInvalidArgument    = errors.New("invalid argument")
	ErrUnauthenticated    = errors.New("invalid credentials or token")
	ErrAccessExpired      = errors.New("access token expired")
	ErrLoginAlreadyExists = errors.New("login already exists")
	ErrUserNotFound       = errors.New("user not found")
	ErrRefreshNotFound    = errors.New("refresh not found")
	ErrPostNotFound       = errors.New("post not found")
	ErrPostForbidden      = errors.New("post modification forbidden")
	ErrDeviceForbidden    = errors.New("logout device mismatch")
	ErrResourceExhausted  = errors.New("too many requests")
	ErrUnavailable        = errors.New("dependency unavailable")
)
