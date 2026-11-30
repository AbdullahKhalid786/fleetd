package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

func TestExpireLeases(t *testing.T) {
	tests := []struct {
		name        string
		ttl         time.Duration
		grace       time.Duration
		renew       bool // renew to 1h before reaping
		wait        time.Duration
		wantExpired int
	}{
		{"past expiry and grace", 100 * time.Millisecond, 100 * time.Millisecond, false, 400 * time.Millisecond, 1},
		{"inside grace", 100 * time.Millisecond, time.Hour, false, 400 * time.Millisecond, 0},
		{"not yet expired", time.Hour, 0, false, 0, 0},
		{"renewed", 100 * time.Millisecond, 100 * time.Millisecond, true, 400 * time.Millisecond, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testdb.New(t)
			seedDevices(t, pool, []string{"esp-01", "m"})
			grace := tc.grace
			if grace == 0 {
				grace = time.Millisecond
			}
			s := New(pool, nil, Config{ExpiryGrace: grace})
			ctx := context.Background()
			lease, err := s.Reserve(ctx, ReserveRequest{Owner: "u", TTL: tc.ttl})
			if err != nil {
				t.Fatal(err)
			}
			if tc.renew {
				if _, err := s.Renew(ctx, lease.ID, lease.FencingToken, time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(tc.wait)

			n, err := s.ExpireLeases(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n != tc.wantExpired {
				t.Fatalf("expired %d, want %d", n, tc.wantExpired)
			}
			d := device(t, pool, "esp-01")
			if tc.wantExpired == 0 {
				if d.State != fleet.Leased {
					t.Errorf("state = %s, want LEASED", d.State)
				}
				return
			}
			if d.State != fleet.Recovering || d.FencingToken != lease.FencingToken+1 {
				t.Errorf("device = %s token %d; want RECOVERING token %d", d.State, d.FencingToken, lease.FencingToken+1)
			}
			if _, err := s.Renew(ctx, lease.ID, lease.FencingToken, time.Minute); !errors.Is(err, ErrStaleToken) {
				t.Errorf("renew after expiry err = %v, want ErrStaleToken", err)
			}
		})
	}
}

func TestRunReaperExpiresAndStops(t *testing.T) {
	pool := testdb.New(t)
	seedDevices(t, pool, []string{"esp-01", "m"})
	s := New(pool, nil, Config{ExpiryGrace: 50 * time.Millisecond})
	if _, err := s.Reserve(context.Background(), ReserveRequest{Owner: "u", TTL: 100 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.RunReaper(ctx, 50*time.Millisecond, discard) }()

	deadline := time.Now().Add(5 * time.Second)
	for device(t, pool, "esp-01").State != fleet.Recovering {
		if time.Now().After(deadline) {
			t.Fatal("reaper never expired the lease")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("RunReaper returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunReaper did not stop after cancel")
	}
}
