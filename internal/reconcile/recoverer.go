// Package reconcile holds fleetd's level-triggered control loops: the
// Recoverer (drives RECOVERING devices to AVAILABLE or QUARANTINED) and the
// Reconciler (spec section 10). Each pass compares desired and actual
// state from scratch, so missed events and restarts correct themselves.
package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Dispatcher sends a command to a host's agent and waits for the result.
// server.AgentServer implements it; tests use a fake. Defining the
// interface here, where it is used, keeps reconcile independent of the
// gRPC server package.
type Dispatcher interface {
	Dispatch(ctx context.Context, hostID string, cmd *fleetdv1.Command) (*fleetdv1.CommandResult, error)
	Connected(hostID string) bool
}

// Recoverer finds RECOVERING devices and asks their agents to run the
// recovery ladder, then applies the outcome:
//
//	OK             -> AVAILABLE (NOTIFY wakes waiting Reserves)
//	FAILED         -> QUARANTINED (every step failed)
//	UNKNOWN_DEVICE -> OFFLINE (the agent no longer has it)
//
// Errors (agent disconnected, timeout) leave the device RECOVERING; the
// next pass retries. fleetd owns every state change; the agent only does
// the hardware work.
type Recoverer struct {
	pool     *pgxpool.Pool
	disp     Dispatcher
	log      *slog.Logger
	interval time.Duration
	timeout  time.Duration
	// Metrics may be nil; its methods are nil-safe.
	Metrics *telemetry.Metrics

	mu       sync.Mutex
	inFlight map[string]bool // device IDs with a Recover outstanding
	wg       sync.WaitGroup
}

// NewRecoverer returns a Recoverer that scans every interval and gives
// each Recover command up to timeout.
func NewRecoverer(pool *pgxpool.Pool, disp Dispatcher, log *slog.Logger, interval, timeout time.Duration) *Recoverer {
	return &Recoverer{pool: pool, disp: disp, log: log, interval: interval, timeout: timeout,
		inFlight: map[string]bool{}}
}

// Run scans until ctx is cancelled, then waits for outstanding recoveries
// to give up and returns nil.
func (r *Recoverer) Run(ctx context.Context) error {
	defer r.wg.Wait()
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		r.RunOnce(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// RunOnce starts a recovery for every RECOVERING device whose agent is
// connected and that isn't already being recovered. It doesn't wait for
// them to finish.
func (r *Recoverer) RunOnce(ctx context.Context) {
	devices, err := store.ListDevicesInState(ctx, r.pool, fleet.Recovering)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Error("recoverer scan failed", "err", err)
		}
		return
	}
	for _, d := range devices {
		if !r.disp.Connected(d.HostID) || !r.claim(d.ID) {
			continue
		}
		r.wg.Go(func() {
			defer r.release(d.ID)
			r.recover(ctx, d)
		})
	}
}

func (r *Recoverer) claim(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inFlight[id] {
		return false
	}
	r.inFlight[id] = true
	return true
}

func (r *Recoverer) release(id string) {
	r.mu.Lock()
	delete(r.inFlight, id)
	r.mu.Unlock()
}

func (r *Recoverer) recover(ctx context.Context, d store.Device) {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	ctx, span := otel.Tracer("fleetd").Start(ctx, "recover",
		trace.WithAttributes(attribute.String("device_id", d.ID), attribute.Bool("reflash", d.NeedsReflash)))
	defer span.End()
	cmd := &fleetdv1.Command{
		DeviceId: d.ID,
		// The device's current token: one higher than the last lease's, so
		// the agent will reject anything the old holder still sends.
		FencingToken: d.FencingToken,
		Action:       &fleetdv1.Command_Recover{Recover: &fleetdv1.Recover{Reflash: d.NeedsReflash}},
	}
	start := time.Now()
	res, err := r.disp.Dispatch(ctx, d.HostID, cmd)
	if err != nil {
		r.Metrics.ObserveRecovery("unknown", "error", time.Since(start))
		if ctx.Err() == nil || errors.Is(err, context.DeadlineExceeded) {
			r.log.Warn("recover dispatch failed; will retry", "device", d.ID, "err", err)
		}
		return
	}

	var to fleet.State
	switch res.GetStatus() {
	case fleetdv1.CommandStatus_COMMAND_STATUS_OK:
		to = fleet.Available
	case fleetdv1.CommandStatus_COMMAND_STATUS_FAILED:
		to = fleet.Quarantined
	case fleetdv1.CommandStatus_COMMAND_STATUS_UNKNOWN_DEVICE:
		to = fleet.Offline
	default:
		// STALE_TOKEN here would mean the agent has seen a higher token than
		// the database holds (e.g. a restored backup). Retrying won't help,
		// so it needs a human; leave the device RECOVERING and say so.
		r.log.Error("recover rejected by agent", "device", d.ID, "status", res.GetStatus().String(), "error", res.GetError())
		return
	}
	r.Metrics.ObserveRecovery(res.GetRecoveryStep(), to.String(), time.Since(start))
	// Move only if still RECOVERING: the reconciler may have moved it
	// OFFLINE meanwhile, and that decision wins.
	_, err = store.Move(ctx, r.pool, d.ID, fleet.Recovering, to)
	switch {
	case err == nil:
		r.log.Info("recovery finished", "device", d.ID, "result", to.String(), "step", res.GetRecoveryStep(), "error", res.GetError())
	case errors.Is(err, store.ErrStateMismatch):
	default:
		r.log.Error("apply recovery result failed", "device", d.ID, "err", err)
	}
}
