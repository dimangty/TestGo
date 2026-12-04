package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"myposts/internal/domain"
)

type errorDetail struct {
	Type   string `json:"@type"`
	Reason string `json:"reason"`
	Domain string `json:"domain"`
}

type errorResponse struct {
	Code    int           `json:"code"`
	Message string        `json:"message"`
	Details []errorDetail `json:"details,omitempty"`
}

var (
	errBodyRead         = errors.New("could not read request body")
	errBodyTooLarge     = errors.New("request body too large")
	errRouteNotFound    = errors.New("route not found")
	errMethodNotAllowed = errors.New("method not allowed")
)

// Keep published JSON codes for existing HTTP clients; they are independent
// of the HTTP status and no underlying error text is exposed.
func writeError(w http.ResponseWriter, err error) {
	var status, code int
	var message, reason string
	switch {
	case errors.Is(err, context.Canceled):
		status, code, message = 499, 1, "request canceled"
	case errors.Is(err, context.DeadlineExceeded):
		status, code, message = http.StatusGatewayTimeout, 4, "deadline exceeded"
	case errors.Is(err, domain.ErrInvalidArgument):
		status, code, message = http.StatusBadRequest, 3, "invalid argument"
	case errors.Is(err, errBodyRead):
		status, code, message = http.StatusBadRequest, 3, "could not read request body"
	case errors.Is(err, domain.ErrAccessExpired), errors.Is(err, errAccessRevoked),
		errors.Is(err, domain.ErrUnauthenticated), errors.Is(err, domain.ErrUserNotFound), errors.Is(err, domain.ErrRefreshNotFound):
		status, code, message = http.StatusUnauthorized, 16, "invalid credentials or token"
		w.Header().Set("WWW-Authenticate", "Bearer")
		if errors.Is(err, domain.ErrAccessExpired) {
			reason = "ACCESS_TOKEN_EXPIRED"
		}
		if errors.Is(err, errAccessRevoked) {
			reason = "ACCESS_TOKEN_REVOKED"
		}
	case errors.Is(err, domain.ErrPostForbidden), errors.Is(err, domain.ErrDeviceForbidden):
		status, code, message = http.StatusForbidden, 7, "permission denied"
	case errors.Is(err, domain.ErrPostNotFound), errors.Is(err, errRouteNotFound):
		status, code, message = http.StatusNotFound, 5, "not found"
	case errors.Is(err, errMethodNotAllowed):
		status, code, message = http.StatusMethodNotAllowed, 12, "method not allowed"
	case errors.Is(err, domain.ErrLoginAlreadyExists):
		status, code, message = http.StatusConflict, 6, "login already exists"
	case errors.Is(err, errBodyTooLarge):
		status, code, message = http.StatusRequestEntityTooLarge, 8, "request body too large"
	case errors.Is(err, domain.ErrResourceExhausted):
		status, code, message = http.StatusTooManyRequests, 8, "resource exhausted"
	case errors.Is(err, domain.ErrUnavailable):
		status, code, message = http.StatusServiceUnavailable, 14, "service unavailable"
	default:
		status, code, message = http.StatusInternalServerError, 13, "internal error"
	}
	res := errorResponse{Code: code, Message: message}
	if reason != "" {
		res.Details = []errorDetail{{Type: "type.googleapis.com/google.rpc.ErrorInfo", Reason: reason, Domain: domain.Issuer}}
	}
	writeJSON(w, status, res)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
