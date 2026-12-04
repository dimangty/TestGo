package http_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	httpdelivery "myposts/internal/delivery/http"
	"myposts/internal/domain"
)

var (
	actor          = uuid.MustParse("3d13afd5-c616-4dc8-96e0-597a78b58a2a")
	validPrincipal = domain.Principal{
		UserID:             actor,
		UserIdentifyString: uuid.MustParse(device),
		LoginID:            uuid.MustParse("136b7938-542a-4beb-9f05-65fbdd43ef91"),
		AccessTokenID:      uuid.MustParse("0f7c1998-f584-4f5c-8db5-75020dd76f93"),
		AccessExpiresAt:    time.Now().Add(time.Hour),
	}
	revokedID = uuid.MustParse("8cc64aad-f9fe-43b6-baa9-7ef7f11ad78b")
)

const (
	postID   = "b6b54118-8bc5-4b6e-8bea-6f888c905382"
	postPath = "/v1/posts/" + postID
	device   = "b72329b5-3961-4e65-b9d2-abc57d008dd1"

	// Legacy numeric values in the public JSON error envelope.
	codeInvalidArgument  = 3
	codePermissionDenied = 7
	codeUnauthenticated  = 16
)

type tokenVerifier struct{ calls atomic.Int32 }

func (v *tokenVerifier) VerifyAccess(token string) (domain.Principal, error) {
	v.calls.Add(1)
	switch token {
	case "valid":
		return validPrincipal, nil
	case "revoked":
		p := validPrincipal
		p.AccessTokenID = revokedID
		return p, nil
	case "expired":
		return domain.Principal{}, domain.ErrAccessExpired
	default:
		return domain.Principal{}, domain.ErrUnauthenticated
	}
}

type stopList struct {
	calls atomic.Int32
	err   error
}

func (s *stopList) Contains(_ context.Context, id uuid.UUID) (bool, error) {
	s.calls.Add(1)
	return id == revokedID, s.err
}

func (*stopList) Revoke(context.Context, uuid.UUID, time.Time) error { panic("unexpected Revoke") }

type authService struct{}

func (authService) CreateUser(_ context.Context, login, password, dev string) (domain.TokenPair, error) {
	if login != "test_login" || password != "test_password" || dev != device {
		return domain.TokenPair{}, domain.ErrInvalidArgument
	}
	return domain.TokenPair{AccessToken: "valid", RefreshToken: "refresh"}, nil
}

func (authService) LoginUser(_ context.Context, login, password, dev string) (domain.TokenPair, error) {
	if login != "test_login" || password != "test_password" || dev != device {
		return domain.TokenPair{}, domain.ErrUnauthenticated
	}
	return domain.TokenPair{AccessToken: "login_access", RefreshToken: "login_refresh"}, nil
}

func (authService) RefreshTokens(_ context.Context, token, dev string) (domain.TokenPair, error) {
	if token != "old" || dev != device {
		return domain.TokenPair{}, domain.ErrUnauthenticated
	}
	return domain.TokenPair{AccessToken: "rotated_access", RefreshToken: "rotated_refresh"}, nil
}

func (authService) LogoutUser(_ context.Context, principal domain.Principal, dev string) error {
	if principal != validPrincipal || dev != device {
		return domain.ErrDeviceForbidden
	}
	return nil
}

type postService struct {
	calls         atomic.Int32
	listRequestID string
	lastPatch     domain.PostPatch
}

func (s *postService) ListPosts(ctx context.Context, caller uuid.UUID, pageSize *int32, cursor string) ([]domain.PostSummary, string, error) {
	s.calls.Add(1)
	s.listRequestID = domain.RequestID(ctx)
	if caller != actor {
		return nil, "", domain.ErrUnauthenticated
	}
	if pageSize != nil || cursor != "" {
		if pageSize != nil && *pageSize == 2 && cursor == "wire-cursor" {
			return nil, "from-cursor", nil
		}
		return nil, "", domain.ErrInvalidArgument
	}
	return nil, "", nil
}

