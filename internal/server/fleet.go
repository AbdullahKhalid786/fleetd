// Package server implements fleetd's gRPC services on top of the
// scheduler and store. Handlers only validate, convert and map errors.
package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/scheduler"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/telemetry"
)

// FleetServer implements fleetdv1.FleetServiceServer. Embedding
// UnimplementedFleetServiceServer makes Flash and Console return
// codes.Unimplemented until Phase 7.
type FleetServer struct {
	fleetdv1.UnimplementedFleetServiceServer
	pool  *pgxpool.Pool
	sched *scheduler.Scheduler
	log   *slog.Logger
	// Metrics may be nil (metrics off); its methods are nil-safe.
	Metrics *telemetry.Metrics
	// Agents relays Flash and Console to agents; nil means those RPCs are unavailable.
	Agents *AgentServer
}

// NewFleetServer returns a FleetServer.
func NewFleetServer(pool *pgxpool.Pool, sched *scheduler.Scheduler, log *slog.Logger) *FleetServer {
	return &FleetServer{pool: pool, sched: sched, log: log}
}

// Compile-time check that FleetServer implements the generated interface.
var _ fleetdv1.FleetServiceServer = (*FleetServer)(nil)

func (s *FleetServer) ListDevices(ctx context.Context, _ *fleetdv1.ListDevicesRequest) (*fleetdv1.ListDevicesResponse, error) {
	devices, err := store.ListDevices(ctx, s.pool)
	if err != nil {
		return nil, toStatus(s.log, "ListDevices", err)
	}
	resp := &fleetdv1.ListDevicesResponse{}
	for _, d := range devices {
		resp.Devices = append(resp.Devices, deviceToProto(d))
	}
	return resp, nil
}

func (s *FleetServer) Reserve(ctx context.Context, req *fleetdv1.ReserveRequest) (*fleetdv1.ReserveResponse, error) {
	start := time.Now()
	lease, err := s.sched.Reserve(ctx, reserveFromProto(req))
	s.Metrics.ObserveReserve(reserveResult(err), time.Since(start))
	if err != nil {
		return nil, toStatus(s.log, "Reserve", err)
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("lease_id", lease.ID), attribute.String("device_id", lease.DeviceID))
	return &fleetdv1.ReserveResponse{Lease: leaseToProto(lease)}, nil
}

func (s *FleetServer) Renew(ctx context.Context, req *fleetdv1.RenewRequest) (*fleetdv1.RenewResponse, error) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("lease_id", req.GetLeaseId()))
	lease, err := s.sched.Renew(ctx, req.GetLeaseId(), req.GetFencingToken(), req.GetTtl().AsDuration())
	if err != nil {
		return nil, toStatus(s.log, "Renew", err)
	}
	return &fleetdv1.RenewResponse{Lease: leaseToProto(lease)}, nil
}

func (s *FleetServer) Release(ctx context.Context, req *fleetdv1.ReleaseRequest) (*fleetdv1.ReleaseResponse, error) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("lease_id", req.GetLeaseId()))
	err := s.sched.Release(ctx, req.GetLeaseId(), req.GetFencingToken(), req.GetMarkDirty())
	if err != nil {
		return nil, toStatus(s.log, "Release", err)
	}
	return &fleetdv1.ReleaseResponse{}, nil
}

// reserveResult is the fleetd_leases_total label for a Reserve outcome.
func reserveResult(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, scheduler.ErrNoDevice):
		return "no_device"
	case errors.Is(err, scheduler.ErrInvalidArgument):
		return "invalid"
	default:
		return "error"
	}
}
