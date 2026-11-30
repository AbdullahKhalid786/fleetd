package server

import (
	"google.golang.org/protobuf/types/known/timestamppb"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/scheduler"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// All conversions between protobuf messages and domain types live in this
// file, so nothing below the server layer imports generated code.

func stateToProto(s fleet.State) fleetdv1.DeviceState {
	switch s {
	case fleet.Available:
		return fleetdv1.DeviceState_DEVICE_STATE_AVAILABLE
	case fleet.Leased:
		return fleetdv1.DeviceState_DEVICE_STATE_LEASED
	case fleet.Recovering:
		return fleetdv1.DeviceState_DEVICE_STATE_RECOVERING
	case fleet.Quarantined:
		return fleetdv1.DeviceState_DEVICE_STATE_QUARANTINED
	case fleet.Offline:
		return fleetdv1.DeviceState_DEVICE_STATE_OFFLINE
	default:
		return fleetdv1.DeviceState_DEVICE_STATE_UNSPECIFIED
	}
}

func deviceToProto(d store.Device) *fleetdv1.Device {
	return &fleetdv1.Device{
		Id:                  d.ID,
		Model:               d.Model,
		HostId:              d.HostID,
		Labels:              d.Labels,
		State:               stateToProto(d.State),
		ConsecutiveFailures: int32(d.ConsecutiveFailures),
	}
}

func leaseToProto(l scheduler.Lease) *fleetdv1.Lease {
	return &fleetdv1.Lease{
		LeaseId:      l.ID,
		DeviceId:     l.DeviceID,
		Owner:        l.Owner,
		FencingToken: l.FencingToken,
		CreatedAt:    timestamppb.New(l.CreatedAt),
		ExpiresAt:    timestamppb.New(l.ExpiresAt),
	}
}

func reserveFromProto(r *fleetdv1.ReserveRequest) scheduler.ReserveRequest {
	return scheduler.ReserveRequest{
		Model:  r.GetModel(),
		Labels: r.GetLabels(),
		TTL:    r.GetTtl().AsDuration(), // nil Duration -> 0 -> default TTL
		Owner:  r.GetOwner(),
	}
}