func (s *postService) GetPost(_ context.Context, caller uuid.UUID, id string) (domain.Post, error) {
	s.calls.Add(1)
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
	s.calls.Add(1)
	if caller != actor || title != "title" || body != strings.Repeat("😀", 50_000) {
		return domain.ErrInvalidArgument
	}
	return nil
}

func (s *postService) UpdatePost(_ context.Context, caller uuid.UUID, id string, patch domain.PostPatch) error {
	s.calls.Add(1)
	s.lastPatch = patch
	if id != postID || caller != actor || (patch.Title == nil && patch.Body == nil) ||
		(patch.Title != nil && *patch.Title == "") || (patch.Body != nil && *patch.Body == "") {
		return domain.ErrInvalidArgument
	}
	return nil
}

func (s *postService) DeletePost(_ context.Context, caller uuid.UUID, id string) error {
	s.calls.Add(1)
	if id != postID || caller != actor {
		return domain.ErrPostNotFound
	}
	return domain.ErrPostForbidden
}

type fixture struct {
	handler  http.Handler
	posts    *postService
	verifier *tokenVerifier
	stop     *stopList
}

func newFixture(pg, redis func(context.Context) error) fixture {
	return newLoggedFixture(pg, redis, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func newLoggedFixture(pg, redis func(context.Context) error, logger *slog.Logger) fixture {
	f := fixture{posts: new(postService), verifier: new(tokenVerifier), stop: new(stopList)}
	f.handler = httpdelivery.NewHandler(authService{}, f.posts, f.verifier, f.stop, pg, redis, logger)
	return f
}

func pingOK(context.Context) error { return nil }

func (f fixture) request(t *testing.T, method, path, bearer, body string, headers http.Header) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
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
	return f.serve(t, r)
}

func (f fixture) serve(t *testing.T, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if got := w.Result().Header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("%s %s: Cache-Control = %q; want no-store", r.Method, r.URL.Path, got)
	}
	return w
}

func expectHTTP(t *testing.T, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("HTTP %d: %s; want %d", w.Code, w.Body.String(), code)
	}
}

func TestHTTPCorrelatesRequestsWithoutTrustingForwardedIDs(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	const spoof = "51910d09-e41d-48d2-b739-bd93a2038960"
	var previous string
	for _, key := range []string{"X-Request-ID", "X-Forwarded-Request-ID"} {
		w := f.request(t, http.MethodGet, "/v1/posts", "valid", "", http.Header{key: {spoof}})
		expectHTTP(t, w, http.StatusOK)
		id := w.Result().Header.Get("X-Request-ID")
		if _, err := uuid.Parse(id); err != nil || id == spoof || id == previous || f.posts.listRequestID != id {
			t.Fatalf("with %s: response ID %q, service context ID %q; want the same fresh UUID", key, id, f.posts.listRequestID)
		}
		previous = id
	}
}

func TestHTTPIgnoresUntrustedAuthorizationHeaders(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	// A legacy metadata header must never stand in for Authorization.
	headers := http.Header{"Grpc-Metadata-Authorization": {"Bearer valid"}}
	w := f.request(t, http.MethodGet, "/v1/posts", "", "", headers)
	expectHTTP(t, w, http.StatusUnauthorized)
	if f.verifier.calls.Load() != 0 || f.posts.calls.Load() != 0 {
		t.Fatal("untrusted header reached the verifier or post service")
	}
	headers.Set("Grpc-Metadata-Authorization", "Bearer revoked")
	expectHTTP(t, f.request(t, http.MethodGet, "/v1/posts", "valid", "", headers), http.StatusOK)
}

func TestHTTPAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name, reason           string
		values                 []string
		verifierCalls, lookups int32
	}{
		{"missing", "", nil, 0, 0},
		{"duplicate", "", []string{"Bearer valid", "Bearer valid"}, 0, 0},
		{"combined", "", []string{"Bearer valid, Bearer valid"}, 0, 0},
		{"non-ASCII bearer", "", []string{"Bearer 💡"}, 0, 0},
		{"expired", "ACCESS_TOKEN_EXPIRED", []string{"Bearer expired"}, 1, 0},
		{"revoked", "ACCESS_TOKEN_REVOKED", []string{"Bearer revoked"}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(pingOK, pingOK)
			w := f.request(t, http.MethodGet, "/v1/posts", "", "", http.Header{"Authorization": tc.values})
			expectHTTP(t, w, http.StatusUnauthorized)
			assertHTTPError(t, w, codeUnauthenticated, tc.reason)
			if got := w.Result().Header.Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q; want Bearer", got)
			}
			if got := f.verifier.calls.Load(); got != tc.verifierCalls {
				t.Errorf("access verification calls = %d; want %d", got, tc.verifierCalls)
			}
			if got := f.stop.calls.Load(); got != tc.lookups {
				t.Errorf("stop-list lookups = %d; want %d", got, tc.lookups)
			}
			if f.posts.calls.Load() != 0 {
				t.Error("unauthorized request reached the post service")
			}
		})
	}
}

func assertHTTPError(t *testing.T, w *httptest.ResponseRecorder, code int, reason string) {
	t.Helper()
	assertHTTPErrorResponse(t, w.Result().Header, w.Body.Bytes(), code, reason)
}

func assertHTTPErrorResponse(t *testing.T, headers http.Header, body []byte, code int, reason string) {
	t.Helper()
	assertHTTPErrorHeaders(t, headers)
	var result struct {
		Code    int
		Message string
		Details []struct {
			Type   string `json:"@type"`
			Domain string
			Reason string
		}
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Code != code || result.Message == "" {
		t.Fatalf("want JSON error with code %d and a message, got %s (%v)", code, body, err)
	}
	if reason == "" && len(result.Details) == 0 {
		return
	}
	if len(result.Details) != 1 || result.Details[0].Type != "type.googleapis.com/google.rpc.ErrorInfo" ||
		result.Details[0].Domain != "myposts" || result.Details[0].Reason != reason {
		t.Fatalf("wrong error details: %s", body)
	}
}

func assertHTTPErrorHeaders(t *testing.T, headers http.Header) {
	t.Helper()
	if got := headers.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q; want application/json", got)
	}
	if _, err := uuid.Parse(headers.Get("X-Request-ID")); err != nil {
		t.Errorf("missing or invalid X-Request-ID: %v", err)
	}
	if got := headers.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
}

func TestHTTPAuthRoutes(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	const credentials = `{"login":"test_login","password":"test_password","user_identify_string":"` + device + `"}`
	const refresh = `{"refresh_token":"old","user_identify_string":"` + device + `"}`
	for _, tc := range []struct {
		path, bearer, body, accessToken, refreshToken string
	}{
		{"/v1/auth/register", "", credentials, "valid", "refresh"},
		{"/v1/auth/login", "", credentials, "login_access", "login_refresh"},
		{"/v1/auth/refresh", "expired", refresh, "rotated_access", "rotated_refresh"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := f.request(t, http.MethodPost, tc.path, tc.bearer, tc.body, nil)
			expectHTTP(t, w, http.StatusOK)
			var tokens map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &tokens); err != nil || len(tokens) != 2 ||
				tokens["access_token"] != tc.accessToken || tokens["refresh_token"] != tc.refreshToken {
				t.Fatalf("wrong token pair encoding: %s", w.Body.String())
			}
		})
	}
	w := f.request(t, http.MethodPost, "/v1/auth/refresh", "expired", `{"refresh_token":"invalid","user_identify_string":"`+device+`"}`, nil)
	expectHTTP(t, w, http.StatusUnauthorized)
	assertHTTPError(t, w, codeUnauthenticated, "")
	w = f.request(t, http.MethodPost, "/v1/auth/login", "", strings.TrimSuffix(credentials, "}")+`,"private_input":"text"}`, nil)
	expectHTTP(t, w, http.StatusBadRequest)
	assertHTTPError(t, w, codeInvalidArgument, "")
	w = f.request(t, http.MethodPost, "/v1/auth/logout", "valid", `{"user_identify_string":"`+device+`"}`, nil)
	expectHTTP(t, w, http.StatusOK)
	if strings.TrimSpace(w.Body.String()) != "{}" {
		t.Fatalf("wrong logout encoding: %s", w.Body.String())
	}
}

