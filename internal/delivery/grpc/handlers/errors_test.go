package handlers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"myposts/internal/domain"
)

func TestServiceErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code codes.Code
	}{
		{domain.ErrInvalidArgument, codes.InvalidArgument},
		{domain.ErrUnauthenticated, codes.Unauthenticated},
		{domain.ErrUserNotFound, codes.Unauthenticated},
		{domain.ErrRefreshNotFound, codes.Unauthenticated},
		{domain.ErrAccessExpired, codes.Unauthenticated}, // not verified by the interceptor
		{domain.ErrPostForbidden, codes.PermissionDenied},
		{domain.ErrDeviceForbidden, codes.PermissionDenied},
		{domain.ErrPostNotFound, codes.NotFound},
		{domain.ErrLoginAlreadyExists, codes.AlreadyExists},
		{domain.ErrResourceExhausted, codes.ResourceExhausted},
		{domain.ErrUnavailable, codes.Unavailable},
		{context.DeadlineExceeded, codes.DeadlineExceeded},
		{context.Canceled, codes.Canceled},
		{errors.New("unexpected"), codes.Internal},
		{status.Error(codes.PermissionDenied, "unexpected status"), codes.Internal},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			got := status.Convert(serviceError(fmt.Errorf("private details from database: %w", tc.err)))
			if got.Code() != tc.code || strings.Contains(got.Message(), "private details") || len(got.Details()) != 0 {
				t.Fatalf("got %v, want %s without private diagnostics or details", got, tc.code)
			}
			if tc.code == codes.Unauthenticated && got.Message() != status.Convert(serviceError(domain.ErrUnauthenticated)).Message() {
				t.Fatalf("credential failures must not be distinguishable: %v", got)
			}
		})
	}
}
