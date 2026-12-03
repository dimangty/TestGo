// Package http serves the MyPosts HTTP/JSON API.
package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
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
	mux.Handle("POST /v1/auth/register", s.handle(false, s.credentials(s.auth.CreateUser)))
	mux.Handle("POST /v1/auth/login", s.handle(false, s.credentials(s.auth.LoginUser)))
	mux.Handle("POST /v1/auth/refresh", s.handle(false, s.refresh))
	mux.Handle("POST /v1/auth/logout", s.handle(true, s.logout))
	mux.Handle("GET /v1/posts", s.handle(true, s.listPosts))
	mux.Handle("GET /v1/posts/{post_id}", s.handle(true, s.getPost))
	mux.Handle("POST /v1/posts", s.handle(true, s.createPost))
	mux.Handle("PATCH /v1/posts/{post_id}", s.handle(true, s.updatePost))
	mux.Handle("DELETE /v1/posts/{post_id}", s.handle(true, s.deletePost))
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
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := uuid.NewString()
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("Cache-Control", "no-store")
		if r.ContentLength > maxBodyBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if r.Body != nil {
			limited := http.MaxBytesReader(w, r.Body, maxBodyBytes)
			defer limited.Close()
			body, err := io.ReadAll(limited)
			if err != nil {
				var limitErr *http.MaxBytesError
				if errors.As(err, &limitErr) {
					http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				} else {
					http.Error(w, "could not read request body", http.StatusBadRequest)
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
		if r.URL.Path != path.Clean(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
				return
			}
		}
		mux.ServeHTTP(w, r.WithContext(domain.WithRequestID(r.Context(), id)))
	})
}

type action func(context.Context, domain.Principal) (any, error)
type endpoint func(*http.Request) (action, error)

func (s *api) handle(protected bool, prepare endpoint) http.Handler {
	return withResponseDeadline(5*time.Second, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		ctx := r.Context()
		if r.Method == http.MethodHead {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		var principal domain.Principal
		var result any
		call, err := prepare(r)
		if err == nil && protected {
			principal, err = s.authenticate(r)
		}
		if err == nil {
			result, err = call(ctx, principal)
		}
		status := http.StatusOK
		if err != nil {
			status = writeError(w, err)
		} else {
			writeJSON(w, status, result)
		}
		s.log.InfoContext(ctx, "request completed", "route", r.Pattern, "status", status,
			"request_id", domain.RequestID(ctx), "duration", time.Since(started))
	}))
}

// TimeoutHandler owns the asynchronous response buffer. Translate its own
// timeout (which has no application Content-Type) to the public JSON 504.
func withResponseDeadline(budget time.Duration, handler http.Handler) http.Handler {
	timed := http.TimeoutHandler(handler, budget, "{\"code\":4,\"message\":\"deadline exceeded\"}\n")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		timed.ServeHTTP(deadlineWriter{w}, r)
	})
}

type deadlineWriter struct{ http.ResponseWriter }

func (w deadlineWriter) WriteHeader(status int) {
	if status == http.StatusServiceUnavailable && w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
		status = http.StatusGatewayTimeout
	}
	w.ResponseWriter.WriteHeader(status)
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