func TestHTTPAcceptsLegacyFieldAliases(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	refresh := `{"refreshToken":"old","userIdentifyString":"` + device + `"}`
	expectHTTP(t, f.request(t, http.MethodPost, "/v1/auth/refresh", "", refresh, nil), http.StatusOK)
	expectHTTP(t, f.request(t, http.MethodPost, "/v1/auth/refresh", "", strings.TrimSuffix(refresh, "}")+`,"refresh_token":"old"}`, nil), http.StatusBadRequest)
	w := f.request(t, http.MethodGet, "/v1/posts?pageSize=2&nextCursor=wire-cursor", "valid", "", nil)
	expectHTTP(t, w, http.StatusOK)
	if !strings.Contains(w.Body.String(), `"next_cursor":"from-cursor"`) {
		t.Fatal("legacy page parameters did not reach the posts service")
	}
	expectHTTP(t, f.request(t, http.MethodGet, "/v1/posts?pageSize=2&page_size=2&nextCursor=wire-cursor", "valid", "", nil), http.StatusBadRequest)
}

func TestHTTPPostJSONContract(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	w := f.request(t, http.MethodGet, "/v1/posts", "valid", "", nil)
	expectHTTP(t, w, http.StatusOK)
	var list map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || string(list["items"]) != "[]" || string(list["next_cursor"]) != `""` {
		t.Fatalf("wrong empty list: %s", w.Body.String())
	}
	w = f.request(t, http.MethodGet, "/v1/posts?page_size=0", "valid", "", nil)
	expectHTTP(t, w, http.StatusBadRequest)
	assertHTTPError(t, w, codeInvalidArgument, "")
	w = f.request(t, http.MethodGet, postPath, "valid", "", nil)
	expectHTTP(t, w, http.StatusOK)
	var result struct{ Post map[string]json.RawMessage }
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || string(result.Post["is_mine"]) != "false" ||
		string(result.Post["created_at"]) != `"2026-12-03T01:02:03Z"` || string(result.Post["body"]) != `"body"` ||
		string(result.Post["author_id"]) != `"`+device+`"` || string(result.Post["id"]) != `"`+postID+`"` {
		t.Fatalf("wrong post encoding: %s", w.Body.String())
	}
	w = f.request(t, http.MethodDelete, postPath, "valid", "", nil)
	expectHTTP(t, w, http.StatusForbidden)
	assertHTTPError(t, w, codePermissionDenied, "")
}

func TestHTTPPostPatchPreservesOptionalFields(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	title, body := "updated", "revised body"
	for _, tc := range []struct {
		name, json string
		want       domain.PostPatch
	}{
		{"omit body", `{"title":"updated"}`, domain.PostPatch{Title: &title}},
		{"null body", `{"title":"updated","body":null}`, domain.PostPatch{Title: &title}},
		{"omit title", `{"body":"revised body"}`, domain.PostPatch{Body: &body}},
		{"null title", `{"title":null,"body":"revised body"}`, domain.PostPatch{Body: &body}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := f.posts.calls.Load()
			w := f.request(t, http.MethodPatch, postPath, "valid", tc.json, nil)
			expectHTTP(t, w, http.StatusOK)
			if f.posts.calls.Load() != before+1 || !reflect.DeepEqual(f.posts.lastPatch, tc.want) {
				t.Fatalf("UpdatePost did not receive exactly the patch in %s", tc.json)
			}
		})
	}
	for _, body := range []string{`{"title":""}`, `{"title":null}`, `{}`} {
		t.Run(body, func(t *testing.T) {
			w := f.request(t, http.MethodPatch, postPath, "valid", body, nil)
			expectHTTP(t, w, http.StatusBadRequest)
			assertHTTPError(t, w, codeInvalidArgument, "")
		})
	}
}

