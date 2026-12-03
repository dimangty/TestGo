package http_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"myposts/internal/delivery/grpc/handlers"
	"myposts/internal/delivery/grpc/interceptors"
	httpdelivery "myposts/internal/delivery/http"
	"myposts/internal/domain"
	"myposts/pkg/myposts/auth"
	"myposts/pkg/myposts/posts"
)

var actor = uuid.MustParse("3d13afd5-c616-4dc8-96e0-597a78b58a2a")

const (
	postID = "b6b54118-8bc5-4b6e-8bea-6f888c905382"
	device = "b72329b5-3961-4e65-b9d2-abc57d008dd1"
)

type tokenVerifier struct{}

func (tokenVerifier) VerifyAccess(token string) (domain.Principal, error) {
	switch token {
	case "valid", "revoked":
		id := actor
		if token == "revoked" {
			id = uuid.Nil
		}
		return domain.Principal{UserID: actor, AccessTokenID: id, UserIdentifyString: uuid.MustParse(device)}, nil
	case "expired":
		return domain.Principal{}, domain.ErrAccessExpired
	default:
		return domain.Principal{}, domain.ErrUnauthenticated
	}
}

type stopList struct{}

func (stopList) Contains(_ context.Context, id uuid.UUID) (bool, error) { return id == uuid.Nil, nil }
func (stopList) Revoke(context.Context, uuid.UUID, time.Time) error     { panic("unexpected Revoke") }

type authService struct{}

func (authService) CreateUser(_ context.Context, login, password, dev string) (domain.TokenPair, error) {
	if login != "test_login" || password != "test_password" || dev != device {
		return domain.TokenPair{}, domain.ErrInvalidArgument
	}
	return domain.TokenPair{AccessToken: "valid", RefreshToken: "refresh"}, nil
}

func (s authService) LoginUser(ctx context.Context, login, password, dev string) (domain.TokenPair, error) {
	return s.CreateUser(ctx, login, password, dev)
}

func (authService) RefreshTokens(context.Context, string, string) (domain.TokenPair, error) {
	return domain.TokenPair{}, domain.ErrUnauthenticated
}

func (authService) LogoutUser(_ context.Context, principal domain.Principal, dev string) error {
	if principal.UserID != actor || principal.UserIdentifyString.String() != dev {
		return domain.ErrDeviceForbidden
	}
	return nil
}

type postService struct{ creates atomic.Int32 }

func (*postService) ListPosts(_ context.Context, caller uuid.UUID, pageSize *int32, cursor string) ([]domain.PostSummary, string, error) {
	if (pageSize != nil && *pageSize == 0) || cursor != "" {
		return nil, "", domain.ErrInvalidArgument
	}
	if caller != actor {
		return nil, "", domain.ErrUnauthenticated
	}
	return nil, "", nil
}

func (*postService) GetPost(_ context.Context, caller uuid.UUID, id string) (domain.Post, error) {
	if id != postID || caller != actor {
		return domain.Post{}, domain.ErrPostNotFound
	}
	tm := time.Date(2026, 12, 3, 1, 2, 3, 0, time.UTC)
	return domain.Post{PostSummary: domain.PostSummary{
		ID: uuid.MustParse(postID), AuthorID: uuid.MustParse(device), AuthorLogin: "other",
		Title: "title", CreatedAt: tm, UpdatedAt: tm,
	}, Body: "body"}, nil
}

func (s *postService) CreatePost(_ context.Context, caller uuid.UUID, title, body string) error {
	s.creates.Add(1)
	if caller != actor || title != "title" || body != strings.Repeat("😀", 50_000) {
		return domain.ErrInvalidArgument
	}
	return nil
}

func (*postService) UpdatePost(_ context.Context, caller uuid.UUID, id string, patch domain.PostPatch) error {
	if id != postID || caller != actor || patch.Title == nil || patch.Body != nil {
		return domain.ErrInvalidArgument
	}
	if *patch.Title != "updated" {
		return domain.ErrInvalidArgument
	}
	return nil
}

func (*postService) DeletePost(context.Context, uuid.UUID, string) error {
	return domain.ErrPostForbidden
}

type call struct {
	method, id string
	md         metadata.MD
}

type fixture struct {
	http   http.Handler
	conn   *grpc.ClientConn
	health *health.Server
	posts  *postService
	calls  chan call
}

