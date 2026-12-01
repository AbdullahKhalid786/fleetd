package reconcile

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeDispatcher answers every command with a fixed result or error and
// records what it was sent.
type fakeDispatcher struct {
	mu        sync.Mutex
	connected map[string]bool
	status    fleetdv1.CommandStatus
	err       error
	sent      []*fleetdv1.Command
}

func (f *fakeDispatcher) Dispatch(_ context.Context, _ string, cmd *fleetdv1.Command) (*fleetdv1.CommandResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, cmd)
	if f.err != nil {
		return nil, f.err
	}
	return &fleetdv1.CommandResult{Status: f.status, RecoveryStep: "reboot"}, nil
}

func (f *fakeDispatcher) Connected(host string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected[host]
}

func (f *fakeDispatcher) commands() []*fleetdv1.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fleetdv1.Command(nil), f.sent...)
}

func seedRecovering(t *testing.T, pool *pgxpool.Pool, id, host string) {
	t.Helper()
	if _, err := store.UpsertReportedDevice(context.Background(), pool, store.NewDevice{ID: id, Model: "fake", HostID: host}); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func stateOf(pool *pgxpool.Pool, id string) fleet.State {
	d, err := store.GetDevice(context.Background(), pool, id)
	if err != nil {
		return fleet.Unknown
	}
	return d.State
}

func TestRecovererAppliesResult(t *testing.T) {
	tests := []struct {
		name   string
		status fleetdv1.CommandStatus
		err    error
		want   fleet.State
	}{
		{"ok", fleetdv1.CommandStatus_COMMAND_STATUS_OK, nil, fleet.Available},
		{"failed", fleetdv1.CommandStatus_COMMAND_STATUS_FAILED, nil, fleet.Quarantined},
		{"unknown device", fleetdv1.CommandStatus_COMMAND_STATUS_UNKNOWN_DEVICE, nil, fleet.Offline},
		{"stale token", fleetdv1.CommandStatus_COMMAND_STATUS_STALE_TOKEN, nil, fleet.Recovering},
		{"dispatch error", 0, errors.New("agent gone"), fleet.Recovering},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			seedRecovering(t, pool, "esp-01", "host-a")
			disp := &fakeDispatcher{connected: map[string]bool{"host-a": true}, status: tc.status, err: tc.err}
			r := NewRecoverer(pool, disp, discard, time.Hour, time.Minute)

			r.RunOnce(context.Background())
			r.wg.Wait()

			if got := stateOf(pool, "esp-01"); got != tc.want {
				t.Errorf("state = %s, want %s", got, tc.want)
			}
			if n := len(disp.commands()); n != 1 {
				t.Errorf("sent %d commands, want 1", n)
			}
		})
	}
}

func TestRecovererCommandContents(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	seedRecovering(t, pool, "esp-01", "host-a")
	seedRecovering(t, pool, "esp-02", "host-b") // host-b not connected: skipped
	store.MarkNeedsReflash(ctx, pool, "esp-01")
	pool.Exec(ctx, "UPDATE devices SET fencing_token = 6 WHERE id = 'esp-01'")

	disp := &fakeDispatcher{connected: map[string]bool{"host-a": true}, status: fleetdv1.CommandStatus_COMMAND_STATUS_OK}
	r := NewRecoverer(pool, disp, discard, time.Hour, time.Minute)
	r.RunOnce(ctx)
	r.wg.Wait()

	cmds := disp.commands()
	if len(cmds) != 1 {
		t.Fatalf("commands = %v, want exactly one (for esp-01)", cmds)
	}
	c := cmds[0]
	if c.GetDeviceId() != "esp-01" || c.GetFencingToken() != 6 || !c.GetRecover().GetReflash() {
		t.Errorf("command = %v, want esp-01 token 6 with reflash", c)
	}
	d, _ := store.GetDevice(ctx, pool, "esp-01")
	if d.State != fleet.Available || d.NeedsReflash {
		t.Errorf("after recovery: %s needs_reflash=%v", d.State, d.NeedsReflash)
	}
	if stateOf(pool, "esp-02") != fleet.Recovering {
		t.Error("esp-02 (agent not connected) should still be RECOVERING")
	}
}

// blockingDispatcher holds every Dispatch until released, to test that a
// device is never recovered twice at once.
type blockingDispatcher struct {
	fakeDispatcher
	release chan struct{}
}

func (b *blockingDispatcher) Dispatch(ctx context.Context, host string, cmd *fleetdv1.Command) (*fleetdv1.CommandResult, error) {
	<-b.release
	return b.fakeDispatcher.Dispatch(ctx, host, cmd)
}

func TestRecovererOneAtATimePerDevice(t *testing.T) {
	pool := testdb.New(t)
	seedRecovering(t, pool, "esp-01", "host-a")
	disp := &blockingDispatcher{
		fakeDispatcher: fakeDispatcher{connected: map[string]bool{"host-a": true}, status: fleetdv1.CommandStatus_COMMAND_STATUS_OK},
		release:        make(chan struct{}),
	}
	r := NewRecoverer(pool, disp, discard, time.Hour, time.Minute)
	for range 3 {
		r.RunOnce(context.Background()) // passes 2 and 3 see esp-01 in flight
	}
	close(disp.release)
	r.wg.Wait()
	if n := len(disp.commands()); n != 1 {
		t.Errorf("sent %d Recover commands for one device, want 1", n)
	}
	eventually(t, "AVAILABLE", func() bool { return stateOf(pool, "esp-01") == fleet.Available })
}