func TestHTTPRejectsMalformedInputBeforeDispatch(t *testing.T) {
	for _, tc := range []struct{ name, method, path, body string }{
		{"unknown field", http.MethodPatch, postPath, `{"title":"updated","private_input":"text"}`},
		{"duplicate field", http.MethodPatch, postPath, `{"title":"updated","\u0074itle":"private_input"}`},
		{"second document", http.MethodPatch, postPath, `{"title":"updated"} {"title":"private_input"}`},
		{"non-UTF-8 body", http.MethodPatch, postPath, "{\"title\":\"private_input\xff\"}"},
		{"unpaired surrogate", http.MethodPatch, postPath, `{"title":"\uD800"}`},
		{"non-UTF-8 cursor", http.MethodGet, "/v1/posts?next_cursor=%FF", ""},
		{"non-UTF-8 path", http.MethodGet, "/v1/posts/%FF", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(pingOK, pingOK)
			w := f.request(t, tc.method, tc.path, "valid", tc.body, nil)
			expectHTTP(t, w, http.StatusBadRequest)
			assertHTTPError(t, w, codeInvalidArgument, "")
			if f.posts.calls.Load() != 0 {
				t.Error("invalid input reached the post service")
			}
			if strings.Contains(w.Body.String(), "private_input") {
				t.Fatalf("parser exposed private input: %s", w.Body.String())
			}
		})
	}
}

func TestHTTPRejectsSyntaxBeforeInterpretingAnExpiredToken(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	w := f.request(t, http.MethodPatch, postPath, "expired", `{"title":`, nil)
	expectHTTP(t, w, http.StatusBadRequest)
	assertHTTPError(t, w, codeInvalidArgument, "")
	w = f.request(t, http.MethodGet, "/v1/posts?page_size=not-an-int", "expired", "", nil)
	expectHTTP(t, w, http.StatusBadRequest)
	assertHTTPError(t, w, codeInvalidArgument, "")
	if f.verifier.calls.Load() != 0 {
		t.Fatal("malformed request reached authentication")
	}
}

func TestHTTPBodyLimitBeforePostService(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	const limit = 1 << 20
	const prefix = `{"title":"title","body":"`
	const suffix = `"}`
	valid := prefix + strings.Repeat(`\ud83d\ude00`, 50_000) + suffix
	boundary := valid + strings.Repeat(" ", limit-len(valid))
	expectHTTP(t, f.request(t, http.MethodPost, "/v1/posts", "valid", valid, nil), http.StatusOK)
	expectHTTP(t, f.request(t, http.MethodPost, "/v1/posts", "valid", boundary, nil), http.StatusOK)
	if got := f.posts.calls.Load(); got != 2 {
		t.Fatalf("CreatePost calls for in-limit requests = %d; want 2", got)
	}
	oversize := boundary + " "
	w := f.request(t, http.MethodPost, "/v1/posts", "valid", oversize, nil)
	expectHTTP(t, w, http.StatusRequestEntityTooLarge)
	assertHTTPError(t, w, 8, "")
	if got := f.posts.calls.Load(); got != 2 {
		t.Fatalf("oversize request with Content-Length reached the service (%d total calls)", got)
	}

	server := httptest.NewServer(f.handler)
	t.Cleanup(server.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/v1/posts", io.NopCloser(strings.NewReader(oversize)))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = -1 // Stream the same bytes without a Content-Length.
	req.Header.Set("Authorization", "Bearer valid")
	req.Header.Set("Content-Type", "application/json")
	res, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusRequestEntityTooLarge || f.posts.calls.Load() != 2 || f.verifier.calls.Load() != 2 {
		t.Fatalf("chunked oversize request: HTTP %d, %d total CreatePost calls, %d verifier calls", res.StatusCode, f.posts.calls.Load(), f.verifier.calls.Load())
	}
	assertHTTPErrorResponse(t, res.Header, body, 8, "")
}

func TestHTTPBodyReadFailureBeforeDispatch(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	body := io.MultiReader(strings.NewReader(`{"title":"updated"}`), iotest.ErrReader(errors.New("private read failure")))
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, postPath, body)
	req.Header.Set("Authorization", "Bearer valid")
	req.Header.Set("Content-Type", "application/json")
	w := f.serve(t, req)
	expectHTTP(t, w, http.StatusBadRequest)
	assertHTTPError(t, w, codeInvalidArgument, "")
	if f.posts.calls.Load() != 0 || f.verifier.calls.Load() != 0 || strings.Contains(w.Body.String(), "private read failure") {
		t.Fatalf("body read failure dispatched or leaked: %s", w.Body.String())
	}
}

