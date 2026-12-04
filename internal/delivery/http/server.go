// Package http serves the MyPosts HTTP/JSON API.
package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"myposts/internal/domain"
)

const maxBodyBytes = 1 << 20

type api struct {
	auth   authService
	posts  postService
	verify accessVerifier
	stop   domain.AccessTokenStopList
	log    *slog.Logger
}

func NewHandler(auth authService, posts postService, verify accessVerifier, stop domain.AccessTokenStopList,
	pgPing, redisPing func(context.Context) error, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	s := &api{auth: auth, posts: posts, verify: verify, stop: stop, log: logger}
	mux := http.NewServeMux()
	mux.Handle("/v1/auth/register", apiMethods{http.MethodPost: s.handle(false, s.credentials(s.auth.CreateUser))}.handler())
	mux.Handle("/v1/auth/login", apiMethods{http.MethodPost: s.handle(false, s.credentials(s.auth.LoginUser))}.handler())
	mux.Handle("/v1/auth/refresh", apiMethods{http.MethodPost: s.handle(false, s.refresh)}.handler())
	mux.Handle("/v1/auth/logout", apiMethods{http.MethodPost: s.handle(true, s.logout)}.handler())
	mux.Handle("/v1/posts", apiMethods{
		http.MethodGet:  s.handle(true, s.listPosts),
		http.MethodPost: s.handle(true, s.createPost),
	}.handler())
	mux.Handle("/v1/posts/{post_id}", apiMethods{
		http.MethodGet:    s.handle(true, s.getPost),
		http.MethodPatch:  s.handle(true, s.updatePost),
		http.MethodDelete: s.handle(true, s.deletePost),
	}.handler())
	mux.HandleFunc("/", writeRouteNotFound)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if pgPing == nil || redisPing == nil || pgPing(ctx) != nil || redisPing(ctx) != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	return s.observeRequests(mux)
}

func (s *api) observeRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		id := uuid.NewString()
		ctx := domain.WithRequestID(r.Context(), id)
		r = r.WithContext(ctx)
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("Cache-Control", "no-store")
		if !isAPIRequest(r) {
			validateAndRoute(w, w, r, next)
			return
		}
		observed := &statusWriter{ResponseWriter: w}
		validateAndRoute(observed, w, r, next)
		// The mux assigns Pattern before starting the deadline wrapper. The
		// wrapper's worker uses its own request copy and buffered writer.
		route := r.Pattern
		if route == "" || route == "/" {
			route = "unmatched"
		}
		s.log.InfoContext(ctx, "request completed", "method", r.Method, "route", route, "status", observed.status,
			"request_id", id, "duration", time.Since(started))
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func validateAndRoute(w, transport http.ResponseWriter, r *http.Request, next http.Handler) {
	if r.ContentLength > maxBodyBytes {
		writeError(w, errBodyTooLarge)
		return
	}
	if r.Body != nil {
		// MaxBytesReader needs the original writer to notify net/http when
		// a streamed body exceeds the limit.
		limited := http.MaxBytesReader(transport, r.Body, maxBodyBytes)
		defer limited.Close()
		body, err := io.ReadAll(limited)
		if err != nil {
			var limitErr *http.MaxBytesError
			if errors.As(err, &limitErr) {
				writeError(w, errBodyTooLarge)
			} else {
				writeError(w, errBodyRead)
			}
			return
		}
		if !utf8.Valid(body) || !validUnicodeEscapes(body) {
			writeError(w, domain.ErrInvalidArgument)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	if len(r.Header.Values("X-HTTP-Method-Override")) != 0 || !validURL(r.URL) {
		writeError(w, domain.ErrInvalidArgument)
		return
	}
	// RawPath records a different spelling from the default escaping of
	// Path. Reject API aliases such as %70osts and encoded separators before
	// ServeMux can match them by unescaping individual segments.
	if r.URL.Path != path.Clean(r.URL.Path) || (isAPIRequest(r) && r.URL.RawPath != "") {
		writeRouteNotFound(w, r)
		return
	}
	if (r.URL.Path == "/healthz" || r.URL.Path == "/readyz") && r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	next.ServeHTTP(w, r)
}

func isAPIPath(p string) bool {
	return p == "/v1" || strings.HasPrefix(p, "/v1/")
}

func isAPIRequest(r *http.Request) bool {
	return isAPIPath(r.URL.Path) || isAPIPath(path.Clean(r.URL.Path))
}

func writeRouteNotFound(w http.ResponseWriter, r *http.Request) {
	if isAPIRequest(r) {
		writeError(w, errRouteNotFound)
		return
	}
	http.NotFound(w, r)
}

// ServeMux matches the path and binds wildcards; dispatch only explicit
// methods here so neither dispatch nor Allow implicitly includes HEAD.
type apiMethods map[string]http.Handler

func (methods apiMethods) handler() http.Handler {
	allow := strings.Join(slices.Sorted(maps.Keys(methods)), ", ")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, ok := methods[r.Method]; ok {
			h.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Allow", allow)
		writeError(w, errMethodNotAllowed)
	})
}

type action func(context.Context, domain.Principal) (any, error)
type endpoint func(*http.Request) (action, error)

func (s *api) handle(protected bool, prepare endpoint) http.Handler {
	return withResponseDeadline(5*time.Second, s.endpointHandler(protected, prepare))
}

func (s *api) endpointHandler(protected bool, prepare endpoint) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var principal domain.Principal
		var result any
		call, err := prepare(r)
		if err == nil && protected {
			principal, err = s.authenticate(r)
		}
		if err == nil {
			result, err = call(ctx, principal)
		}
		if err != nil {
			// A dependency can report an error while unwinding. If the
			// request was interrupted, keep the buffered error consistent
			// with the response TimeoutHandler would send on interruption.
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			}
			writeError(w, err)
		} else {
			writeJSON(w, http.StatusOK, result)
		}
	}
}

