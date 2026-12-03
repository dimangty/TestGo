package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestDeadlineRespondsWhileServiceUnwinds(t *testing.T) {
	finished := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	h := withResponseDeadline(time.Millisecond, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		<-release
		close(finished)
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/posts", nil))
	var body errorResponse
	if w.Code != http.StatusGatewayTimeout || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Code != 4 {
		t.Fatalf("wanted JSON 504 while the service was still running, got %d %s", w.Code, w.Body.String())
	}
	select {
	case <-finished:
		t.Fatal("test did not hold the service after the deadline")
	default:
	}
}
