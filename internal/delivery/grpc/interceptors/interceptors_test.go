package interceptors_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"myposts/internal/delivery/grpc/interceptors"
	"myposts/internal/domain"
	"myposts/pkg/myposts/auth"
)

type verifierFunc func(string) (domain.Principal, error)

func (f verifierFunc) VerifyAccess(token string) (domain.Principal, error) { return f(token) }

type stopFunc func(context.Context, uuid.UUID) (bool, error)

func (f stopFunc) Contains(ctx context.Context, id uuid.UUID) (bool, error) { return f(ctx, id) }
func (stopFunc) Revoke(context.Context, uuid.UUID, time.Time) error         { panic("unexpected Revoke") }

func TestAuthAllowlistUsesExactFullMethodNames(t *testing.T) {
	intercept := interceptors.Auth(nil, nil, nil)
	for method, want := range map[string]codes.Code{
		auth.AuthService_Register_FullMethodName: codes.OK,
		auth.AuthService_Login_FullMethodName:    codes.OK,
		auth.AuthService_Refresh_FullMethodName:  codes.OK,
		healthpb.Health_Check_FullMethodName:     codes.OK,
		healthpb.Health_List_FullMethodName:      codes.Unauthenticated,
		auth.AuthService_Logout_FullMethodName:   codes.Unauthenticated,
		"/other.Service/Register":                codes.Unauthenticated,
	} {
		_, err := intercept(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
			return nil, nil
		})
		if status.Code(err) != want {
			t.Errorf("%s: got %v, want %s", method, err, want)
		}
	}
}

func TestAuthBearerAndStopList(t *testing.T) {
	principal := domain.Principal{UserID: uuid.New(), AccessTokenID: uuid.New()}
	for _, tc := range []struct {
		name, reason string
		header       []string
		code         codes.Code
		verifyErr    error
		stopped      bool
		stopErr      error
	}{
		{name: "absent", code: codes.Unauthenticated},
		{name: "duplicate", header: []string{"Bearer jwt", "Bearer jwt"}, code: codes.Unauthenticated},
		{name: "combined", header: []string{"Bearer jwt,Bearer jwt"}, code: codes.Unauthenticated},
		{name: "wrong scheme", header: []string{"Basic jwt"}, code: codes.Unauthenticated},
		{name: "extra segment", header: []string{"Bearer jwt extra"}, code: codes.Unauthenticated},
		{name: "invalid character", header: []string{"Bearer jwt!"}, code: codes.Unauthenticated},
		{name: "empty token", header: []string{"Bearer "}, code: codes.Unauthenticated},
		{name: "valid", header: []string{"bEaReR  jwt"}, code: codes.OK},
		{name: "bad signature", header: []string{"Bearer jwt"}, verifyErr: errors.New("sensitive diagnostics"), code: codes.Unauthenticated},
		{name: "expired", header: []string{"Bearer jwt"}, verifyErr: fmt.Errorf("sensitive diagnostics: %w", domain.ErrAccessExpired), code: codes.Unauthenticated, reason: "ACCESS_TOKEN_EXPIRED"},
		{name: "revoked", header: []string{"Bearer jwt"}, stopped: true, code: codes.Unauthenticated, reason: "ACCESS_TOKEN_REVOKED"},
		{name: "redis outage", header: []string{"Bearer jwt"}, stopErr: errors.New("sensitive diagnostics"), code: codes.Unavailable},
		{name: "redis deadline", header: []string{"Bearer jwt"}, stopErr: fmt.Errorf("sensitive diagnostics: %w", context.DeadlineExceeded), code: codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verified, checked, called := false, false, false
			verifier := verifierFunc(func(token string) (domain.Principal, error) {
				verified = true
				if token != "jwt" {
					t.Errorf("malformed header reached verifier: %q", token)
				}
				return principal, tc.verifyErr
			})
			stop := stopFunc(func(ctx context.Context, id uuid.UUID) (bool, error) {
				checked = true
				if !verified || tc.verifyErr != nil || id != principal.AccessTokenID {
					t.Errorf("unexpected stop-list lookup: %s", id)
				}
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 500*time.Millisecond {
					t.Errorf("missing Redis time budget: %v", deadline)
				}
				return tc.stopped, tc.stopErr
			})
			var logs bytes.Buffer
			intercept := interceptors.Auth(verifier, stop, slog.New(slog.NewTextHandler(&logs, nil)))
			ctx := metadata.NewIncomingContext(context.Background(), metadata.MD{"authorization": tc.header})
			_, err := intercept(ctx, nil, &grpc.UnaryServerInfo{FullMethod: auth.AuthService_Logout_FullMethodName}, func(ctx context.Context, _ any) (any, error) {
				called = true
				if p, ok := domain.GetPrincipal(ctx); !ok || p != principal {
					t.Errorf("wrong principal: %v", p)
				}
				return nil, nil
			})
			wantVerify := tc.code == codes.OK || tc.verifyErr != nil || tc.stopped || tc.stopErr != nil
			if verified != wantVerify || checked != (wantVerify && tc.verifyErr == nil) || called != (tc.code == codes.OK) {
				t.Fatalf("unexpected call path: verified=%v checked=%v called=%v", verified, checked, called)
			}
			st := status.Convert(err)
			if st.Code() != tc.code || strings.Contains(st.Message()+logs.String(), "sensitive diagnostics") {
				t.Fatalf("got %v, want %s and no raw diagnostics", err, tc.code)
			}
			if tc.stopErr != nil && !strings.Contains(logs.String(), "stoplist") {
				t.Errorf("stop-list failure was not logged")
			}
			if tc.reason == "" {
				if len(st.Details()) != 0 {
					t.Fatalf("unexpected status details: %v", st.Details())
				}
				return
			}
			details := st.Details()
			if len(details) != 1 {
				t.Fatalf("got %v, want one ErrorInfo", details)
			}
			if d, ok := details[0].(*errdetails.ErrorInfo); !ok || d.Domain != "myposts" || d.Reason != tc.reason || len(d.Metadata) != 0 {
				t.Fatalf("wrong ErrorInfo: %v", details[0])
			}
		})
	}
}