func startGateway(t *testing.T, pg, redis func(context.Context) error) fixture {
	t.Helper()
	calls := make(chan call, 32)
	observe := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		calls <- call{info.FullMethod, domain.RequestID(ctx), md}
		return next(ctx, req)
	}
	listener := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(512<<10), grpc.ChainUnaryInterceptor(
		interceptors.Logging(nil), observe, interceptors.Auth(tokenVerifier{}, stopList{}, nil),
	))
	healthSrv := health.NewServer()
	healthpb.RegisterHealthServer(srv, healthSrv)
	ps := new(postService)
	auth.RegisterAuthServiceServer(srv, handlers.NewAuthHandler(authService{}))
	posts.RegisterPostsServiceServer(srv, handlers.NewPostHandler(ps))
	go srv.Serve(listener)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	h, err := httpdelivery.NewGateway(t.Context(), conn, pg, redis)
	if err != nil {
		t.Fatal(err)
	}
	return fixture{h, conn, healthSrv, ps, calls}
}

func pingOK(context.Context) error { return nil }

func (f fixture) request(t *testing.T, method, path, bearer, body string, headers map[string][]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	for key, values := range headers {
		for _, value := range values {
			r.Header.Add(key, value)
		}
	}
	w := httptest.NewRecorder()
	f.http.ServeHTTP(w, r)
	if strings.HasPrefix(path, "/v1/") && w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%s %s: missing no-store", method, path)
	}
	return w
}

func expectHTTP(t *testing.T, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("HTTP %d: %s; want %d", w.Code, w.Body.String(), code)
	}
}

func (f fixture) nextRPC(t *testing.T) call {
	t.Helper()
	select {
	case c := <-f.calls:
		return c
	default:
		t.Fatal("request did not pass through the gRPC interceptor")
		return call{}
	}
}

func TestGatewayStripsUntrustedMetadataAndCorrelatesRequest(t *testing.T) {
	f := startGateway(t, pingOK, pingOK)
	const spoof = "51910d09-e41d-48d2-b739-bd93a2038960"
	heads := map[string][]string{
		"Grpc-Metadata-Authorization": {"Bearer revoked"}, "Grpc-Metadata-Custom": {"private"},
		"Grpc-Timeout": {"invalid"}, "X-Request-ID": {spoof}, "X-Forwarded-For": {"192.0.2.1"},
		"X-Forwarded-Host": {"spoof.example"}, "X-Forwarded-Proto": {"private"}, "Cookie": {"private"},
	}
	w := f.request(t, "GET", "/v1/posts", "valid", "", heads)
	expectHTTP(t, w, 200)
	got := f.nextRPC(t)
	values := got.md.Get("authorization")
	if got.method != posts.PostsService_ListPosts_FullMethodName || len(values) != 1 || values[0] != "Bearer valid" {
		t.Fatalf("wrong method or authorization metadata: %v", got)
	}
	for _, key := range []string{"custom", "x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "grpcgateway-cookie"} {
		if len(got.md.Get(key)) != 0 {
			t.Errorf("unexpected metadata for %s: %v", key, got.md.Get(key))
		}
	}
	id := w.Header().Get("X-Request-ID")
	if _, err := uuid.Parse(id); err != nil || id == spoof || got.id != id {
		t.Fatalf("wrong correlation: HTTP %q, RPC %q", id, got.id)
	}
	heads["Grpc-Metadata-Authorization"] = []string{"Bearer valid"}
	expectHTTP(t, f.request(t, "GET", "/v1/posts", "", "", heads), 401)
}