const timeoutHandlerDeadlineBody = "deadline exceeded"

// TimeoutHandler owns the asynchronous response buffer. Translate its bare
// 503 to the JSON error for the interruption it actually observed.
func withResponseDeadline(budget time.Duration, handler http.Handler) http.Handler {
	timed := http.TimeoutHandler(handler, budget, timeoutHandlerDeadlineBody)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dst := &deadlineWriter{ResponseWriter: w}
		timed.ServeHTTP(dst, r)
		if dst.interruption != nil {
			writeError(w, dst.interruption)
		}
	})
}

type deadlineWriter struct {
	http.ResponseWriter
	interruption error
}

func (w *deadlineWriter) WriteHeader(status int) {
	if status == http.StatusServiceUnavailable && w.Header().Get("Content-Type") == "" {
		// Both TimeoutHandler interruption paths write a bare 503, but only
		// DeadlineExceeded writes the configured body. Use that signal rather
		// than inspecting the parent, which might be canceled after a timeout.
		w.interruption = context.Canceled
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	if w.interruption != nil {
		if string(p) == timeoutHandlerDeadlineBody {
			w.interruption = context.DeadlineExceeded
		}
		return len(p), nil // writeError will encode the public body.
	}
	return w.ResponseWriter.Write(p)
}

func validURL(u *url.URL) bool {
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

// JSON request objects contain only named strings or null. Decode explicitly
// so unknown or repeated fields and trailing documents cannot reach services.
func decodeFields(r *http.Request, names ...string) (map[string]*string, error) {
	if r.Body == nil {
		return nil, domain.ErrInvalidArgument
	}
	d := json.NewDecoder(r.Body)
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return nil, domain.ErrInvalidArgument
	}
	fields := make(map[string]*string, len(names))
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		switch key {
		case "userIdentifyString":
			key = "user_identify_string"
		case "refreshToken":
			key = "refresh_token"
		}
		if err != nil || !ok || !slices.Contains(names, key) {
			return nil, domain.ErrInvalidArgument
		}
		if _, found := fields[key]; found {
			return nil, domain.ErrInvalidArgument
		}
		var value *string
		if err := d.Decode(&value); err != nil {
			return nil, domain.ErrInvalidArgument
		}
		fields[key] = value
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') {
		return nil, domain.ErrInvalidArgument
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, domain.ErrInvalidArgument
	}
	return fields, nil
}

// encoding/json replaces unmatched UTF-16 surrogates. Reject them explicitly
// so a request cannot silently change the text (or password) it supplied.
func validUnicodeEscapes(b []byte) bool {
	for i := 0; i+1 < len(b); i++ {
		if b[i] != '\\' {
			continue
		}
		i++
		if b[i] != 'u' {
			continue
		}
		if i+4 >= len(b) {
			return false
		}
		n, err := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
		if err != nil || n >= 0xdc00 && n <= 0xdfff {
			return false
		}
		i += 4
		if n < 0xd800 || n > 0xdbff {
			continue
		}
		if i+6 >= len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
			return false
		}
		low, err := strconv.ParseUint(string(b[i+3:i+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

func field(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
