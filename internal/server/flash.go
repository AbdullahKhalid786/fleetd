package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// MaxImageSize is the largest user firmware Flash accepts. An ESP32 merged image is 4 MiB, just
// over gRPC's default 4 MiB message limit, so fleetd and the agent raise their limits to this.
const MaxImageSize = 16 << 20

// FlashTimeout bounds one relayed Flash (measured ESP32 flash: ~27 s).
const FlashTimeout = 5 * time.Minute

// activeLease looks up an active lease, checks its token, and returns the device and its host.
func (s *FleetServer) activeLease(ctx context.Context, leaseID string, token int64) (deviceID, host string, err error) {
	var leaseToken int64
	var released bool
	err = s.pool.QueryRow(ctx, `SELECT l.device_id, d.host_id, l.fencing_token, l.released_at IS NOT NULL
		FROM leases l JOIN devices d ON d.id = l.device_id WHERE l.id::text = $1`, leaseID).
		Scan(&deviceID, &host, &leaseToken, &released)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", "", status.Error(codes.NotFound, "lease not found")
	case err != nil:
		s.log.Error("lease lookup failed", "lease_id", leaseID, "err", err)
		return "", "", status.Error(codes.Internal, "lease lookup failed")
	case released || leaseToken != token:
		return "", "", status.Error(codes.FailedPrecondition, "lease not active or fencing token mismatch")
	}
	return deviceID, host, nil
}

// Flash relays user firmware to the agent holding the leased device and streams coarse progress.
// The device is marked needs_reflash first, so whatever happens, the golden image is restored on
// release.
func (s *FleetServer) Flash(req *fleetdv1.FlashRequest, stream grpc.ServerStreamingServer[fleetdv1.FlashResponse]) error {
	ctx := stream.Context()
	if len(req.GetImage()) == 0 {
		return status.Error(codes.InvalidArgument, "image is required (use Release with mark_dirty to restore golden)")
	}
	if s.Agents == nil {
		return status.Error(codes.Unavailable, "no agent server")
	}
	deviceID, host, err := s.activeLease(ctx, req.GetLeaseId(), req.GetFencingToken())
	if err != nil {
		return err
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("lease_id", req.GetLeaseId()), attribute.String("device_id", deviceID))
	if err := store.MarkNeedsReflash(ctx, s.pool, deviceID); err != nil {
		return status.Error(codes.Internal, "mark dirty failed")
	}
	if err := stream.Send(&fleetdv1.FlashResponse{Stage: "sending to agent", Percent: 0}); err != nil {
		return err
	}
	dctx, cancel := context.WithTimeout(ctx, FlashTimeout)
	defer cancel()
	res, err := s.Agents.Dispatch(dctx, host, &fleetdv1.Command{DeviceId: deviceID, FencingToken: req.GetFencingToken(),
		Action: &fleetdv1.Command_Flash{Flash: &fleetdv1.Flash{Image: req.GetImage()}}})
	if err != nil {
		return status.Error(codes.Unavailable, fmt.Sprintf("agent: %v", err))
	}
	if res.GetStatus() != fleetdv1.CommandStatus_COMMAND_STATUS_OK {
		code := codes.Aborted
		if res.GetStatus() == fleetdv1.CommandStatus_COMMAND_STATUS_STALE_TOKEN {
			code = codes.FailedPrecondition
		}
		return status.Error(code, fmt.Sprintf("flash failed (%s): %s", res.GetStatus(), res.GetError()))
	}
	s.log.Info("flashed user firmware", "lease_id", req.GetLeaseId(), "device", deviceID, "bytes", len(req.GetImage()))
	return stream.Send(&fleetdv1.FlashResponse{Stage: "done", Percent: 100})
}
