// Package scheduler hands out devices: Reserve, Renew and Release with
// fencing tokens, waiting for a free device via LISTEN/NOTIFY, and the
// reaper that expires abandoned leases. PostgreSQL is the only source of
// truth; a Scheduler holds no state that matters across a crash.
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// Sentinel errors. The gRPC layer maps them to status codes.
var (
	// ErrNoDevice: no device matched before the caller's deadline.
	ErrNoDevice = errors.New("no matching device available")
	// ErrStaleToken: the lease is no longer active or the token doesn't match.
	ErrStaleToken = errors.New("stale or mismatched fencing token")
	// ErrLeaseNotFound: no lease with that ID exists.
	ErrLeaseNotFound = errors.New("lease not found")
	// ErrInvalidArgument: the request itself is invalid (bad TTL, no owner).
	ErrInvalidArgument = errors.New("invalid argument")
)

// Config tunes a Scheduler. Zero fields take the defaults below.
type Config struct {
	DefaultTTL  time.Duration // used when a request has no TTL (default 30m)
	MaxTTL      time.Duration // longest allowed TTL (default 4h)
	ExpiryGrace time.Duration // reaper waits this long past expires_at (default 30s)
	// PollInterval is a fallback re-check while Reserve waits, in case a
	// notification is missed while the listener reconnects (default 2s).
	PollInterval time.Duration
}

func (c Config) withDefaults() Config {
	if c.DefaultTTL == 0 {
		c.DefaultTTL = 30 * time.Minute
	}
	if c.MaxTTL == 0 {
		c.MaxTTL = 4 * time.Hour
	}
	if c.ExpiryGrace == 0 {
		c.ExpiryGrace = 30 * time.Second
	}
	if c.PollInterval == 0 {
		c.PollInterval = 2 * time.Second
	}
	return c
}

// Scheduler implements leasing on top of the store.
type Scheduler struct {
	pool     *pgxpool.Pool
	listener *Listener // may be nil: Reserve then never waits
	cfg      Config
}

// New returns a Scheduler. listener may be nil.
func New(pool *pgxpool.Pool, listener *Listener, cfg Config) *Scheduler {
	return &Scheduler{pool: pool, listener: listener, cfg: cfg.withDefaults()}
}

// Lease is an active or past lease.
type Lease struct {
	ID           string
	DeviceID     string
	Owner        string
	FencingToken int64
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// ReserveRequest asks for a device.
type ReserveRequest struct {
	Model  string            // empty matches any model
	Labels map[string]string // every pair must match the device's labels
	TTL    time.Duration     // 0 means Config.DefaultTTL
	Owner  string            // required: who holds the lease
}

func (s *Scheduler) checkTTL(ttl time.Duration) (time.Duration, error) {
	switch {
	case ttl == 0:
		return s.cfg.DefaultTTL, nil
	case ttl < 0:
		return 0, fmt.Errorf("ttl %v is negative: %w", ttl, ErrInvalidArgument)
	case ttl > s.cfg.MaxTTL:
		return 0, fmt.Errorf("ttl %v exceeds maximum %v: %w", ttl, s.cfg.MaxTTL, ErrInvalidArgument)
	}
	return ttl, nil
}

// tryReserve makes one attempt, in one transaction:
//  1. pick the least recently used AVAILABLE device that matches, locking
//     it; SKIP LOCKED makes concurrent Reserves pick different devices
//     instead of queueing behind each other;
//  2. move it to LEASED (which increments its fencing token);
//  3. insert the lease carrying that token.
//
// It returns ErrNoDevice if nothing matches right now.
func (s *Scheduler) tryReserve(ctx context.Context, req ReserveRequest, ttl time.Duration) (Lease, error) {
	labels, err := json.Marshal(nonNil(req.Labels))
	if err != nil {
		return Lease{}, fmt.Errorf("reserve: encode labels: %w", err)
	}
	var lease Lease
	err = store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `SELECT id FROM devices
			WHERE state = 'AVAILABLE' AND ($1 = '' OR model = $1) AND labels @> $2::jsonb
			ORDER BY last_used_at NULLS FIRST, id
			LIMIT 1 FOR UPDATE SKIP LOCKED`, req.Model, string(labels)).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoDevice
		}
		if err != nil {
			return fmt.Errorf("select device: %w", err)
		}
		d, err := store.TransitionDevice(ctx, tx, id, fleet.Available, fleet.Leased)
		if err != nil {
			return err
		}
		lease = Lease{DeviceID: id, Owner: req.Owner, FencingToken: d.FencingToken}
		// Read the clock once so expires_at - created_at is exactly ttl.
		return tx.QueryRow(ctx, `INSERT INTO leases (device_id, owner, fencing_token, created_at, expires_at)
			SELECT $1, $2, $3, ts, ts + make_interval(secs => $4) FROM (SELECT clock_timestamp() AS ts) now
			RETURNING id::text, created_at, expires_at`,
			id, req.Owner, d.FencingToken, ttl.Seconds()).Scan(&lease.ID, &lease.CreatedAt, &lease.ExpiresAt)
	})
	if err != nil {
		return Lease{}, fmt.Errorf("reserve: %w", err)
	}
	return lease, nil
}

