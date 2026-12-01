package reconcile

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/scheduler"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

type fakeReporter struct {
	reports []HostReport
	started time.Time
}

func (f fakeReporter) Reports() []HostReport { return f.reports }
func (f fakeReporter) Started() time.Time    { return f.started }

// putDevice inserts a device on host-a in the given state.
func putDevice(t *testing.T, pool *pgxpool.Pool, id string, state fleet.State) {
	t.Helper()
	if _, err := store.InsertDevice(context.Background(), pool, store.NewDevice{ID: id, Model: "fake", HostID: "host-a"}, state); err != nil {
		t.Fatal(err)
	}
}

func TestReconcilerRules(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	const silence = time.Minute
	inv := func(ids ...string) []store.NewDevice {
		var out []store.NewDevice
		for _, id := range ids {
			out = append(out, store.NewDevice{ID: id, Model: "fake", HostID: "host-a"})
		}
		return out
	}
	live := func(ids ...string) []HostReport {
		return []HostReport{{HostID: "host-a", Connected: true, LastSeen: now, Devices: inv(ids...)}}
	}

	tests := []struct {
		name    string
		state   fleet.State
		reports []HostReport
		started time.Time
		want    fleet.State
	}{
		{"available, reported, live", fleet.Available, live("esp-01"), now, fleet.Available},
		{"available, not reported by live agent", fleet.Available, live("other"), now, fleet.Offline},
		{"leased, not reported", fleet.Leased, live(), now, fleet.Offline},
		{"recovering, host silent", fleet.Recovering,
			[]HostReport{{HostID: "host-a", Connected: true, LastSeen: now.Add(-2 * silence), Devices: inv("esp-01")}}, now, fleet.Offline},
		{"disconnected but within silence (blip)", fleet.Available,
			[]HostReport{{HostID: "host-a", Connected: false, LastSeen: now.Add(-silence / 2)}}, now, fleet.Available},
		{"disconnected past silence", fleet.Leased,
			[]HostReport{{HostID: "host-a", Connected: false, LastSeen: now.Add(-2 * silence)}}, now, fleet.Offline},
		{"never seen since recent start", fleet.Available, nil, now.Add(-silence / 2), fleet.Available},
		{"never seen since start long ago", fleet.Available, nil, now.Add(-2 * silence), fleet.Offline},
		{"offline, reported again", fleet.Offline, live("esp-01"), now, fleet.Recovering},
		{"offline, still missing", fleet.Offline, live(), now, fleet.Offline},
		{"quarantined, host silent: stays", fleet.Quarantined, nil, now.Add(-2 * silence), fleet.Quarantined},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			putDevice(t, pool, "esp-01", tc.state)
			if tc.state == fleet.Leased { // a LEASED device always has an active lease
				pool.Exec(context.Background(), `INSERT INTO leases (device_id, owner, fencing_token, created_at, expires_at)
					VALUES ('esp-01', 'u', 0, now(), now() + interval '1 hour')`)
			}
			r := NewReconciler(pool, fakeReporter{tc.reports, tc.started},
				scheduler.New(pool, nil, scheduler.Config{}), discard, time.Hour, silence)
			r.now = func() time.Time { return now }

			if err := r.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := stateOf(pool, "esp-01"); got != tc.want {
				t.Errorf("state = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestReconcilerRegistersUnknownDevice(t *testing.T) {
	pool := testdb.New(t)
	now := time.Now()
	rep := fakeReporter{started: now, reports: []HostReport{{HostID: "host-a", Connected: true, LastSeen: now,
		Devices: []store.NewDevice{{ID: "esp-09", Model: "esp32s3", HostID: "host-a"}}}}}
	r := NewReconciler(pool, rep, scheduler.New(pool, nil, scheduler.Config{}), discard, time.Hour, time.Minute)
	if err := r.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(pool, "esp-09"); got != fleet.Recovering {
		t.Errorf("state = %s, want RECOVERING", got)
	}
}

func TestReconcilerExpiresLeases(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	putDevice(t, pool, "esp-01", fleet.Available)
	sched := scheduler.New(pool, nil, scheduler.Config{ExpiryGrace: time.Millisecond})
	if _, err := sched.Reserve(ctx, scheduler.ReserveRequest{Owner: "u", TTL: 10 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	now := time.Now()
	rep := fakeReporter{started: now, reports: []HostReport{{HostID: "host-a", Connected: true, LastSeen: now,
		Devices: []store.NewDevice{{ID: "esp-01", Model: "fake", HostID: "host-a"}}}}}
	r := NewReconciler(pool, rep, sched, discard, time.Hour, time.Minute)
	if err := r.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(pool, "esp-01"); got != fleet.Recovering {
		t.Errorf("state = %s, want RECOVERING (lease expired)", got)
	}
}