func TestHTTPAndNativeAuthorization(t *testing.T) {
	f := startGateway(t, pingOK, pingOK)
	for _, tc := range []struct {
		name, reason string
		values       []string
	}{
		{"duplicate", "", []string{"Bearer valid", "Bearer valid"}},
		{"combined", "", []string{"Bearer valid, Bearer valid"}},
		{"non-ASCII bearer", "", []string{"Bearer 💡"}},
		{"expired", "ACCESS_TOKEN_EXPIRED", []string{"Bearer expired"}},
		{"revoked", "ACCESS_TOKEN_REVOKED", []string{"Bearer revoked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := f.request(t, "GET", "/v1/posts", "", "", map[string][]string{"Authorization": tc.values})
			expectHTTP(t, w, 401)
			assertHTTPError(t, w, codes.Unauthenticated, tc.reason)
			if tc.name == "non-ASCII bearer" { // native transport cannot encode this header
				return
			}
			ctx := metadata.NewOutgoingContext(t.Context(), metadata.MD{"authorization": tc.values})
			_, err := posts.NewPostsServiceClient(f.conn).ListPosts(ctx, &posts.ListPostsRequest{})
			st := status.Convert(err)
			if st.Code() != codes.Unauthenticated {
				t.Fatal(err)
			}
			if tc.reason == "" && len(st.Details()) == 0 {
				return
			}
			if len(st.Details()) != 1 {
				t.Fatalf("wrong gRPC details: %v", st.Details())
			}
			if d, ok := st.Details()[0].(*errdetails.ErrorInfo); !ok || d.Domain != "myposts" || d.Reason != tc.reason {
				t.Fatalf("wrong gRPC detail: %v", st.Details())
			}
		})
	}
}

