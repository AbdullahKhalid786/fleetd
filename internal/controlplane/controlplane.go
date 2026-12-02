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
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"

	fleetdv1 "github.com/AbdullahKhalid786/fleetd/gen/fleetd/v1"
	"github.com/AbdullahKhalid786/fleetd/internal/reconcile"
	"github.com/AbdullahKhalid786/fleetd/internal/scheduler"
	"github.com/AbdullahKhalid786/fleetd/internal/server"
	"github.com/AbdullahKhalid786/fleetd/internal/store"
	"github.com/AbdullahKhalid786/fleetd/internal/telemetry"
)

// Config configures Run. Zero durations take defaults.
type Config struct {
	DatabaseURL string
	// Listener is where the gRPC server accepts connections. The caller
	// creates it so tests can listen on 127.0.0.1:0 and learn the port.
	Listener net.Listener
	// MetricsListener, if set, serves Prometheus /metrics over plain HTTP (separate from gRPC).
	MetricsListener   net.Listener
	Scheduler         scheduler.Config
	ReaperInterval    time.Duration // default 5s
	RecoveryInterval  time.Duration // how often RECOVERING devices are scanned; default 1s
	RecoveryTimeout   time.Duration // how long one Recover command may take; default 11m
	ReconcileInterval time.Duration // default 15s
	AgentSilence      time.Duration // a host silent this long goes OFFLINE; default 60s
	ShutdownTimeout   time.Duration // default 10s; then in-flight RPCs are cut off
	Log               *slog.Logger
}

func (c Config) withDefaults() Config {
	if c.ReaperInterval == 0 {
		c.ReaperInterval = 5 * time.Second
	}
	if c.RecoveryInterval == 0 {
		c.RecoveryInterval = time.Second
	}
	if c.RecoveryTimeout == 0 {
		// Longer than the agent's own 10 minute command timeout, so the
		// agent reports a failure before fleetd gives up waiting.
		c.RecoveryTimeout = 11 * time.Minute
	}
	if c.ShutdownTimeout == 0 {
		c.ShutdownTimeout = 10 * time.Second
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	return c
}

// ControlPlane is a fully built but not yet running fleetd. Its exported
// fields let tests reach components directly (e.g. Agents.Dispatch).
type ControlPlane struct {
	cfg       Config
	Pool      *pgxpool.Pool
	Listener  *scheduler.Listener
	Scheduler *scheduler.Scheduler
	Agents    *server.AgentServer
	recoverer *reconcile.Recoverer
	reconcile *reconcile.Reconciler
	grpc      *grpc.Server
	Metrics   *telemetry.Metrics
}

// New connects to the database, applies migrations and builds every
// component. Call Run to start serving; Run closes the pool when it ends.
func New(ctx context.Context, cfg Config) (*ControlPlane, error) {
	cfg = cfg.withDefaults()
	log := cfg.Log

	pool, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	if err := store.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	cp := &ControlPlane{cfg: cfg, Pool: pool}
	cp.Listener = scheduler.NewListener(pool, log)
	cp.Scheduler = scheduler.New(pool, cp.Listener, cfg.Scheduler)
	cp.Agents = server.NewAgentServer(pool, log)
	cp.recoverer = reconcile.NewRecoverer(pool, cp.Agents, log, cfg.RecoveryInterval, cfg.RecoveryTimeout)
	cp.reconcile = reconcile.NewReconciler(pool, cp.Agents, cp.Scheduler, log, cfg.ReconcileInterval, cfg.AgentSilence)

	cp.Metrics = telemetry.New(cp.Agents.ConnectedCount)
	cp.recoverer.Metrics = cp.Metrics

	// otelgrpc makes a span for every RPC (Reserve, Renew, Release, Flash, ...), continuing the
	// client's trace if it sent one.
	cp.grpc = grpc.NewServer(grpc.MaxRecvMsgSize(server.MaxImageSize+1<<20),
		grpc.StatsHandler(otelgrpc.NewServerHandler()))
	fleet := server.NewFleetServer(pool, cp.Scheduler, log)
	fleet.Metrics = cp.Metrics
	fleet.Agents = cp.Agents
	fleetdv1.RegisterFleetServiceServer(cp.grpc, fleet)
	fleetdv1.RegisterAgentServiceServer(cp.grpc, cp.Agents)
	reflection.Register(cp.grpc) // lets grpcurl discover the services
	return cp, nil
}

// Run starts fleetd and blocks until ctx is cancelled (then shuts down
// gracefully and returns nil) or something fails to start.
func Run(ctx context.Context, cfg Config) error {
	cp, err := New(ctx, cfg)
	if err != nil {
		return err
	}
	return cp.Run(ctx)
}

// Run starts the background loops and the gRPC server, and blocks until ctx
// is cancelled. Shutdown order: end agent streams, drain in-flight RPCs
// (bounded by ShutdownTimeout), stop the loops, close the pool.
func (cp *ControlPlane) Run(ctx context.Context) error {
	cfg, log := cp.cfg, cp.cfg.Log
	defer cp.Pool.Close()

	// Background loops share bgCtx; cancelling it stops all of them, and
	// wg.Wait() blocks until they have actually returned. It is not derived
	// from ctx, so the loops keep working while in-flight RPCs drain.
	bgCtx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	var wg sync.WaitGroup
	wg.Go(func() { cp.Listener.Run(bgCtx) })
	wg.Go(func() { cp.Scheduler.RunReaper(bgCtx, cfg.ReaperInterval, log) })
	wg.Go(func() { cp.recoverer.Run(bgCtx) })
	wg.Go(func() { cp.reconcile.Run(bgCtx) })
	wg.Go(func() { cp.Metrics.RunDeviceRefresh(bgCtx, cp.Pool, 5*time.Second, log) })

	var metricsSrv *http.Server
	if cfg.MetricsListener != nil {
		mux := http.NewServeMux()
		mux.Handle("/metrics", cp.Metrics.Handler())
		metricsSrv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := metricsSrv.Serve(cfg.MetricsListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("metrics server failed", "err", err)
			}
		}()
		log.Info("metrics listening", "addr", cfg.MetricsListener.Addr().String())
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- cp.grpc.Serve(cfg.Listener) }()
	log.Info("fleetd listening", "addr", cfg.Listener.Addr().String())

	var runErr error
	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-serveErr:
		runErr = fmt.Errorf("grpc serve: %w", err)
	}

	cp.Agents.Shutdown() // agent streams never end on their own
	gracefulStop(cp.grpc, cfg.ShutdownTimeout, log)
	if metricsSrv != nil {
		metricsSrv.Close()
	}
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