func TestHTTPDoesNotRouteMethodOverridesOrPostToGetFallback(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, allow string
		headers                   http.Header
		status, code              int
	}{
		{"POST to item", http.MethodPost, postPath, "DELETE, GET, PATCH", http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, 405, 12},
		{"override on item", http.MethodPost, postPath, "", http.Header{"X-HTTP-Method-Override": {http.MethodDelete}}, 400, 3},
		{"override on allowed method", http.MethodPost, "/v1/posts", "", http.Header{"X-HTTP-Method-Override": {http.MethodGet}}, 400, 3},
		{"unknown", http.MethodGet, "/v1/unknown", "", nil, 404, 5},
		{"namespace root", http.MethodGet, "/v1", "", nil, 404, 5},
		{"non-canonical", http.MethodPatch, "/v1//posts/" + postID, "", nil, 404, 5},
		{"non-canonical prefix", http.MethodGet, "/./v1/posts", "", nil, 404, 5},
		{"escaped route alias", http.MethodGet, "/v1/%70osts", "", nil, 404, 5},
		{"escaped segment separator", http.MethodGet, "/v1/posts/a%2Fb", "", nil, 404, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(pingOK, pingOK)
			w := f.request(t, tc.method, tc.path, "valid", "", tc.headers)
			expectHTTP(t, w, tc.status)
			assertHTTPError(t, w, tc.code, "")
			if got := w.Result().Header.Get("Allow"); got != tc.allow {
				t.Errorf("Allow = %q; want %q", got, tc.allow)
			}
			if f.posts.calls.Load() != 0 || f.verifier.calls.Load() != 0 {
				t.Error("rejected request reached authentication or the post service")
			}
		})
	}
}

func TestHTTPHeadHasNoResponseBodyAndOnlyAllowsSupportedMethods(t *testing.T) {
	f := newFixture(pingOK, pingOK)
	server := httptest.NewServer(f.handler)
	t.Cleanup(server.Close)
	for _, tc := range []struct{ path, allow string }{
		{postPath, "DELETE, GET, PATCH"},
		{"/v1/posts", "GET, POST"},
		{"/v1/auth/logout", "POST"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res, err := server.Client().Head(server.URL + tc.path)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusMethodNotAllowed || res.Header.Get("Allow") != tc.allow {
				t.Errorf("HEAD: status %d, Allow %q; want 405, %q", res.StatusCode, res.Header.Get("Allow"), tc.allow)
			}
			assertHTTPErrorHeaders(t, res.Header)
			if body, err := io.ReadAll(res.Body); len(body) != 0 || err != nil {
				t.Errorf("HEAD response has a body or read error: %q, %v", body, err)
			}
		})
	}
	if f.posts.calls.Load() != 0 || f.verifier.calls.Load() != 0 {
		t.Fatal("HEAD reached authentication or the post service")
	}
}

func assertCompletion(t *testing.T, logs *bytes.Buffer, w *httptest.ResponseRecorder, method, route string, minDuration time.Duration, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(logs.String(), secret) {
			t.Error("log contains private input or output")
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(logs.Bytes()))
	count := 0
	for {
		var entry struct {
			Msg, Method, Route string
			RequestID          string `json:"request_id"`
			Status             int
			Duration           *time.Duration
		}
		err := decoder.Decode(&entry)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("invalid structured log: %v", err)
		}
		if entry.Msg != "request completed" {
			continue
		}
		count++
		if entry.Method != method || entry.Route != route || entry.Status != w.Code || entry.RequestID != w.Result().Header.Get("X-Request-ID") {
			t.Errorf("completion method=%q route=%q status=%d id=%q; want %q, %q, %d, %q", entry.Method, entry.Route, entry.Status,
				entry.RequestID, method, route, w.Code, w.Result().Header.Get("X-Request-ID"))
		}
		if entry.Duration == nil || *entry.Duration < minDuration {
			t.Errorf("completion omitted duration or did not account for at least %v", minDuration)
		}
	}
	if count != 1 {
		t.Errorf("completion records = %d; want 1", count)
	}
}

