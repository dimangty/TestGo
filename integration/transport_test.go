//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	httpdelivery "myposts/internal/delivery/http"
	"myposts/internal/domain"
	"myposts/internal/repository/postgres"
	stopredis "myposts/internal/repository/redis"
	"myposts/internal/service"
	"myposts/tokens"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// Compatibility codes in the JSON error body, distinct from HTTP status codes.
const (
	httpCodePermissionDenied = 7
	httpCodeUnavailable      = 14
	httpCodeUnauthenticated  = 16
)

type httpTransport struct {
	ctx context.Context
	web *httptest.Server
}

func startHTTP(t *testing.T, a *authFixture, rdb *redis.Client) httpTransport {
	t.Helper()
	stop := stopredis.NewStopList(rdb, time.Now)
	auth := a.newService(t, a.tokens, stop)
	posts := service.NewPostService(postgres.NewPostRepository(a.pool), postgres.NewTxManager(a.pool))
	redisPing := func(ctx context.Context) error { return rdb.Ping(ctx).Err() }
	web := httptest.NewServer(httpdelivery.NewHandler(auth, posts, a.tokens, stop, a.pool.Ping, redisPing, a.logger))
	t.Cleanup(web.Close)
	return httpTransport{ctx: a.ctx, web: web}
}

type httpFeed struct {
	Items []struct {
		ID     string `json:"id"`
		IsMine *bool  `json:"is_mine"`
	} `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

func TestTransportHTTPAuthAndPostOwnership(t *testing.T) {
	a := newAuthFixture(t)
	x := startHTTP(t, a, a.redis)
	device := uuid.NewString()

	response := x.request(t, http.MethodGet, "/v1/posts", nil, nil, http.StatusUnauthorized)
	requireHTTPCode(t, response, httpCodeUnauthenticated)
	author := x.register(t, "wire_author", device)
	p := a.principal(t, author)
	a.cleanRevocation(t, p.AccessTokenID)
	authHeader := bearer(author.AccessToken)

	response = x.request(t, http.MethodGet, "/v1/posts", nil, authHeader, http.StatusOK)
	var empty httpFeed
	requireOK(t, "decode empty feed", json.Unmarshal(response, &empty))
	if empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor == nil || *empty.NextCursor != "" {
		t.Error("empty feed must emit items: [] and next_cursor: \"\"")
	}
	duplicate := authHeader.Clone()
	duplicate.Add("Authorization", authHeader.Get("Authorization"))
	response = x.request(t, http.MethodGet, "/v1/posts", nil, duplicate, http.StatusUnauthorized)
	requireHTTPCode(t, response, httpCodeUnauthenticated)
	spoof := http.Header{"Grpc-Metadata-Authorization": {authHeader.Get("Authorization")}}
	response = x.request(t, http.MethodGet, "/v1/posts", nil, spoof, http.StatusUnauthorized)
	requireHTTPCode(t, response, httpCodeUnauthenticated)
	spoof.Set("Authorization", authHeader.Get("Authorization"))
	spoof.Set("Grpc-Metadata-Authorization", "Bearer ignored")
	x.request(t, http.MethodGet, "/v1/posts", nil, spoof, http.StatusOK)

	x.request(t, http.MethodPost, "/v1/posts", strings.NewReader(`{"title":"Original","body":"Retained body"}`), authHeader, http.StatusOK)
	reader := x.register(t, "wire_reader", uuid.NewString())
	readerHeader := bearer(reader.AccessToken)
	response = x.request(t, http.MethodGet, "/v1/posts", nil, readerHeader, http.StatusOK)
	var feed httpFeed
	requireOK(t, "decode reader's feed", json.Unmarshal(response, &feed))
	if len(feed.Items) != 1 || feed.Items[0].ID == "" || feed.Items[0].IsMine == nil || *feed.Items[0].IsMine {
		t.Fatal("HTTP feed must expose the author's post to the reader with explicit is_mine: false")
	}
	id := feed.Items[0].ID
	path := "/v1/posts/" + id
	response = x.request(t, http.MethodPatch, path, strings.NewReader(`{"title":"Reader edit","body":"Reader edit"}`), readerHeader, http.StatusForbidden)
	requireHTTPCode(t, response, httpCodePermissionDenied)
	response = x.request(t, http.MethodDelete, path, nil, readerHeader, http.StatusForbidden)
	requireHTTPCode(t, response, httpCodePermissionDenied)
	response = x.request(t, http.MethodGet, path, nil, authHeader, http.StatusOK)
	requireHTTPPost(t, response, id, "Original", "Retained body")

	x.request(t, http.MethodPatch, path, strings.NewReader(`{"title":"Changed"}`), authHeader, http.StatusOK)
	response = x.request(t, http.MethodGet, path, nil, authHeader, http.StatusOK)
	requireHTTPPost(t, response, id, "Changed", "Retained body")
	x.request(t, http.MethodPatch, path, strings.NewReader(`{"body":"Changed body"}`), authHeader, http.StatusOK)
	response = x.request(t, http.MethodGet, path, nil, authHeader, http.StatusOK)
	requireHTTPPost(t, response, id, "Changed", "Changed body")

	logoutBody := `{"user_identify_string":"` + device + `"}`
	x.request(t, http.MethodPost, "/v1/auth/logout", strings.NewReader(logoutBody), authHeader, http.StatusOK)
	response = x.request(t, http.MethodGet, "/v1/posts", nil, authHeader, http.StatusUnauthorized)
	requireHTTPReason(t, response, "ACCESS_TOKEN_REVOKED")
	response = x.request(t, http.MethodPost, "/v1/auth/logout", strings.NewReader(logoutBody), authHeader, http.StatusUnauthorized)
	requireHTTPReason(t, response, "ACCESS_TOKEN_REVOKED")
}

func TestTransportTypedExpiryAndRedisFailure(t *testing.T) {
	a := newAuthFixture(t)
	device := uuid.NewString()
	working := startHTTP(t, a, a.redis)
	pair := working.register(t, "unavailable_user", device)
	p := a.principal(t, pair)
	now := time.Now().Add(-time.Hour)
	old := tokens.NewTokenManager([]byte(testJWTKey), 15*time.Minute, func() time.Time { return now })
	expired, err := old.IssueAccess(p.UserID, p.UserIdentifyString, p.LoginID)
	requireOK(t, "issue expired but correctly signed access", err)
	// Give the outage handler and its services a closed Redis client without
	// disrupting the test Redis instance or the fixture's cleanup connection.
	options := *a.redis.Options()
	brokenClient := redis.NewClient(&options)
	requireOK(t, "close dedicated Redis client", brokenClient.Close())
	x := startHTTP(t, a, brokenClient)
	response := x.request(t, http.MethodGet, "/v1/posts", nil, bearer(expired), http.StatusUnauthorized)
	requireHTTPReason(t, response, "ACCESS_TOKEN_EXPIRED")

	response = x.request(t, http.MethodPost, "/v1/posts", strings.NewReader(`{"title":"Cannot write","body":"Redis is down"}`), bearer(pair.AccessToken), http.StatusServiceUnavailable)
	requireHTTPCode(t, response, httpCodeUnavailable)
	if n := a.count(t, `SELECT count(*) FROM posts`); n != 0 {
		t.Fatalf("Redis outage still allowed %d posts to reach PostgreSQL", n)
	}
	refresh := `{"refresh_token":"` + pair.RefreshToken + `","user_identify_string":"` + device + `"}`
	response = x.request(t, http.MethodPost, "/v1/auth/refresh", strings.NewReader(refresh), nil, http.StatusOK)
	rotated := decodeHTTPTokenPair(t, response)
	got := a.principal(t, rotated)
	if rotated.RefreshToken == pair.RefreshToken || got.UserID != p.UserID || got.LoginID != p.LoginID || got.UserIdentifyString != p.UserIdentifyString {
		t.Fatal("refresh during Redis outage must rotate credentials for the same session")
	}
}

func TestTransportAcceptsEscapedPostAndRejectsChunkedOversize(t *testing.T) {
	a := newAuthFixture(t)
	x := startHTTP(t, a, a.redis)
	pair := x.register(t, "large_post_author", uuid.NewString())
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

func (x httpTransport) register(t *testing.T, login, device string) domain.TokenPair {
	t.Helper()
	registration, err := json.Marshal(struct {
		Login              string `json:"login"`
		Password           string `json:"password"`
		UserIdentifyString string `json:"user_identify_string"`
	}{Login: login, Password: testPassword, UserIdentifyString: device})
	requireOK(t, "encode HTTP registration", err)
	response := x.request(t, http.MethodPost, "/v1/auth/register", bytes.NewReader(registration), nil, http.StatusOK)
	return decodeHTTPTokenPair(t, response)
}

func decodeHTTPTokenPair(t *testing.T, response []byte) domain.TokenPair {
	t.Helper()
	var pair struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	requireOK(t, "decode HTTP token pair", json.Unmarshal(response, &pair))
	if pair.AccessToken == "" || pair.RefreshToken == "" {
		t.Fatal("HTTP response must include access_token and refresh_token")
	}
	return domain.TokenPair{AccessToken: pair.AccessToken, RefreshToken: pair.RefreshToken}
}

func (x httpTransport) request(t *testing.T, method, path string, body io.Reader, headers http.Header, want int) []byte {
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

func requireHTTPPost(t *testing.T, response []byte, id, title, body string) {
	t.Helper()
	var result struct {
		Post *struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Body   string `json:"body"`
			IsMine *bool  `json:"is_mine"`
		} `json:"post"`
	}
	requireOK(t, "decode HTTP post", json.Unmarshal(response, &result))
	if post := result.Post; post == nil || post.ID != id || post.Title != title || post.Body != body || post.IsMine == nil || !*post.IsMine {
		t.Fatalf("HTTP post = %s, want id %q, title %q, body %q and is_mine: true", response, id, title, body)
	}
}

type httpFailure struct {
	Code    int `json:"code"`
	Details []struct {
		Type   string `json:"@type"`
		Domain string `json:"domain"`
		Reason string `json:"reason"`
	} `json:"details"`
}

func requireHTTPCode(t *testing.T, response []byte, want int) httpFailure {
	t.Helper()
	var failure httpFailure
	requireOK(t, "decode HTTP error", json.Unmarshal(response, &failure))
	if failure.Code != want {
		t.Fatalf("HTTP error body has code %d, want %d", failure.Code, want)
	}
	return failure
}

func requireHTTPReason(t *testing.T, response []byte, want string) {
	t.Helper()
	failure := requireHTTPCode(t, response, httpCodeUnauthenticated)
	for _, detail := range failure.Details {
		if detail.Type == "type.googleapis.com/google.rpc.ErrorInfo" && detail.Domain == "myposts" && detail.Reason == want {
			return
		}
	}
	t.Fatalf("HTTP status missing myposts ErrorInfo with reason %s", want)
}
