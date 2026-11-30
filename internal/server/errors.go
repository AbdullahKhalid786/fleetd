package server

import (
	"context"
	"errors"
	"log/slog"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AbdullahKhalid786/fleetd/internal/scheduler"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// toStatus converts a domain error into a gRPC status error (spec section 6).
// Unknown errors become INTERNAL with a generic message; the details are
// logged instead of being sent to the client.
func toStatus(log *slog.Logger, method string, err error) error {
	var code codes.Code
	switch {
	case errors.Is(err, scheduler.ErrInvalidArgument):
		code = codes.InvalidArgument
	// Checked before the context errors: a Reserve that times out wraps
	// both ErrNoDevice and context.DeadlineExceeded.
	case errors.Is(err, scheduler.ErrNoDevice):
		code = codes.ResourceExhausted
	case errors.Is(err, scheduler.ErrStaleToken):
		code = codes.FailedPrecondition
	case errors.Is(err, scheduler.ErrLeaseNotFound), errors.Is(err, store.ErrDeviceNotFound):
		code = codes.NotFound
	case errors.Is(err, context.DeadlineExceeded):
		code = codes.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		code = codes.Canceled
	default:
		log.Error("request failed", "method", method, "err", err)
		return status.Error(codes.Internal, "internal error")
	}
	return status.Error(code, err.Error())
}