// Renew extends an active lease to now + ttl. It fails with ErrStaleToken
// if the lease has ended or token isn't the lease's token.
//
// A lease past expires_at but not yet reaped (inside the grace period) is
// still active and can be renewed: the device is still LEASED to this
// holder and nobody else can have it.
func (s *Scheduler) Renew(ctx context.Context, leaseID string, token int64, ttl time.Duration) (Lease, error) {
	ttl, err := s.checkTTL(ttl)
	if err != nil {
		return Lease{}, fmt.Errorf("renew: %w", err)
	}
	var lease Lease
	err = store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := checkLease(ctx, tx, leaseID, token); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `UPDATE leases SET expires_at = clock_timestamp() + make_interval(secs => $2)
			WHERE id = $1
			RETURNING id::text, device_id, owner, fencing_token, created_at, expires_at`,
			leaseID, ttl.Seconds()).Scan(&lease.ID, &lease.DeviceID, &lease.Owner,
			&lease.FencingToken, &lease.CreatedAt, &lease.ExpiresAt)
	})
	if err != nil {
		return Lease{}, fmt.Errorf("renew %s: %w", leaseID, err)
	}
	return lease, nil
}

// Release ends an active lease and moves the device to RECOVERING for
// cleanup. markDirty makes the cleanup reflash the golden image.
func (s *Scheduler) Release(ctx context.Context, leaseID string, token int64, markDirty bool) error {
	err := store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		// Find the device without locking the lease, so we can lock the
		// device first (lock order: device, then lease).
		var deviceID string
		err := tx.QueryRow(ctx, "SELECT device_id FROM leases WHERE id = $1", leaseID).Scan(&deviceID)
		if err := leaseLookupErr(err); err != nil {
			return err
		}
		if _, err := store.LockDevice(ctx, tx, deviceID); err != nil {
			return err
		}
		if err := checkLease(ctx, tx, leaseID, token); err != nil {
			return err
		}
		if markDirty {
			if err := store.MarkNeedsReflash(ctx, tx, deviceID); err != nil {
				return err
			}
		}
		// Ends the lease and bumps the fencing token.
		_, err = store.TransitionDevice(ctx, tx, deviceID, fleet.Leased, fleet.Recovering)
		return err
	})
	if err != nil {
		return fmt.Errorf("release %s: %w", leaseID, err)
	}
	return nil
}

// checkLease locks the lease row and verifies it is active and token
// matches. An active lease always belongs to a LEASED device (leaving
// LEASED ends the lease), so this check alone fences stale holders.
func checkLease(ctx context.Context, tx pgx.Tx, leaseID string, token int64) error {
	var leaseToken int64
	var released bool
	err := tx.QueryRow(ctx, `SELECT fencing_token, released_at IS NOT NULL FROM leases
		WHERE id = $1 FOR UPDATE`, leaseID).Scan(&leaseToken, &released)
	if err := leaseLookupErr(err); err != nil {
		return err
	}
	if released {
		return fmt.Errorf("lease has ended: %w", ErrStaleToken)
	}
	if token != leaseToken {
		return fmt.Errorf("token %d does not match lease: %w", token, ErrStaleToken)
	}
	return nil
}

// leaseLookupErr turns "no row" and "not a valid UUID" into ErrLeaseNotFound.
func leaseLookupErr(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || (errors.As(err, &pgErr) && pgErr.Code == "22P02") {
		return ErrLeaseNotFound
	}
	return fmt.Errorf("look up lease: %w", err)
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
