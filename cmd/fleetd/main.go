// Command fleetd is the Fleetd control plane: it owns the database, hands
// out device leases over gRPC, and (from Phase 3) drives agents.
//
// Every flag can also be set by an environment variable (shown in -help);
// a flag given on the command line wins.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/AbdullahKhalid786/fleetd/internal/agent"
	"github.com/AbdullahKhalid786/fleetd/internal/controlplane"
	"github.com/AbdullahKhalid786/fleetd/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fleetd:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		dbURL          = flag.String("db-url", envOr("FLEETD_DATABASE_URL", "postgres://fleetd:fleetd@localhost:5432/fleetd?sslmode=disable"), "PostgreSQL URL (FLEETD_DATABASE_URL)")
		listenAddr     = flag.String("listen", envOr("FLEETD_LISTEN", ":7070"), "gRPC listen address (FLEETD_LISTEN)")
		reaperInterval = flag.Duration("reaper-interval", envDuration("FLEETD_REAPER_INTERVAL", 5*time.Second), "how often expired leases are reaped (FLEETD_REAPER_INTERVAL)")
		recoveryTO     = flag.Duration("recovery-timeout", envDuration("FLEETD_RECOVERY_TIMEOUT", 11*time.Minute), "max time one Recover command may take; keep above the agent's command_timeout (FLEETD_RECOVERY_TIMEOUT)")
		metricsAddr    = flag.String("metrics-listen", envOr("FLEETD_METRICS_LISTEN", ":9090"), "Prometheus /metrics HTTP address, empty = off (FLEETD_METRICS_LISTEN)")
		otlpEndpoint   = flag.String("otlp-endpoint", os.Getenv("FLEETD_OTLP_ENDPOINT"), "OTLP/gRPC trace endpoint, e.g. localhost:4317; empty = tracing off (FLEETD_OTLP_ENDPOINT)")
		devSeed        = flag.Bool("dev-seed", os.Getenv("FLEETD_DEV_SEED") == "true", "also run an in-process agent with 3 fake devices, for local testing (FLEETD_DEV_SEED=true)")
	)
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	// ctx is cancelled on Ctrl-C (SIGINT) or SIGTERM (what Kubernetes sends).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	shutdownTracing, err := telemetry.SetupTracing(ctx, "fleetd", *otlpEndpoint)
	if err != nil {
		return err
	}
	defer shutdownTracing(context.WithoutCancel(ctx))

	lis, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *listenAddr, err)
	}
	var metricsLis net.Listener
	if *metricsAddr != "" {
		if metricsLis, err = net.Listen("tcp", *metricsAddr); err != nil {
			return fmt.Errorf("listen on %s: %w", *metricsAddr, err)
		}
	}
	if *devSeed {
		if err := startDevAgent(ctx, lis.Addr().(*net.TCPAddr).Port, log); err != nil {
			return err
		}
	}
	return controlplane.Run(ctx, controlplane.Config{
		DatabaseURL:     *dbURL,
		Listener:        lis,
		MetricsListener: metricsLis,
		ReaperInterval:  *reaperInterval,
		RecoveryTimeout: *recoveryTO,
		Log:             log,
	})
}

// startDevAgent runs a fake-driver agent inside this process, connected to
// our own gRPC port, so `fleetd --dev-seed` alone gives three working
// devices (fake-1..3 on host "dev-seed") that go through the real
// Hello -> RECOVERING -> recovery -> AVAILABLE path.
func startDevAgent(ctx context.Context, port int, log *slog.Logger) error {
	cfg, err := agent.ParseConfig([]byte(fmt.Sprintf(`
host_id: dev-seed
fleetd_address: localhost:%d
state_file: %s
devices:
  - {id: fake-1, model: fake, driver: fake, labels: {seed: "true"}}
  - {id: fake-2, model: fake, driver: fake, labels: {seed: "true"}}
  - {id: fake-3, model: fake, driver: fake, labels: {seed: "true"}}
`, port, filepath.Join(os.TempDir(), "fleetd-dev-seed-fencing.json"))))
	if err != nil {
		return fmt.Errorf("dev seed agent: %w", err)
	}
	a, err := agent.New(cfg, log.With("component", "dev-seed-agent"))
	if err != nil {
		return fmt.Errorf("dev seed agent: %w", err)
	}
	go a.Run(ctx) // stops when ctx is cancelled at shutdown
	return nil
}

// envOr returns the environment variable key, or def if it is unset.
func envOr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

// envDuration is envOr for durations. An unparsable value exits with an
// error rather than silently using the default.
func envDuration(key string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fleetd: %s=%q: %v\n", key, v, err)
		os.Exit(2)
	}
	return d
}
