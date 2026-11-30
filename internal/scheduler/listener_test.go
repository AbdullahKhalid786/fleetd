package scheduler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/testdb"
)

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// startListener runs a Listener until the test ends and waits until it is
// LISTENing.
func startListener(t *testing.T, pool *pgxpool.Pool) *Listener {
	t.Helper()
	l := NewListener(pool, discard)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("listener Run: %v", err)
		}
	})
	select {
	case <-l.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("listener never became ready")
	}
	return l
}

// freeAfter releases lease and makes its device AVAILABLE after delay.
func freeAfter(t *testing.T, pool *pgxpool.Pool, s *Scheduler, lease Lease, delay time.Duration) {
	go func() {
		time.Sleep(delay)
		if err := s.Release(context.Background(), lease.ID, lease.FencingToken, false); err != nil {
			t.Errorf("release: %v", err)
			return
		}
		makeAvailable(t, pool, lease.DeviceID)
	}()
}

func TestReserveWaitsForNotification(t *testing.T) {
	pool := testdb.New(t)
	seedDevices(t, pool, []string{"esp-01", "m"})
	// A long PollInterval proves the wake-up came from NOTIFY, not polling.
	s := New(pool, startListener(t, pool), Config{PollInterval: time.Hour})
	ctx := context.Background()

	first, err := s.Reserve(ctx, ReserveRequest{Owner: "a"})
	if err != nil {
		t.Fatal(err)
	}
	freeAfter(t, pool, s, first, 200*time.Millisecond)

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	start := time.Now()
	second, err := s.Reserve(ctx, ReserveRequest{Owner: "b"})
	if err != nil {
		t.Fatalf("waiting reserve: %v", err)
	}
	if second.DeviceID != "esp-01" || second.FencingToken != first.FencingToken+2 {
		t.Errorf("second = %+v; want esp-01 with token %d", second, first.FencingToken+2)
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Errorf("returned after %v, before the device was freed", waited)
	}
}

func TestReserveGivesUpAtDeadline(t *testing.T) {
	pool := testdb.New(t)
	s := New(pool, startListener(t, pool), Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	_, err := s.Reserve(ctx, ReserveRequest{Owner: "a"})
	if !errors.Is(err, ErrNoDevice) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want ErrNoDevice and DeadlineExceeded", err)
	}
}

func TestListenerReconnects(t *testing.T) {
	pool := testdb.New(t)
	seedDevices(t, pool, []string{"esp-01", "m"})
	l := startListener(t, pool)
	s := New(pool, l, Config{PollInterval: time.Hour})
	ctx := context.Background()

	first, err := s.Reserve(ctx, ReserveRequest{Owner: "a"})
	if err != nil {
		t.Fatal(err)
	}
	// Kill the listener's connection from the server side.
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE application_name = $1`, ListenerAppName); err != nil {
		t.Fatal(err)
	}
	freeAfter(t, pool, s, first, time.Second) // after the listener has reconnected

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := s.Reserve(ctx, ReserveRequest{Owner: "b"}); err != nil {
		t.Fatalf("reserve after listener reconnect: %v", err)
	}
}

// TestNoGoroutineLeak: many waiting Reserves time out, the listener stops,
// and the goroutine count returns to where it started.
func TestNoGoroutineLeak(t *testing.T) {
	pool := testdb.New(t)
	before := runtime.NumGoroutine()

	l := NewListener(pool, discard)
	lctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(lctx) }()
	<-l.Ready()

	s := New(pool, l, Config{PollInterval: 50 * time.Millisecond})
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			s.Reserve(ctx, ReserveRequest{Owner: "x"})
		}()
	}
	wg.Wait()
	stop()
	<-done

	l.mu.Lock()
	waiters := len(l.waiters)
	l.mu.Unlock()
	if waiters != 0 {
		t.Errorf("%d waiters still subscribed", waiters)
	}
	// Goroutines exit asynchronously (e.g. pgx's internals); allow a moment.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines: before %d, after %d", before, after)
	}
}
