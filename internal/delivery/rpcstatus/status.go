// Package rpcstatus owns client-safe status messages shared by both transports.
package rpcstatus

import (
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"myposts/internal/domain"
)

const (
	AccessExpired = "ACCESS_TOKEN_EXPIRED"
	AccessRevoked = "ACCESS_TOKEN_REVOKED"
)

func New(code codes.Code) *status.Status {
	var message string
	switch code {
	case codes.InvalidArgument:
		message = "invalid argument"
	case codes.Unauthenticated:
		message = "invalid credentials or token"
	case codes.PermissionDenied:
		message = "permission denied"
	case codes.NotFound:
		message = "not found"
	case codes.AlreadyExists:
		message = "login already exists"
	case codes.ResourceExhausted:
		message = "resource exhausted"
	case codes.Unavailable:
		message = "service unavailable"
	case codes.DeadlineExceeded:
		message = "deadline exceeded"
	case codes.Canceled:
		message = "request canceled"
	case codes.Unimplemented:
		message = "method not supported"
	default:
		code, message = codes.Internal, "internal error"
	}
	return status.New(code, message)
}

func AccessError(reason string) *status.Status {
	st := New(codes.Unauthenticated)
	if reason == AccessExpired || reason == AccessRevoked {
		if detailed, err := st.WithDetails(&errdetails.ErrorInfo{Domain: domain.Issuer, Reason: reason}); err == nil {
			return detailed
		}
	}
	return st
}