func TestLoggingPropagatesSafeRequestIDAndHonorsDeadline(t *testing.T) {
	const supplied = "eda9c17d-91cb-4789-bd94-4fd2b3535205"
	for _, tc := range []struct {
		name   string
		ids    []string
		budget time.Duration
	}{
		{"short parent", []string{supplied}, time.Second},
		{"caps long parent", nil, time.Minute},
		{"unsafe ID", []string{"private-value\n"}, time.Minute},
		{"duplicate ID", []string{supplied, supplied}, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tc.budget)
			defer cancel()
			ctx = metadata.NewIncomingContext(ctx, metadata.MD{"x-request-id": tc.ids, "authorization": {"private-value"}})
			var buf bytes.Buffer
			method := auth.AuthService_Login_FullMethodName
			var id string
			returned := status.Error(codes.Unavailable, "private-value")
			_, err := interceptors.Logging(slog.New(slog.NewTextHandler(&buf, nil)))(ctx, "private-value", &grpc.UnaryServerInfo{FullMethod: method}, func(ctx context.Context, _ any) (any, error) {
				id = domain.RequestID(ctx)
				_, parseErr := uuid.Parse(id)
				if parseErr != nil || (id == supplied) != (tc.name == "short parent") {
					t.Errorf("unexpected request ID: %q", id)
				}
				d, ok := ctx.Deadline()
				if !ok || time.Until(d) > min(tc.budget, 5*time.Second) {
					t.Errorf("unexpected deadline: %v", d)
				}
				return nil, returned
			})
			if err != returned || !strings.Contains(buf.String(), method) || !strings.Contains(buf.String(), id) || !strings.Contains(buf.String(), "Unavailable") || strings.Contains(buf.String(), "private-value") {
				t.Fatalf("got error %v, log %s", err, buf.String())
			}
		})
	}
}
