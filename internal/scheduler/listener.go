package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// ListenerAppName is the application_name of the listener's connection,
// visible in pg_stat_activity (tests use it to kill the connection).
const ListenerAppName = "fleetd-listener"

// Listener holds one dedicated PostgreSQL connection that LISTENs on
// store.AvailableChannel and wakes every waiting Reserve call whenever a
// device becomes AVAILABLE.
//
// Waiters each get their own channel (Subscribe). On a notification the
// Listener does a non-blocking send to every waiter's channel, which has a
// buffer of 1, so a slow waiter can never block the Listener.
type Listener struct {
	connConfig *pgx.ConnConfig
	log        *slog.Logger

	mu      sync.Mutex
	waiters map[chan struct{}]struct{} // a set: Go has no built-in set type

	readyOnce sync.Once
	ready     chan struct{}
}

// NewListener creates a Listener that connects with the same settings as
// pool. Call Run to start it.
func NewListener(pool *pgxpool.Pool, log *slog.Logger) *Listener {
	cfg := pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["application_name"] = ListenerAppName
	return &Listener{
		connConfig: cfg,
		log:        log,
		waiters:    make(map[chan struct{}]struct{}),
		ready:      make(chan struct{}),
	}
}

// Ready is closed once the first LISTEN is active. Notifications sent
// before that are not seen (waiters still re-check on PollInterval).
func (l *Listener) Ready() <-chan struct{} { return l.ready }

// Subscribe registers a waiter. The returned channel receives a value
// after any device becomes AVAILABLE. Call cancel when done waiting, or
// the waiter stays registered forever.
func (l *Listener) Subscribe() (wake <-chan struct{}, cancel func()) {
	ch := make(chan struct{}, 1)
	l.mu.Lock()
	l.waiters[ch] = struct{}{}
	l.mu.Unlock()
	return ch, func() {
		l.mu.Lock()
		delete(l.waiters, ch)
		l.mu.Unlock()
	}
}

// broadcast wakes every current waiter without blocking.
func (l *Listener) broadcast() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ch := range l.waiters {
		select {
		case ch <- struct{}{}:
		default: // already has a pending wake-up
		}
	}
}

// Run listens until ctx is cancelled, reconnecting with backoff if the
// connection drops. It returns nil after ctx is cancelled.
func (l *Listener) Run(ctx context.Context) error {
	const minBackoff, maxBackoff = 100 * time.Millisecond, 5 * time.Second
	backoff := minBackoff
	for {
		connected, err := l.listenOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			backoff = minBackoff
		}
		l.log.Warn("listener connection lost; reconnecting", "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// listenOnce connects, LISTENs and forwards notifications until an error.
// connected reports whether LISTEN succeeded (so Run can reset backoff).
func (l *Listener) listenOnce(ctx context.Context) (connected bool, err error) {
	conn, err := pgx.ConnectConfig(ctx, l.connConfig)
	if err != nil {
		return false, fmt.Errorf("listener connect: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	if _, err := conn.Exec(ctx, "LISTEN "+store.AvailableChannel); err != nil {
		return false, fmt.Errorf("listen: %w", err)
	}
	l.readyOnce.Do(func() { close(l.ready) })
	// Devices may have become available while we were disconnected; wake
	// everyone so they re-check instead of waiting for the next event.
	l.broadcast()

	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return true, fmt.Errorf("wait for notification: %w", err)
		}
		l.broadcast()
	}
}
