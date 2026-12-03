package http

import (
	"context"
	"errors"
	"net/http"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"myposts/internal/delivery/rpcstatus"
	"myposts/internal/domain"
)

func safeRPCError(_ context.Context, _ *runtime.ServeMux, _ runtime.Marshaler, w http.ResponseWriter, _ *http.Request, err error) {
	var override *runtime.HTTPStatusError
	if errors.As(err, &override) {
		err = override.Err
	}
	st := status.Convert(err)
	safe := rpcstatus.New(st.Code())
	if safe.Code() == codes.Unauthenticated {
		w.Header().Set("WWW-Authenticate", "Bearer")
		// Never reflect arbitrary diagnostic details. Rebuild the only details
		// this API publishes, without metadata supplied by an error producer.
		if details := st.Details(); len(details) == 1 {
			if info, ok := details[0].(*errdetails.ErrorInfo); ok && info.Domain == domain.Issuer {
				safe = rpcstatus.AccessError(info.Reason)
			}
		}
	}
	body, marshalErr := protojson.Marshal(safe.Proto())
	if marshalErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	code := runtime.HTTPStatusFromCode(safe.Code())
	if override != nil {
		code = override.HTTPStatus
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(body)
}
