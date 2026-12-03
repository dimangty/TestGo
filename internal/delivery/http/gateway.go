package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"myposts/internal/domain"
	"myposts/pkg/myposts/auth"
	"myposts/pkg/myposts/posts"
)

const (
	maxBodyBytes    = 1 << 20
	requestIDHeader = "X-Request-ID"
	requestIDKey    = "x-request-id"
)

func NewGateway(ctx context.Context, conn *grpc.ClientConn, pgPing, redisPing func(context.Context) error) (http.Handler, error) {
	if conn == nil {
		return nil, errors.New("gateway requires a gRPC connection")
	}
	mux := runtime.NewServeMux(
		runtime.WithMarshalerOption(runtime.MIMEWildcard, strictJSON{&runtime.JSONPb{
			MarshalOptions:   protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true},
			UnmarshalOptions: protojson.UnmarshalOptions{DiscardUnknown: false},
		}}),
		runtime.WithIncomingHeaderMatcher(func(key string) (string, bool) {
			// grpc-gateway forwards Authorization itself. Do not match it twice.
			return requestIDKey, strings.EqualFold(key, requestIDHeader)
		}),
		runtime.WithOutgoingHeaderMatcher(dropHeader),
		runtime.WithOutgoingTrailerMatcher(dropHeader),
		runtime.WithDisablePathLengthFallback(),
		runtime.WithErrorHandler(safeRPCError),
		runtime.WithRoutingErrorHandler(func(_ context.Context, _ *runtime.ServeMux, _ runtime.Marshaler, w http.ResponseWriter, _ *http.Request, code int) {
			http.Error(w, http.StatusText(code), code)
		}),
	)
	if err := auth.RegisterAuthServiceHandler(ctx, mux, conn); err != nil {
		return nil, fmt.Errorf("register auth gateway: %w", err)
	}
	if err := posts.RegisterPostsServiceHandler(ctx, mux, conn); err != nil {
		return nil, fmt.Errorf("register posts gateway: %w", err)
	}
	health := healthpb.NewHealthClient(conn)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The local listener may be reached without HAProxy. Never trust its
		// callers to supply the ID or the client IP; HAProxy limits by TCP peer.
		id := uuid.NewString()
		w.Header().Set(requestIDHeader, id)
		w.Header().Set("Cache-Control", "no-store")
		if r.ContentLength > maxBodyBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		var body []byte
		if r.Body != nil {
			limited := http.MaxBytesReader(w, r.Body, maxBodyBytes)
			defer limited.Close()
			var err error
			body, err = io.ReadAll(limited)
			if err != nil {
				var limitErr *http.MaxBytesError
				if errors.As(err, &limitErr) {
					http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				} else {
					http.Error(w, "could not read request body", http.StatusBadRequest)
				}
				return
			}
		}

		ctx := domain.WithRequestID(r.Context(), id)
		switch r.URL.Path {
		case "/healthz", "/readyz":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Path == "/readyz" && !ready(ctx, health, pgPing, redisPing) {
				http.Error(w, "not ready", http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		if len(r.Header.Values("X-HTTP-Method-Override")) != 0 {
			http.Error(w, "method overrides are not supported", http.StatusBadRequest)
			return
		}
		if !validURLStrings(r.URL) {
			safeRPCError(ctx, mux, nil, w, r, status.Error(codes.InvalidArgument, "invalid request target"))
			return
		}

		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		rpcReq := r.WithContext(ctx)
		rpcReq.Body = io.NopCloser(bytes.NewReader(body))
		rpcReq.Header = gatewayHeaders(r.Header, id)
		// grpc-gateway synthesizes x-forwarded-host/for even with a deny-by-default
		// header matcher. Clear the two fallback sources on this private copy.
		rpcReq.Host, rpcReq.RemoteAddr = "", ""
		mux.ServeHTTP(w, rpcReq)
	}), nil
}

func dropHeader(string) (string, bool) { return "", false }

// Protobuf strings must be valid UTF-8, even when supplied as percent-encoded
// URL fields. Reject these before the local gRPC client tries to marshal them.
func validURLStrings(u *url.URL) bool {
	if !utf8.ValidString(u.Path) {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	for key, values := range query {
		if !utf8.ValidString(key) {
			return false
		}
		for _, value := range values {
			if !utf8.ValidString(value) {
				return false
			}
		}
	}
	return true
}

func gatewayHeaders(in http.Header, id string) http.Header {
	out := make(http.Header)
	out.Set(requestIDHeader, id)
	for _, header := range []string{"Content-Type", "Accept"} {
		if values := in.Values(header); len(values) != 0 {
			out[header] = values
		}
	}
	for _, value := range in.Values("Authorization") {
		if strings.ContainsFunc(value, func(c rune) bool { return c < 0x20 || c > 0x7e }) {
			// Preserve multiplicity but have Auth reject this as a malformed
			// Bearer rather than letting gRPC reject unencodable metadata.
			value = ""
		}
		out.Add("Authorization", value)
	}
	return out
}

func ready(ctx context.Context, health healthpb.HealthClient, pgPing, redisPing func(context.Context) error) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if pgPing == nil || redisPing == nil || pgPing(ctx) != nil || redisPing(ctx) != nil {
		return false
	}
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(requestIDKey, domain.RequestID(ctx)))
	result, err := health.Check(ctx, &healthpb.HealthCheckRequest{})
	return err == nil && result.GetStatus() == healthpb.HealthCheckResponse_SERVING
}

type strictJSON struct{ *runtime.JSONPb }

func (j strictJSON) NewDecoder(r io.Reader) runtime.Decoder {
	d := runtime.DecoderWrapper{Decoder: json.NewDecoder(r), UnmarshalOptions: j.UnmarshalOptions}
	return runtime.DecoderFunc(func(dest any) error {
		if err := d.Decode(dest); err != nil {
			return err
		}
		// Generated unary bindings decode once and drain the body. Require EOF
		// ourselves so a valid first document cannot hide trailing input.
		if err := d.Decoder.Decode(new(json.RawMessage)); err != io.EOF {
			return errors.New("unexpected data after JSON body")
		}
		return nil
	})
}
