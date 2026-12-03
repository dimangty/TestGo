//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"myposts/internal/delivery/grpc/handlers"
	"myposts/internal/delivery/grpc/interceptors"
	httpdelivery "myposts/internal/delivery/http"
	"myposts/internal/domain"
	"myposts/internal/repository/postgres"
	stopredis "myposts/internal/repository/redis"
	"myposts/internal/service"
	authpb "myposts/pkg/myposts/auth"
	postspb "myposts/pkg/myposts/posts"
	"myposts/tokens"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

type transports struct {
	ctx   context.Context
	web   *httptest.Server
	auth  authpb.AuthServiceClient
	posts postspb.PostsServiceClient
}

func startTransports(t *testing.T, a *authFixture, stop domain.AccessTokenStopList) transports {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.MaxRecvMsgSize(512<<10), grpc.ChainUnaryInterceptor(
		interceptors.Logging(a.logger), interceptors.Auth(a.tokens, stop, a.logger),
	))
	authpb.RegisterAuthServiceServer(server, handlers.NewAuthHandler(a.auth))
	posts := service.NewPostService(postgres.NewPostRepository(a.pool), postgres.NewTxManager(a.pool))
	postspb.RegisterPostsServiceServer(server, handlers.NewPostHandler(posts))
	served := make(chan error, 1)
	go func() { served <- server.Serve(lis) }()
	t.Cleanup(func() {
		server.Stop()
		select {
		case err := <-served:
			if err != nil && err != grpc.ErrServerStopped {
				t.Errorf("serve gRPC: %v", err)
			}
		case <-time.After(cleanupTimeout):
			t.Error("gRPC serving loop did not stop")
		}
	})
	conn, err := grpc.NewClient("passthrough:///integration", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	requireOK(t, "open gRPC client", err)
	t.Cleanup(func() { _ = conn.Close() })
	gateway, err := httpdelivery.NewGateway(a.ctx, conn, a.pool.Ping, func(ctx context.Context) error { return a.redis.Ping(ctx).Err() })
	requireOK(t, "construct HTTP gateway", err)
	web := httptest.NewServer(gateway)
	t.Cleanup(web.Close)
	return transports{a.ctx, web, authpb.NewAuthServiceClient(conn), postspb.NewPostsServiceClient(conn)}
}