func assertHTTPError(t *testing.T, w *httptest.ResponseRecorder, code codes.Code, reason string) {
	t.Helper()
	var result struct {
		Code    codes.Code
		Message string
		Details []struct {
			Type   string `json:"@type"`
			Domain string
			Reason string
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Code != code || result.Message == "" {
		t.Fatalf("wrong error status: %s (%v)", w.Body.String(), err)
	}
	if reason == "" && len(result.Details) == 0 {
		return
	}
	if len(result.Details) != 1 || result.Details[0].Type != "type.googleapis.com/google.rpc.ErrorInfo" ||
		result.Details[0].Domain != "myposts" || result.Details[0].Reason != reason {
		t.Fatalf("wrong error details: %s", w.Body.String())
	}
}

func TestGatewayAuthRoutes(t *testing.T) {
	f := startGateway(t, pingOK, pingOK)
	login := `{"login":"test_login","password":"test_password","user_identify_string":"` + device + `"}`
	for _, path := range []string{"/v1/auth/register", "/v1/auth/login"} {
		w := f.request(t, "POST", path, "", login, nil)
		expectHTTP(t, w, 200)
		var tokens map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &tokens); err != nil || len(tokens) != 2 || tokens["access_token"] != "valid" || tokens["refresh_token"] != "refresh" {
			t.Fatalf("wrong token pair encoding: %s", w.Body.String())
		}
	}
	w := f.request(t, "POST", "/v1/auth/refresh", "expired", `{"refresh_token":"old","user_identify_string":"`+device+`"}`, nil)
	expectHTTP(t, w, 401)
	assertHTTPError(t, w, codes.Unauthenticated, "")
	w = f.request(t, "POST", "/v1/auth/logout", "valid", `{"user_identify_string":"`+device+`"}`, nil)
	expectHTTP(t, w, 200)
	if strings.TrimSpace(w.Body.String()) != "{}" {
		t.Fatalf("wrong logout encoding: %s", w.Body.String())
	}
}

func TestGatewayPostJSONContract(t *testing.T) {
	f := startGateway(t, pingOK, pingOK)
	w := f.request(t, "GET", "/v1/posts", "valid", "", nil)
	expectHTTP(t, w, 200)
	var list map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || string(list["items"]) != "[]" || string(list["next_cursor"]) != `""` {
		t.Fatalf("wrong empty list: %s", w.Body.String())
	}
	expectHTTP(t, f.request(t, "GET", "/v1/posts?page_size=0", "valid", "", nil), 400)
	const path = "/v1/posts/" + postID
	w = f.request(t, "GET", path, "valid", "", nil)
	expectHTTP(t, w, 200)
	var result struct{ Post map[string]json.RawMessage }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || string(result.Post["is_mine"]) != "false" ||
		string(result.Post["created_at"]) != `"2026-12-03T01:02:03Z"` || string(result.Post["body"]) != `"body"` ||
		string(result.Post["author_id"]) != `"`+device+`"` || string(result.Post["id"]) != `"`+postID+`"` {
		t.Fatalf("wrong post encoding: %s", w.Body.String())
	}
	for body, want := range map[string]int{
		`{"title":"updated"}`:             200,
		`{"title":"updated","body":null}`: 200,
		`{"title":""}`:                    400,
		`{"title":null}`:                  400,
		`{}`:                              400,
		`{"title":"updated","private_input":"text"}`:    400,
		`{"title":"updated"} {"title":"private_input"}`: 400,
	} {
		t.Run(body, func(t *testing.T) {
			w := f.request(t, "PATCH", path, "valid", body, nil)
			expectHTTP(t, w, want)
			if want == 400 {
				assertHTTPError(t, w, codes.InvalidArgument, "")
				if strings.Contains(w.Body.String(), "private_input") {
					t.Fatalf("parser exposed private input: %s", w.Body.String())
				}
			}
		})
	}
	expectHTTP(t, f.request(t, "DELETE", path, "valid", "", nil), 403)
}

func TestGatewayRejectsNonUTF8Cursor(t *testing.T) {
	f := startGateway(t, pingOK, pingOK)
	w := f.request(t, "GET", "/v1/posts?next_cursor=%FF", "valid", "", nil)
	expectHTTP(t, w, 400)
	assertHTTPError(t, w, codes.InvalidArgument, "")
}

func TestGatewayHTTPBodyLimitPrecedesRPC(t *testing.T) {
	f := startGateway(t, pingOK, pingOK)
	const prefix = `{"title":"title","body":"`
	const suffix = `"}`
	valid := prefix + strings.Repeat(`\ud83d\ude00`, 50_000) + suffix
	expectHTTP(t, f.request(t, "POST", "/v1/posts", "valid", valid, nil), 200)
	expectHTTP(t, f.request(t, "POST", "/v1/posts", "valid", valid+strings.Repeat(" ", (1<<20)-len(valid)), nil), 200)
	oversize := valid + strings.Repeat(" ", (1<<20)-len(valid)+1)
	expectHTTP(t, f.request(t, "POST", "/v1/posts", "valid", oversize, nil), 413)

	server := httptest.NewServer(f.http)
	t.Cleanup(server.Close)
	req, err := http.NewRequestWithContext(t.Context(), "POST", server.URL+"/v1/posts", io.NopCloser(strings.NewReader(oversize)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer valid")
	req.Header.Set("Content-Type", "application/json")
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 413 || res.Header.Get("Cache-Control") != "no-store" || f.posts.creates.Load() != 2 {
		t.Fatalf("chunked oversize request: got HTTP %d, cache=%s, %d total CreatePost calls", res.StatusCode, res.Header.Get("Cache-Control"), f.posts.creates.Load())
	}
}

func TestGatewayDoesNotRouteMethodOverridesOrPostToGetFallback(t *testing.T) {
	f := startGateway(t, pingOK, pingOK)
	headers := map[string][]string{"Content-Type": {"application/x-www-form-urlencoded"}}
	expectHTTP(t, f.request(t, "POST", "/v1/posts/"+postID, "valid", "", headers), 405)
	headers["X-HTTP-Method-Override"] = []string{"DELETE"}
	expectHTTP(t, f.request(t, "POST", "/v1/posts/"+postID, "valid", "", headers), 400)
	select {
	case got := <-f.calls:
		t.Fatalf("unexpected dispatch to %s", got.method)
	default:
	}
}

func TestGatewayHealthAndReadiness(t *testing.T) {
	var failRedis, checkedPG, checkedRedis bool
	check := func(ctx context.Context) {
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > time.Second {
			t.Errorf("missing short readiness budget: %v", d)
		}
	}
	f := startGateway(t, func(ctx context.Context) error {
		check(ctx)
		checkedPG = true
		return nil
	}, func(ctx context.Context) error {
		check(ctx)
		checkedRedis = true
		if failRedis {
			return errors.New("private redis address")
		}
		return nil
	})
	expectHTTP(t, f.request(t, "GET", "/healthz", "", "", nil), 200)
	if checkedPG || checkedRedis || len(f.calls) != 0 {
		t.Fatal("liveness must not check dependencies")
	}
	expectHTTP(t, f.request(t, "GET", "/readyz", "", "", nil), 200)
	if !checkedPG || !checkedRedis || f.nextRPC(t).method != healthpb.Health_Check_FullMethodName {
		t.Fatal("readiness did not check all dependencies")
	}
	f.health.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	expectHTTP(t, f.request(t, "GET", "/readyz", "", "", nil), 503)
	f.health.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	failRedis = true
	w := f.request(t, "GET", "/readyz", "", "", nil)
	expectHTTP(t, w, 503)
	if strings.Contains(w.Body.String(), "private redis address") {
		t.Fatal("readiness leaked dependency details")
	}
}
