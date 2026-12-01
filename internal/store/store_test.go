package store_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

func TestMigrateIsIdempotent(t *testing.T) {
	pool := testdb.New(t) // already migrated once
	ctx := context.Background()
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("schema_migrations rows = %d, want 1", n)
	}
}

func seed(t *testing.T, pool *pgxpool.Pool, id string, state fleet.State) {
	t.Helper()
	nd := store.NewDevice{ID: id, Model: "esp32s3", HostID: "host-a", Labels: map[string]string{"usb": "a"}}
	if _, err := store.InsertDevice(context.Background(), pool, nd, state); err != nil {
		t.Fatal(err)
	}
}

func TestInsertAndListDevices(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	seed(t, pool, "esp-02", fleet.Available)
	seed(t, pool, "esp-01", fleet.Recovering)

	added, err := store.InsertDevice(ctx, pool, store.NewDevice{ID: "esp-01", Model: "x"}, fleet.Available)
	if err != nil || added {
		t.Fatalf("duplicate insert: added=%v err=%v, want false, nil", added, err)
	}

	devs, err := store.ListDevices(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 2 || devs[0].ID != "esp-01" || devs[1].ID != "esp-02" {
		t.Fatalf("ListDevices = %+v", devs)
	}
	d := devs[0]
	if d.State != fleet.Recovering || d.Model != "esp32s3" || d.HostID != "host-a" ||
		d.Labels["usb"] != "a" || d.FencingToken != 0 || d.LastUsedAt != nil {
		t.Errorf("device = %+v", d)
	}

	if _, err := store.GetDevice(ctx, pool, "nope"); !errors.Is(err, store.ErrDeviceNotFound) {
		t.Errorf("GetDevice(nope) err = %v, want ErrDeviceNotFound", err)
	}
}

func TestOneActiveLeasePerDevice(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	seed(t, pool, "esp-01", fleet.Leased)
	insert := func(token int) error {
		_, err := pool.Exec(ctx, `INSERT INTO leases (device_id, owner, fencing_token, created_at, expires_at)
			VALUES ('esp-01', 'me', $1, now(), now() + interval '1 hour')`, token)
		return err
	}
	if err := insert(1); err != nil {
		t.Fatal(err)
	}
	err := insert(2)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("second active lease: err = %v, want unique violation (23505)", err)
	}
}

func transition(t *testing.T, pool *pgxpool.Pool, id string, from, to fleet.State) (store.Device, error) {
	t.Helper()
	var d store.Device
	err := store.InTx(context.Background(), pool, func(tx pgx.Tx) error {
		var err error
		d, err = store.TransitionDevice(context.Background(), tx, id, from, to)
		return err
	})
	return d, err
}

func TestTransitionDevice(t *testing.T) {
	tests := []struct {
		name      string
		start     fleet.State
		from, to  fleet.State
		wantErr   error
		wantToken int64
		wantFails int
	}{
		{"enter leased bumps token", fleet.Available, fleet.Available, fleet.Leased, nil, 1, 0},
		{"leave leased bumps token", fleet.Leased, fleet.Leased, fleet.Recovering, nil, 1, 0},
		{"leased to offline bumps token", fleet.Leased, fleet.Leased, fleet.Offline, nil, 1, 0},
		{"recovery success", fleet.Recovering, fleet.Recovering, fleet.Available, nil, 0, 0},
		{"recovery failure counts", fleet.Recovering, fleet.Recovering, fleet.Quarantined, nil, 0, 1},
		{"wrong expected state", fleet.Available, fleet.Leased, fleet.Recovering, store.ErrStateMismatch, 0, 0},
		{"illegal move", fleet.Leased, fleet.Leased, fleet.Available, fleet.ErrIllegalTransition, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			seed(t, pool, "esp-01", tc.start)
			d, err := transition(t, pool, "esp-01", tc.from, tc.to)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			got, _ := store.GetDevice(context.Background(), pool, "esp-01")
			if tc.wantErr != nil {
				if got.State != tc.start || got.FencingToken != 0 {
					t.Errorf("device changed after rejected move: %+v", got)
				}
				return
			}
			if d.State != tc.to || got.State != tc.to {
				t.Errorf("state = %s (db %s), want %s", d.State, got.State, tc.to)
			}
			if got.FencingToken != tc.wantToken {
				t.Errorf("fencing token = %d, want %d", got.FencingToken, tc.wantToken)
			}
			if got.ConsecutiveFailures != tc.wantFails {
				t.Errorf("consecutive failures = %d, want %d", got.ConsecutiveFailures, tc.wantFails)
			}
			if (tc.to == fleet.Leased) != (got.LastUsedAt != nil) {
				t.Errorf("LastUsedAt = %v", got.LastUsedAt)
			}
		})
	}
}