func TestHTTPCompletionRecordsResponseStatusWithoutSecrets(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, bearer, body, route string
		status                                  int
	}{
		{"success", "GET", "/v1/posts?debug=private-query", "valid", "", "/v1/posts", 200},
		{"validation", "PATCH", postPath, "valid", `{"title":"private-body"`, "/v1/posts/{post_id}", 400},
		{"authorization", "GET", "/v1/posts", "private-jwt", "", "/v1/posts", 401},
		{"access denied", "DELETE", postPath, "valid", "", "/v1/posts/{post_id}", 403},
		{"invalid Unicode", "PATCH", postPath, "valid", `{"title":"private-body\uD800"}`, "unmatched", 400},
		{"invalid query", "GET", "/v1/posts?private-query=%FF", "valid", "", "unmatched", 400},
		{"body too large", "POST", "/v1/posts", "valid", "private-body" + strings.Repeat(" ", 1<<20), "unmatched", 413},
		{"unknown route", "GET", "/v1/private-path?private-query=1", "valid", "", "unmatched", 404},
		{"non-canonical route", "GET", "/v1//posts/" + postID, "valid", "", "unmatched", 404},
		{"wrong method", "POST", postPath, "valid", "", "/v1/posts/{post_id}", 405},
		{"dependency failure", "GET", "/v1/posts", "valid", "", "/v1/posts", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			f := newLoggedFixture(nil, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
			if tc.status == 503 {
				f.stop.err = errors.New("private-dependency")
			}
			w := f.request(t, tc.method, tc.path, tc.bearer, tc.body, nil)
			expectHTTP(t, w, tc.status)
			if tc.status == 503 {
				assertHTTPError(t, w, 14, "")
			}
			assertCompletion(t, &logs, w, tc.method, tc.route, 0,
				postID, "private-body", "private-query", "private-path", "private-jwt", "Bearer valid", "private-dependency")
			if tc.status == 200 && f.posts.listRequestID != w.Result().Header.Get("X-Request-ID") {
				t.Error("request ID in the service context does not match the response")
			}
		})
	}
}

func TestHTTPCompletionIncludesTimeReadingBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const readTime = 25 * time.Millisecond // virtual time in this test
		var logs bytes.Buffer
		f := newLoggedFixture(nil, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() {
			<-time.After(readTime)
			_ = writer.Close()
		}()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/posts", reader)
		req.Header.Set("Authorization", "Bearer valid")
		w := f.serve(t, req)
		expectHTTP(t, w, http.StatusOK)
		assertCompletion(t, &logs, w, http.MethodGet, "/v1/posts", readTime)
	})
}

type delayedRegistration struct {
	authService
	create func(context.Context) domain.TokenPair
}

func (s delayedRegistration) CreateUser(ctx context.Context, _, _, _ string) (domain.TokenPair, error) {
	return s.create(ctx), nil
}

