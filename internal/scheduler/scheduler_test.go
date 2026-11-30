package scheduler

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

// seedDevices inserts AVAILABLE devices; each entry is id, model, then
// optional label key/value pairs.
func seedDevices(t testing.TB, pool *pgxpool.Pool, devices ...[]string) {
	t.Helper()
	for _, d := range devices {
		labels := map[string]string{}
		for i := 2; i+1 < len(d); i += 2 {
			labels[d[i]] = d[i+1]
		}
		nd := store.NewDevice{ID: d[0], Model: d[1], HostID: "test", Labels: labels}
		if _, err := store.InsertDevice(context.Background(), pool, nd, fleet.Available); err != nil {
			t.Fatal(err)
		}
	}
}

func device(t testing.TB, pool *pgxpool.Pool, id string) store.Device {
	t.Helper()
	d, err := store.GetDevice(context.Background(), pool, id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestReserveMatching(t *testing.T) {
	pool := testdb.New(t)
	seedDevices(t, pool,
		[]string{"esp-01", "esp32s3", "rack", "a"},
		[]string{"esp-02", "esp32s3", "rack", "b"},
		[]string{"pi-01", "pi-zero"},
	)
	s := New(pool, nil, Config{})
	ctx := context.Background()

	tests := []struct {
		name    string
		req     ReserveRequest
		wantDev string
		wantErr error
	}{
		{"by model and label", ReserveRequest{Model: "esp32s3", Labels: map[string]string{"rack": "b"}, Owner: "u"}, "esp-02", nil},
		{"by model", ReserveRequest{Model: "pi-zero", Owner: "u"}, "pi-01", nil},
		{"any model", ReserveRequest{Owner: "u"}, "esp-01", nil},
		{"none left", ReserveRequest{Owner: "u"}, "", ErrNoDevice},
		{"no owner", ReserveRequest{}, "", ErrInvalidArgument},
		{"ttl too long", ReserveRequest{Owner: "u", TTL: 5 * time.Hour}, "", ErrInvalidArgument},
		{"negative ttl", ReserveRequest{Owner: "u", TTL: -time.Second}, "", ErrInvalidArgument},
	}
	for _, tc := range tests { // sequential: each reservation consumes a device
		t.Run(tc.name, func(t *testing.T) {
			lease, err := s.Reserve(ctx, tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if lease.DeviceID != tc.wantDev || lease.FencingToken != 1 || lease.Owner != "u" {
				t.Errorf("lease = %+v, want device %s token 1", lease, tc.wantDev)
			}
			if d := device(t, pool, tc.wantDev); d.State != fleet.Leased || d.FencingToken != 1 {
				t.Errorf("device = %s token %d, want LEASED token 1", d.State, d.FencingToken)
			}
		})
	}
}

func TestReserveDefaultTTL(t *testing.T) {
	pool := testdb.New(t)
	seedDevices(t, pool, []string{"esp-01", "esp32s3"})
	s := New(pool, nil, Config{DefaultTTL: time.Hour})
	lease, err := s.Reserve(context.Background(), ReserveRequest{Owner: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if got := lease.ExpiresAt.Sub(lease.CreatedAt); got < time.Hour-time.Second || got > time.Hour+time.Second {
		t.Errorf("lease length = %v, want 1h", got)
	}
}

func TestReserveLeastRecentlyUsed(t *testing.T) {
	pool := testdb.New(t)
	seedDevices(t, pool, []string{"esp-01", "m"}, []string{"esp-02", "m"})
	s := New(pool, nil, Config{})
	ctx := context.Background()

	first, err := s.Reserve(ctx, ReserveRequest{Owner: "u"})
	if err != nil || first.DeviceID != "esp-01" {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if err := s.Release(ctx, first.ID, first.FencingToken, false); err != nil {
		t.Fatal(err)
	}
	// Simulate recovery finishing so esp-01 is AVAILABLE again.
	makeAvailable(t, pool, "esp-01")

	second, err := s.Reserve(ctx, ReserveRequest{Owner: "u"})
	if err != nil || second.DeviceID != "esp-02" {
		t.Fatalf("second = %+v, %v; want esp-02 (never used) before esp-01", second, err)
	}
}

func makeAvailable(t testing.TB, pool *pgxpool.Pool, id string) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := store.TransitionDevice(ctx, tx, id, fleet.Recovering, fleet.Available); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRenew(t *testing.T) {
	pool := testdb.New(t)
	seedDevices(t, pool, []string{"esp-01", "m"})
	s := New(pool, nil, Config{})
	ctx := context.Background()
	lease, err := s.Reserve(ctx, ReserveRequest{Owner: "u", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		id      string
		token   int64
		ttl     time.Duration
		wantErr error
	}{
		{"extends", lease.ID, lease.FencingToken, time.Hour, nil},
		{"wrong token", lease.ID, lease.FencingToken + 1, time.Hour, ErrStaleToken},
		{"old token", lease.ID, lease.FencingToken - 1, time.Hour, ErrStaleToken},
		{"unknown lease", "00000000-0000-0000-0000-000000000000", 1, time.Hour, ErrLeaseNotFound},
		{"not a uuid", "nope", 1, time.Hour, ErrLeaseNotFound},
		{"ttl too long", lease.ID, lease.FencingToken, 24 * time.Hour, ErrInvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.Renew(ctx, tc.id, tc.token, tc.ttl)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if err == nil && !got.ExpiresAt.After(lease.ExpiresAt.Add(50*time.Minute)) {
				t.Errorf("expires_at = %v, not extended to ~1h", got.ExpiresAt)
			}
		})
	}
}

func TestRelease(t *testing.T) {
	tests := []struct {
		name      string
		markDirty bool
	}{
		{"clean", false},
		{"dirty", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			seedDevices(t, pool, []string{"esp-01", "m"})
			s := New(pool, nil, Config{})
			ctx := context.Background()
			lease, err := s.Reserve(ctx, ReserveRequest{Owner: "u"})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Release(ctx, lease.ID, lease.FencingToken, tc.markDirty); err != nil {
				t.Fatal(err)
			}
			d := device(t, pool, "esp-01")
			if d.State != fleet.Recovering {
				t.Errorf("state = %s, want RECOVERING", d.State)
			}
			if d.FencingToken != lease.FencingToken+1 {
				t.Errorf("token = %d, want %d (bumped on leaving LEASED)", d.FencingToken, lease.FencingToken+1)
			}
			if d.NeedsReflash != tc.markDirty {
				t.Errorf("needs_reflash = %v, want %v", d.NeedsReflash, tc.markDirty)
			}
			// The old token is now useless for everything.
			if err := s.Release(ctx, lease.ID, lease.FencingToken, false); !errors.Is(err, ErrStaleToken) {
				t.Errorf("second release err = %v, want ErrStaleToken", err)
			}
			if _, err := s.Renew(ctx, lease.ID, lease.FencingToken, time.Minute); !errors.Is(err, ErrStaleToken) {
				t.Errorf("renew after release err = %v, want ErrStaleToken", err)
			}
		})
	}
}

func TestReleaseErrors(t *testing.T) {
	pool := testdb.New(t)
	seedDevices(t, pool, []string{"esp-01", "m"})
	s := New(pool, nil, Config{})
	ctx := context.Background()
	lease, err := s.Reserve(ctx, ReserveRequest{Owner: "u"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx, lease.ID, lease.FencingToken+5, false); !errors.Is(err, ErrStaleToken) {
		t.Errorf("wrong token err = %v, want ErrStaleToken", err)
	}
	if err := s.Release(ctx, "nope", 1, false); !errors.Is(err, ErrLeaseNotFound) {
		t.Errorf("bad id err = %v, want ErrLeaseNotFound", err)
	}
	if d := device(t, pool, "esp-01"); d.State != fleet.Leased {
		t.Errorf("state after failed releases = %s, want LEASED", d.State)
	}
}

// TestConcurrentReserve: 30 goroutines race for 5 devices. Exactly 5 must
// win, each on a different device.
func TestConcurrentReserve(t *testing.T) {
	pool := testdb.New(t)
	for _, id := range []string{"d1", "d2", "d3", "d4", "d5"} {
		seedDevices(t, pool, []string{id, "m"})
	}
	s := New(pool, nil, Config{})

	var mu sync.Mutex
	won := map[string]int{}
	var wg sync.WaitGroup
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := s.Reserve(context.Background(), ReserveRequest{Owner: "u"})
			if errors.Is(err, ErrNoDevice) {
				return
			}
			if err != nil {
				t.Errorf("reserve: %v", err)
				return
			}
			mu.Lock()
			won[lease.DeviceID]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(won) != 5 {
		t.Errorf("devices won = %v, want all 5", won)
	}
	for id, n := range won {
		if n != 1 {
			t.Errorf("device %s won %d times", id, n)
		}
	}
}
