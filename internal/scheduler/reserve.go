package scheduler

import (
	"context"
	"fmt"
)

// Reserve leases a matching device. If none is free it fails with
// ErrNoDevice (waiting is added in Phase 1.3).
func (s *Scheduler) Reserve(ctx context.Context, req ReserveRequest) (Lease, error) {
	if req.Owner == "" {
		return Lease{}, fmt.Errorf("reserve: owner is required: %w", ErrInvalidArgument)
	}
	ttl, err := s.checkTTL(req.TTL)
	if err != nil {
		return Lease{}, fmt.Errorf("reserve: %w", err)
	}
	return s.tryReserve(ctx, req, ttl)
}