func TestHTTPCompletionLogsInterruptionBeforeLateServiceSuccess(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cancelParent bool
		parentBudget time.Duration
		elapsed      time.Duration
		status, code int
	}{
		{"parent canceled", true, 0, 0, 499, 1},
		{"handler deadline", false, 0, 5 * time.Second, 504, 4},
		{"earlier parent deadline", false, 10 * time.Millisecond, 10 * time.Millisecond, 504, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.parentBudget > 0 {
					ctx, stop := context.WithTimeout(parent, tc.parentBudget)
					defer stop()
					parent = ctx
				}
				const password = "private-registration-password"
				const bearer = "private-registration-bearer"
				const access, refresh = "private-late-access", "private-late-refresh"
				canceled, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
				releaseService := sync.OnceFunc(func() { close(release) })
				defer releaseService()
				var serviceID string
				auth := delayedRegistration{create: func(ctx context.Context) domain.TokenPair {
					defer close(finished)
					serviceID = domain.RequestID(ctx)
					if tc.cancelParent {
						cancel()
					}
					<-ctx.Done()
					close(canceled)
					<-release
					return domain.TokenPair{AccessToken: access, RefreshToken: refresh}
				}}
				var logs bytes.Buffer
				handler := httpdelivery.NewHandler(auth, new(postService), nil, nil, nil, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
				req := httptest.NewRequestWithContext(parent, http.MethodPost, "/v1/auth/register?private-query=1",
					strings.NewReader(`{"login":"test_login","password":"`+password+`","user_identify_string":"`+device+`"}`))
				req.Header.Set("Authorization", "Bearer "+bearer)
				w := httptest.NewRecorder()
				started := time.Now()
				handler.ServeHTTP(w, req)
				if got := time.Since(started); got != tc.elapsed {
					t.Errorf("response after %v of virtual time; want %v", got, tc.elapsed)
				}
				synctest.Wait()

				expectHTTP(t, w, tc.status)
				assertHTTPError(t, w, tc.code, "")
				select {
				case <-canceled:
					if serviceID != w.Result().Header.Get("X-Request-ID") {
						t.Error("service context request ID does not match the response")
					}
				default:
					t.Fatal("service did not observe context completion")
				}
				select {
				case <-finished:
					t.Fatal("service finished before the test released it")
				default:
				}
				checkLog := func() {
					t.Helper()
					assertCompletion(t, &logs, w, http.MethodPost, "/v1/auth/register", tc.elapsed, password, bearer, access, refresh, "private-query")
				}
				checkLog()

				responseBody := w.Body.String()
				releaseService()
				<-finished
				synctest.Wait() // The inner TimeoutHandler goroutine has also finished writing.
				expectHTTP(t, w, tc.status)
				if w.Body.String() != responseBody {
					t.Error("late service result changed the response")
				}
				checkLog()
			})
		})
	}
}

func TestHTTPHealthAndReadiness(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failPG    bool
		failRedis bool
	}{
		{name: "healthy"},
		{name: "PostgreSQL unavailable", failPG: true},
		{name: "Redis unavailable", failRedis: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pgCalls, redisCalls atomic.Int32
			const private = "private dependency address"
			ping := func(calls *atomic.Int32, fail bool) func(context.Context) error {
				return func(ctx context.Context) error {
					calls.Add(1)
					if d, ok := ctx.Deadline(); !ok || time.Until(d) > time.Second {
						t.Errorf("missing short readiness budget: %v", d)
					}
					if fail {
						return errors.New(private)
					}
					return nil
				}
			}
			f := newFixture(ping(&pgCalls, tc.failPG), ping(&redisCalls, tc.failRedis))
			w := f.request(t, http.MethodGet, "/healthz", "", "", nil)
			expectHTTP(t, w, http.StatusOK)
			if w.Body.String() != "ok\n" {
				t.Errorf("unexpected liveness body: %q", w.Body.String())
			}
			for _, path := range []string{"/healthz", "/readyz"} {
				w = f.request(t, http.MethodPost, path, "", "", nil)
				expectHTTP(t, w, http.StatusMethodNotAllowed)
				if got := w.Result().Header.Get("Allow"); got != http.MethodGet {
					t.Errorf("%s: Allow = %q; want GET", path, got)
				}
			}
			if pgCalls.Load() != 0 || redisCalls.Load() != 0 {
				t.Fatal("liveness or unsupported method checked dependencies")
			}

			w = f.request(t, http.MethodGet, "/readyz", "", "", nil)
			if tc.failPG || tc.failRedis {
				expectHTTP(t, w, http.StatusServiceUnavailable)
				if strings.Contains(w.Body.String(), private) {
					t.Fatalf("readiness leaked dependency details: %s", w.Body.String())
				}
			} else {
				expectHTTP(t, w, http.StatusOK)
				if w.Body.String() != "ok\n" {
					t.Errorf("unexpected readiness body: %q", w.Body.String())
				}
			}
			if pgCalls.Load() != 1 || (!tc.failPG && redisCalls.Load() != 1) {
				t.Errorf("readiness pings: PostgreSQL = %d, Redis = %d", pgCalls.Load(), redisCalls.Load())
			}
			if f.verifier.calls.Load() != 0 || f.stop.calls.Load() != 0 || f.posts.calls.Load() != 0 {
				t.Error("health endpoint invoked authentication or the post service")
			}
		})
	}
}
