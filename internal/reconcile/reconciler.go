package reconcile

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// HostReport is what fleetd currently knows about one agent host.
type HostReport struct {
	HostID    string
	Connected bool
	LastSeen  time.Time         // last message of any kind from the host
	Devices   []store.NewDevice // inventory from the latest Hello
}

// Reporter gives the reconciler the agents' view of the world.
// server.AgentServer implements it.
type Reporter interface {
	Reports() []HostReport
	Started() time.Time // when fleetd started; the baseline for never-seen hosts
}

// LeaseExpirer is scheduler.Scheduler's ExpireLeases.
type LeaseExpirer interface {
	ExpireLeases(ctx context.Context) (int, error)
}

// Reconciler implements spec section 10. Every pass compares the database
// with the latest agent reports and fixes any difference:
//
//	LEASED with an expired lease                 -> RECOVERING (via ExpireLeases)
//	AVAILABLE/LEASED/RECOVERING, host silent     -> OFFLINE
//	AVAILABLE/LEASED/RECOVERING, connected agent
//	  doesn't report it                          -> OFFLINE
//	reported by an agent but not in the database -> registered as RECOVERING
//	OFFLINE, reported again by a live agent      -> RECOVERING
//
// It is level-triggered: it never relies on having seen an event, only on
// current state, so a missed event or a fleetd restart is corrected on the
// next pass.
type Reconciler struct {
	pool     *pgxpool.Pool
	reporter Reporter
	expirer  LeaseExpirer
	log      *slog.Logger
	interval time.Duration // default 15s
	silence  time.Duration // default 60s: a host quiet this long is offline
	now      func() time.Time
}

// NewReconciler returns a Reconciler. Zero durations take the defaults.
func NewReconciler(pool *pgxpool.Pool, rep Reporter, exp LeaseExpirer, log *slog.Logger, interval, silence time.Duration) *Reconciler {
	if interval == 0 {
		interval = 15 * time.Second
	}
	if silence == 0 {
		silence = 60 * time.Second
	}
	return &Reconciler{pool: pool, reporter: rep, expirer: exp, log: log,
		interval: interval, silence: silence, now: time.Now}
}

// Run reconciles every interval until ctx is cancelled, then returns nil.
func (r *Reconciler) Run(ctx context.Context) error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		if err := r.RunOnce(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("reconcile pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// RunOnce makes one reconciliation pass.
func (r *Reconciler) RunOnce(ctx context.Context) error {
	if _, err := r.expirer.ExpireLeases(ctx); err != nil {
		return err
	}
	devices, err := store.ListDevices(ctx, r.pool)
	if err != nil {
		return err
	}
	now := r.now()
	reports := map[string]HostReport{}
	for _, rep := range r.reporter.Reports() {
		reports[rep.HostID] = rep
	}
	silent := func(host string) bool {
		last := r.reporter.Started() // never heard from since fleetd started
		if rep, ok := reports[host]; ok {
			last = rep.LastSeen
		}
		return now.Sub(last) > r.silence
	}
	reported := func(host, id string) bool {
		rep, ok := reports[host]
		if !ok || !rep.Connected {
			return false
		}
		for _, d := range rep.Devices {
			if d.ID == id {
				return true
			}
		}
		return false
	}

	inDB := map[string]bool{}
	for _, d := range devices {
		inDB[d.ID] = true
		switch d.State {
		case fleet.Available, fleet.Leased, fleet.Recovering:
			rep, connected := reports[d.HostID]
			switch {
			case silent(d.HostID):
				r.move(ctx, d, fleet.Offline, "agent silent")
			case connected && rep.Connected && !reported(d.HostID, d.ID):
				r.move(ctx, d, fleet.Offline, "not reported by its agent")
			}
		case fleet.Offline:
			if reported(d.HostID, d.ID) && !silent(d.HostID) {
				r.move(ctx, d, fleet.Recovering, "reported again")
			}
		case fleet.Quarantined:
			// Only an admin action moves a quarantined device.
		}
	}

	// Devices a live agent reports that the database doesn't know (normally
	// Hello registers them; this catches anything missed).
	for _, rep := range reports {
		if !rep.Connected {
			continue
		}
		for _, nd := range rep.Devices {
			if inDB[nd.ID] {
				continue
			}
			if _, err := store.UpsertReportedDevice(ctx, r.pool, nd); err != nil {
				return err
			}
			r.log.Info("reconciler registered unknown device", "device", nd.ID, "host", rep.HostID)
		}
	}
	return nil
}

// move applies one transition, guarded on the state we based the decision
// on; if something else moved the device first, we skip it this pass.
func (r *Reconciler) move(ctx context.Context, d store.Device, to fleet.State, why string) {
	_, err := store.Move(ctx, r.pool, d.ID, d.State, to)
	switch {
	case err == nil:
		r.log.Info("reconciler moved device", "device", d.ID, "from", d.State.String(), "to", to.String(), "why", why)
	case errors.Is(err, store.ErrStateMismatch):
	default:
		r.log.Error("reconciler move failed", "device", d.ID, "to", to.String(), "err", err)
	}
}
