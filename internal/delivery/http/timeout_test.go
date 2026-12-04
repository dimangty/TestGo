package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"myposts/internal/domain"
)

func TestDeadlineWrapperRetainsJSONOnParentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		defer close(release)
		h := withResponseDeadline(time.Second, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			<-release
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/posts", nil))
		assertInterruption(t, w, 499, 1, "request canceled")
	})
}

func TestDeadlineWrapperRetainsJSONWhenHandlerReturnsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		h := withResponseDeadline(time.Second, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			writeError(w, r.Context().Err())
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/posts", nil))
		assertInterruption(t, w, 499, 1, "request canceled")
	})
}

func TestCanceledEndpointDoesNotBufferDependencyFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := (&api{}).endpointHandler(false, func(*http.Request) (action, error) {
		return func(context.Context, domain.Principal) (any, error) {
			cancel()
			return nil, domain.ErrUnavailable
		}, nil
	})
	// Inspect what TimeoutHandler would forward if the buffered endpoint
	// response won its select against context completion.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/auth/logout", nil))
	assertInterruption(t, w, 499, 1, "request canceled")
}

func TestDeadlineRespondsWhileServiceUnwinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		finished := make(chan struct{})
		release := make(chan struct{})
		defer func() {
			close(release)
			<-finished
			synctest.Wait()
		}()
		h := withResponseDeadline(time.Millisecond, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			<-release
			close(finished)
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/posts", nil))
		assertInterruption(t, w, http.StatusGatewayTimeout, 4, "deadline exceeded")
		select {
		case <-finished:
			t.Fatal("test did not hold the service after the deadline")
		default:
		}
	})
}

func assertInterruption(t *testing.T, w *httptest.ResponseRecorder, status, code int, message string) {
	t.Helper()
	var body errorResponse
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != code || body.Message != message {
		t.Fatalf("want HTTP %d with JSON code %d and message %q; got %d %q", status, code, message, w.Code, w.Body.String())
	}
	if got := w.Result().Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q; want application/json", got)
	}
}