func TestLeavingLeasedEndsLease(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	seed(t, pool, "esp-01", fleet.Leased)
	if _, err := pool.Exec(ctx, `INSERT INTO leases (device_id, owner, fencing_token, created_at, expires_at)
		VALUES ('esp-01', 'me', 0, now(), now() + interval '1 hour')`); err != nil {
		t.Fatal(err)
	}
	if _, err := transition(t, pool, "esp-01", fleet.Leased, fleet.Offline); err != nil {
		t.Fatal(err)
	}
	var active int
	pool.QueryRow(ctx, "SELECT count(*) FROM leases WHERE released_at IS NULL").Scan(&active)
	if active != 0 {
		t.Errorf("active leases = %d, want 0", active)
	}
}

func TestAvailableNotifies(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	seed(t, pool, "esp-01", fleet.Recovering)

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "LISTEN "+store.AvailableChannel); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkNeedsReflash(ctx, pool, "esp-01"); err != nil {
		t.Fatal(err)
	}
	if _, err := transition(t, pool, "esp-01", fleet.Recovering, fleet.Available); err != nil {
		t.Fatal(err)
	}
	n, err := conn.Conn().WaitForNotification(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n.Channel != store.AvailableChannel || n.Payload != "esp-01" {
		t.Errorf("notification = %+v", n)
	}
	got, _ := store.GetDevice(ctx, pool, "esp-01")
	if got.NeedsReflash {
		t.Error("needs_reflash not cleared on AVAILABLE")
	}
	// LISTEN state must not leak back into the pool.
	conn.Exec(ctx, "UNLISTEN *")
}

func TestUpsertReportedDevice(t *testing.T) {
	pool := testdb.New(t)
	ctx := context.Background()
	nd := store.NewDevice{ID: "esp-01", Model: "esp32s3", HostID: "host-a", Labels: map[string]string{"v": "1"}}
	inserted, err := store.UpsertReportedDevice(ctx, pool, nd)
	if err != nil || !inserted {
		t.Fatalf("first upsert: inserted=%v err=%v", inserted, err)
	}
	d, _ := store.GetDevice(ctx, pool, "esp-01")
	if d.State != fleet.Recovering || d.LastHeartbeat == nil {
		t.Errorf("new device = %+v, want RECOVERING with heartbeat", d)
	}
	if _, err := store.Move(ctx, pool, "esp-01", fleet.Recovering, fleet.Available); err != nil {
		t.Fatal(err)
	}
	nd.HostID, nd.Labels = "host-b", map[string]string{"v": "2"}
	inserted, err = store.UpsertReportedDevice(ctx, pool, nd)
	if err != nil || inserted {
		t.Fatalf("second upsert: inserted=%v err=%v", inserted, err)
	}
	d, _ = store.GetDevice(ctx, pool, "esp-01")
	if d.State != fleet.Available || d.HostID != "host-b" || d.Labels["v"] != "2" {
		t.Errorf("updated device = %+v, want AVAILABLE on host-b with v=2", d)
	}
	recovering, _ := store.ListDevicesInState(ctx, pool, fleet.Recovering)
	available, _ := store.ListDevicesInState(ctx, pool, fleet.Available)
	if len(recovering) != 0 || len(available) != 1 {
		t.Errorf("by state: recovering=%d available=%d", len(recovering), len(available))
	}
}
