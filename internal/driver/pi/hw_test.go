//go:build hardware

package pi

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func hwDriver(t *testing.T) (*Driver, string) {
	t.Helper()
	root, _ := filepath.Abs("../../..")
	data, err := os.ReadFile(filepath.Join(root, "deploy/agent.hardware.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Devices []struct {
			ID, Model, Driver string
			SSHHost           string `yaml:"ssh_host"`
			ByIDPath          string `yaml:"by_id_path"`
			HubLocation       string `yaml:"hub_location"`
			HubPort           int    `yaml:"hub_port"`
		} `yaml:"devices"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	var cfg Config
	for _, d := range raw.Devices {
		if d.Driver == "pi" {
			cfg.Devices = append(cfg.Devices, Device{ID: d.ID, Model: d.Model, SSHHost: d.SSHHost,
				ByIDPath: d.ByIDPath, HubLocation: d.HubLocation, HubPort: d.HubPort})
		}
	}
	if len(cfg.Devices) == 0 {
		t.Skip("no pi in deploy/agent.hardware.yaml")
	}
	drv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return drv, cfg.Devices[0].ID
}

func TestHWPiProbeConsole(t *testing.T) {
	d, id := hwDriver(t)
	ctx := context.Background()
	if err := d.Probe(ctx, id); err != nil {
		t.Fatal(err)
	}
	// Console round-trip: a newline on the gadget getty gets a login prompt back.
	c, err := d.Console(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.(*console).SetReadTimeout(200 * time.Millisecond)
	c.Write([]byte("\n"))
	var got []byte
	buf := make([]byte, 256)
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end) && !bytes.Contains(got, []byte("login:")); {
		n, _ := c.Read(buf)
		got = append(got, buf[:n]...)
	}
	if !bytes.Contains(got, []byte("login:")) {
		t.Fatalf("no login prompt on the gadget console, got %q", got)
	}
}

func TestHWPiReboot(t *testing.T) {
	d, id := hwDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), d.StepTimeouts().Reboot)
	defer cancel()
	start := time.Now()
	if err := d.Reboot(ctx, id); err != nil {
		t.Fatal(err)
	}
	t.Logf("reboot -> SSH %v", time.Since(start).Round(time.Second))
}

func TestHWPiPowerCycle(t *testing.T) {
	d, id := hwDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), d.StepTimeouts().PowerCycle)
	defer cancel()
	start := time.Now()
	if err := d.PowerCycle(ctx, id); err != nil {
		t.Fatal(err)
	}
	t.Logf("powercycle -> SSH %v", time.Since(start).Round(time.Second))
}