func TestTransportGatewayAndGRPCAgreeOnAuthAndPostOwnership(t *testing.T) {
	a := newAuthFixture(t)
	x := startTransports(t, a, a.stop)
	device := uuid.NewString()
	list := &postspb.ListPostsRequest{}

	_, err := x.posts.ListPosts(a.ctx, list)
	requireGRPCCode(t, "anonymous native list", err, codes.Unauthenticated)
	x.request(t, http.MethodGet, "/v1/posts", nil, nil, http.StatusUnauthorized)
	registration, err := json.Marshal(&authpb.RegisterRequest{Login: "wire_author", Password: testPassword, UserIdentifyString: device})
	requireOK(t, "encode registration", err)
	response := x.request(t, http.MethodPost, "/v1/auth/register", strings.NewReader(string(registration)), nil, http.StatusOK)
	var author authpb.RegisterResponse
	requireOK(t, "decode public registration", json.Unmarshal(response, &author))
	p := a.principal(t, domain.TokenPair{AccessToken: author.GetAccessToken(), RefreshToken: author.GetRefreshToken()})
	a.cleanRevocation(t, p.AccessTokenID)
	authHeader := bearer(author.GetAccessToken())
	authorCtx := metadata.NewOutgoingContext(a.ctx, metadata.MD{"authorization": authHeader.Values("Authorization")})

	empty := x.request(t, http.MethodGet, "/v1/posts", nil, authHeader, http.StatusOK)
	var feed struct {
		Items []struct {
			ID     string `json:"id"`
			IsMine *bool  `json:"is_mine"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	requireOK(t, "decode empty feed", json.Unmarshal(empty, &feed))
	if feed.Items == nil || len(feed.Items) != 0 || feed.NextCursor == nil || *feed.NextCursor != "" {
		t.Error("empty feed must emit items: [] and next_cursor: \"\"")
	}
	duplicate := authHeader.Clone()
	duplicate.Add("Authorization", authHeader.Get("Authorization"))
	x.request(t, http.MethodGet, "/v1/posts", nil, duplicate, http.StatusUnauthorized)
	_, err = x.posts.ListPosts(metadata.AppendToOutgoingContext(authorCtx, "authorization", authHeader.Get("Authorization")), list)
	requireGRPCCode(t, "duplicate native Bearer", err, codes.Unauthenticated)
	spoof := http.Header{"Grpc-Metadata-Authorization": {authHeader.Get("Authorization")}}
	x.request(t, http.MethodGet, "/v1/posts", nil, spoof, http.StatusUnauthorized)
	spoof.Set("Authorization", authHeader.Get("Authorization"))
	x.request(t, http.MethodGet, "/v1/posts", nil, spoof, http.StatusOK)

	_, err = x.posts.CreatePost(authorCtx, &postspb.CreatePostRequest{Title: "Original", Body: "Retained body"})
	requireOK(t, "create post via gRPC", err)
	reader, err := x.auth.Register(a.ctx, &authpb.RegisterRequest{Login: "wire_reader", Password: testPassword, UserIdentifyString: uuid.NewString()})
	requireOK(t, "register second user via public gRPC", err)
	readerHeader := bearer(reader.GetAccessToken())
	readerCtx := metadata.AppendToOutgoingContext(a.ctx, "authorization", readerHeader.Get("Authorization"))
	response = x.request(t, http.MethodGet, "/v1/posts", nil, readerHeader, http.StatusOK)
	requireOK(t, "decode reader's feed", json.Unmarshal(response, &feed))
	if len(feed.Items) != 1 || feed.Items[0].ID == "" || feed.Items[0].IsMine == nil || *feed.Items[0].IsMine {
		t.Fatal("HTTP feed must expose the author's post to the reader with explicit is_mine: false")
	}
	id := feed.Items[0].ID
	path := "/v1/posts/" + id
	x.request(t, http.MethodPatch, path, strings.NewReader(`{"title":"Changed"}`), readerHeader, http.StatusForbidden)
	_, err = x.posts.DeletePost(readerCtx, &postspb.DeletePostRequest{PostId: id})
	requireGRPCCode(t, "reader cannot delete via gRPC", err, codes.PermissionDenied)
	x.request(t, http.MethodPatch, path, strings.NewReader(`{"title":"Changed"}`), authHeader, http.StatusOK)
	post, err := x.posts.GetPost(authorCtx, &postspb.GetPostRequest{PostId: id})
	requireOK(t, "read HTTP patch result via gRPC", err)
	if got := post.GetPost(); got.GetTitle() != "Changed" || got.GetBody() != "Retained body" || !got.GetIsMine() {
		t.Error("HTTP title-only patch changed the body or lost ownership across transports")
	}

	_, err = x.auth.Logout(authorCtx, &authpb.LogoutRequest{UserIdentifyString: device})
	requireOK(t, "log out via gRPC", err)
	_, err = x.posts.ListPosts(authorCtx, list)
	requireGRPCReason(t, err, "ACCESS_TOKEN_REVOKED")
	response = x.request(t, http.MethodGet, "/v1/posts", nil, authHeader, http.StatusUnauthorized)
	requireHTTPReason(t, response, "ACCESS_TOKEN_REVOKED")
	logoutBody := `{"user_identify_string":"` + device + `"}`
	response = x.request(t, http.MethodPost, "/v1/auth/logout", strings.NewReader(logoutBody), authHeader, http.StatusUnauthorized)
	requireHTTPReason(t, response, "ACCESS_TOKEN_REVOKED")
}

func TestTransportTypedExpiryAndRedisFailure(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	pair, p := a.register(t, "unavailable_user", device)
	now := time.Now().Add(-time.Hour)
	old := tokens.NewTokenManager([]byte(testJWTKey), 15*time.Minute, func() time.Time { return now })
	expired, err := old.IssueAccess(p.UserID, p.UserIdentifyString, p.LoginID)
	requireOK(t, "issue expired but correctly signed access", err)
	// Use a separate, actually closed go-redis client for the interceptor;
	// leave the test Redis instance and cleanup connection untouched.
	options := *a.redis.Options()
	brokenClient := redis.NewClient(&options)
	requireOK(t, "close dedicated interceptor Redis client", brokenClient.Close())
	x := startTransports(t, a, stopredis.NewStopList(brokenClient, time.Now))
	list := &postspb.ListPostsRequest{}
	_, err = x.posts.ListPosts(metadata.AppendToOutgoingContext(a.ctx, "authorization", "Bearer "+expired), list)
	requireGRPCReason(t, err, "ACCESS_TOKEN_EXPIRED")
	response := x.request(t, http.MethodGet, "/v1/posts", nil, bearer(expired), http.StatusUnauthorized)
	requireHTTPReason(t, response, "ACCESS_TOKEN_EXPIRED")

	_, err = x.posts.CreatePost(metadata.AppendToOutgoingContext(a.ctx, "authorization", "Bearer "+pair.AccessToken),
		&postspb.CreatePostRequest{Title: "Cannot write", Body: "Redis is down"})
	requireGRPCCode(t, "native write fails closed on Redis outage", err, codes.Unavailable)
	x.request(t, http.MethodPost, "/v1/posts", strings.NewReader(`{"title":"Cannot write","body":"Redis is down"}`), bearer(pair.AccessToken), http.StatusServiceUnavailable)
	if n := a.count(t, `SELECT count(*) FROM posts`); n != 0 {
		t.Fatalf("Redis outage still allowed %d posts to reach PostgreSQL", n)
	}
	refresh := `{"refresh_token":"` + pair.RefreshToken + `","user_identify_string":"` + device + `"}`
	x.request(t, http.MethodPost, "/v1/auth/refresh", strings.NewReader(refresh), nil, http.StatusOK)
}

func TestTransportAcceptsEscapedPostAndRejectsChunkedOversize(t *testing.T) {
	a := newAuthFixture(t)
	pair, _ := a.register(t, "large_post_author", uuid.NewString())
	x := startTransports(t, a, a.stop)
	header := bearer(pair.AccessToken)
	payload := `{"title":"Escaped Unicode","body":"` + strings.Repeat(`\uD83D\uDE00`, 50_000) + `"}`
	x.request(t, http.MethodPost, "/v1/posts", strings.NewReader(payload), header, http.StatusOK)
	if n := a.count(t, `SELECT count(*) FROM posts WHERE title = 'Escaped Unicode' AND body = repeat('😀', 50000)`); n != 1 {
		t.Fatal("valid escaped 50,000-rune body was not persisted intact")
	}
	// LimitReader hides the concrete reader size, so net/http sends a chunked
	// request with no Content-Length. Pad valid JSON beyond the byte cap.
	oversize := io.LimitReader(strings.NewReader(`{"title":"Too large","body":"valid"}`+strings.Repeat(" ", 1<<20)), 2<<20)
	x.request(t, http.MethodPost, "/v1/posts", oversize, header, http.StatusRequestEntityTooLarge)
	if n := a.count(t, `SELECT count(*) FROM posts`); n != 1 {
		t.Fatalf("oversized request mutated post count to %d, want 1", n)
	}
}

func bearer(raw string) http.Header { return http.Header{"Authorization": {"Bearer " + raw}} }

func (x transports) request(t *testing.T, method, path string, body io.Reader, headers http.Header, want int) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(x.ctx, method, x.web.URL+path, body)
	requireOK(t, "build HTTP request", err)
	for key, values := range headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := x.web.Client().Do(req)
	requireOK(t, method+" "+path, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	requireOK(t, "read HTTP response", err)
	if resp.StatusCode != want {
		t.Fatalf("%s %s: HTTP status %d, want %d", method, path, resp.StatusCode, want)
	}
	return raw
}

func requireGRPCCode(t *testing.T, operation string, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("%s: gRPC code %s, want %s (err=%v)", operation, got, want, err)
	}
}

func requireGRPCReason(t *testing.T, err error, want string) {
	t.Helper()
	requireGRPCCode(t, want, err, codes.Unauthenticated)
	for _, detail := range status.Convert(err).Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetDomain() == "myposts" && info.GetReason() == want {
			return
		}
	}
	t.Fatalf("gRPC status missing myposts ErrorInfo with reason %s", want)
}

func requireHTTPReason(t *testing.T, response []byte, want string) {
	t.Helper()
	var failure struct {
		Code    int `json:"code"`
		Details []struct {
			Type   string `json:"@type"`
			Domain string `json:"domain"`
			Reason string `json:"reason"`
		} `json:"details"`
	}
	requireOK(t, "decode HTTP gRPC status", json.Unmarshal(response, &failure))
	if failure.Code != int(codes.Unauthenticated) {
		t.Errorf("HTTP status body has code %d, want %d", failure.Code, codes.Unauthenticated)
	}
	for _, detail := range failure.Details {
		if detail.Type == "type.googleapis.com/google.rpc.ErrorInfo" && detail.Domain == "myposts" && detail.Reason == want {
			return
		}
	}
	t.Fatalf("HTTP status missing myposts ErrorInfo with reason %s", want)
}
