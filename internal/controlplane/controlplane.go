// Package controlplane wires fleetd together: database, migrations,
// scheduler, background loops and the gRPC server. cmd/fleetd and the
// end-to-end tests both call Run, so they exercise the same wiring.
package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/fleet"
	"github.com/AbdullahKhalid786/fleetd/internal/scheduler"
	"github.com/AbdullahKhalid786/fleetd/internal/server"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
)

// Config configures Run. Zero durations take defaults.
type Config struct {
	DatabaseURL string
	// Listener is where the gRPC server accepts connections. The caller
	// creates it so tests can listen on 127.0.0.1:0 and learn the port.
	Listener        net.Listener
	Scheduler       scheduler.Config
	ReaperInterval  time.Duration // default 5s
	ShutdownTimeout time.Duration // default 10s; then in-flight RPCs are cut off
	DevSeed         bool          // insert 3 fake devices for local testing
	Log             *slog.Logger
}

func (c Config) withDefaults() Config {
	if c.ReaperInterval == 0 {
		c.ReaperInterval = 5 * time.Second
	}
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = 10 * time.Second
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return c
}

// Run starts fleetd and blocks until ctx is cancelled (then shuts down
// gracefully and returns nil) or something fails to start.
func Run(ctx context.Context, cfg Config) error {
	cfg = cfg.withDefaults()
	log := cfg.Log

	pool, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		return err
	}
	if cfg.DevSeed {
		if err := seedDevDevices(ctx, pool); err != nil {
			return err
		}
	}

	listener := scheduler.NewListener(pool, log)
	sched := scheduler.New(pool, listener, cfg.Scheduler)

	// Background loops share bgCtx; cancelling it stops all of them, and
	// wg.Wait() blocks until they have actually returned.
	bgCtx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	wg.Go(func() { listener.Run(bgCtx) })
	wg.Go(func() { sched.RunReaper(bgCtx, cfg.ReaperInterval, log) })

	grpcServer := grpc.NewServer()
	fleetdv1.RegisterFleetServiceServer(grpcServer, server.NewFleetServer(pool, sched, log))
	reflection.Register(grpcServer) // lets grpcurl discover the services

	serveErr := make(chan error, 1)
	go func() { serveErr <- grpcServer.Serve(cfg.Listener) }()
	log.Info("fleetd listening", "addr", cfg.Listener.Addr().String())

	var runErr error
	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-serveErr:
		runErr = fmt.Errorf("grpc serve: %w", err)
	}

	gracefulStop(grpcServer, cfg.ShutdownTimeout, log)
	stopBackground()
	wg.Wait()
	if errors.Is(runErr, grpc.ErrServerStopped) {
		runErr = nil
	}
	return runErr
}

// gracefulStop lets in-flight RPCs finish, but no longer than timeout.
func gracefulStop(s *grpc.Server, timeout time.Duration, log *slog.Logger) {
	done := make(chan struct{})
	go func() {
		s.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		log.Warn("graceful stop timed out; closing remaining connections")
		s.Stop()
		<-done
	}
}

// seedDevDevices inserts three AVAILABLE fake devices for local manual
// testing. Existing devices are left unchanged.
func seedDevDevices(ctx context.Context, db store.DBTX) error {
	for _, id := range []string{"fake-1", "fake-2", "fake-3"} {
		nd := store.NewDevice{ID: id, Model: "fake", HostID: "dev-seed", Labels: map[string]string{"seed": "true"}}
		if _, err := store.InsertDevice(ctx, db, nd, fleet.Available); err != nil {
			return fmt.Errorf("dev seed: %w", err)
		}
	}
	return nil
}
