//go:build hardware

// Recovery campaign on real hardware (Phase 5.2): inject a fault, run Recover with the real driver,
// assert which step fixed it. Each run prints a CAMPAIGN line used for
// docs/results/recovery-campaign.md.
package recovery_test

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/AbdullahKhalid786/fleetd/internal/agent"
	"github.com/AbdullahKhalid786/fleetd/internal/recovery"
)

func hwAgent(t *testing.T) (*agent.Agent, agent.Config) {
	t.Helper()
	root, _ := filepath.Abs("../..")
	t.Chdir(root) // config paths (golden images) are relative to the repo root
	cfg, err := agent.LoadConfig("deploy/agent.hardware.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateFile = filepath.Join(t.TempDir(), "fencing.json")
	a, err := agent.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return a, cfg
}

func injectFault(t *testing.T, fault, id string) {
	t.Helper()
	out, err := exec.Command("go", "run", "./cmd/fleet-inject", fault, id).CombinedOutput()
	if err != nil {
		t.Fatalf("inject %s %s: %v\n%s", fault, id, err, out)
	}
	t.Logf("%s", out)
}

func TestHWRecoveryCampaign(t *testing.T) {
	scenarios := []struct{ fault, device, want string }{
		{"esp-hang", "esp-01", "reboot"},
		{"usb-drop", "esp-02", "powercycle"},
		{"esp-crashloop", "esp-03", "reflash"},
		{"pi-crash", "pi-01", "powercycle"},
	}
	for _, sc := range scenarios {
		t.Run(sc.fault, func(t *testing.T) {
			a, _ := hwAgent(t)
			d := a.Driver(sc.device)
			if sc.fault == "pi-crash" && os.Getenv("FLEETD_PI_CRASH") == "" {
				t.Skip("needs /usr/local/sbin/fleet-crash on the Pi (deploy/pi/install.sh); set FLEETD_PI_CRASH=1")
			}
			injectFault(t, sc.fault, sc.device)
			if err := d.Probe(context.Background(), sc.device); err == nil {
				t.Fatal("device still healthy after injection")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
			defer cancel()
			start := time.Now()
			step, err := recovery.Recover(ctx, d, sc.device, nil)
			took := time.Since(start).Round(100 * time.Millisecond)
			t.Logf("CAMPAIGN | %s | %s | %s | %v | %v |", sc.fault, sc.device, step, took, err)
			if err != nil || step != sc.want {
				t.Fatalf("step=%q err=%v, want %q", step, err, sc.want)
			}
		})
	}
}
