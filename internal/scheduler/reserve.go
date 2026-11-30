package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Reserve leases a matching device. If none is free it waits, woken by the
// Listener whenever a device becomes AVAILABLE, and retries until ctx is
// done; then it fails with an error wrapping both ErrNoDevice and the
// context error. Without a Listener it never waits.
func (s *Scheduler) Reserve(ctx context.Context, req ReserveRequest) (Lease, error) {
	if req.Owner == "" {
		return Lease{}, fmt.Errorf("reserve: owner is required: %w", ErrInvalidArgument)
	}
	ttl, err := s.checkTTL(req.TTL)
	if err != nil {
		return Lease{}, fmt.Errorf("reserve: %w", err)
	}
	for {
		lease, retry, err := s.reserveOrWait(ctx, req, ttl)
		if !retry {
			return lease, err
		}
	}
}

// reserveOrWait makes one attempt and, if nothing was free, waits for a
// wake-up. retry is true when the caller should try again.
func (s *Scheduler) reserveOrWait(ctx context.Context, req ReserveRequest, ttl time.Duration) (lease Lease, retry bool, err error) {
	if s.listener == nil {
		lease, err = s.tryReserve(ctx, req, ttl)
		return lease, false, err
	}
	// Subscribe BEFORE trying: a device freed between our failed attempt
	// and the start of waiting would otherwise be a lost wake-up.
	wake, unsubscribe := s.listener.Subscribe()
	defer unsubscribe()

	lease, err = s.tryReserve(ctx, req, ttl)
	if !errors.Is(err, ErrNoDevice) {
		return lease, false, err
	}

	poll := time.NewTimer(s.cfg.PollInterval)
	defer poll.Stop()
	select {
	case <-ctx.Done():
		return Lease{}, false, fmt.Errorf("reserve: %w: %w", ErrNoDevice, ctx.Err())
	case <-wake:
	case <-poll.C:
	}
	return Lease{}, true, nil
}
