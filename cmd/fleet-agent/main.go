// Command fleet-agent runs on the machine the devices are plugged into.
// It dials out to fleetd, reports the devices in its config, and executes
// fleetd's commands (recover, reboot, power-cycle, flash).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/AbdullahKhalid786/fleetd/internal/agent"
	"github.com/AbdullahKhalid786/fleetd/internal/telemetry"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-agent:", err)
		os.Exit(1)
	}
}

func run() error {
	def := os.Getenv("FLEET_AGENT_CONFIG")
	if def == "" {
		def = "/etc/fleet-agent/config.yaml"
	}
	configPath := flag.String("config", def, "path to the YAML config (FLEET_AGENT_CONFIG)")
	otlp := flag.String("otlp-endpoint", os.Getenv("FLEET_AGENT_OTLP_ENDPOINT"), "OTLP/gRPC trace endpoint; empty = off (FLEET_AGENT_OTLP_ENDPOINT)")
	flag.Parse()

	cfg, err := agent.LoadConfig(*configPath)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("host_id", cfg.HostID)
	a, err := agent.New(cfg, log)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownTracing, err := telemetry.SetupTracing(ctx, "fleet-agent", *otlp)
	if err != nil {
		return err
	}
	defer shutdownTracing(context.WithoutCancel(ctx))
	return a.Run(ctx)
}
