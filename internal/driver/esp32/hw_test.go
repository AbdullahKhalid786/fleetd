//go:build hardware

// Hardware tests: run on the agent host with `make hwtest`. They use the real boards listed in
// deploy/agent.hardware.yaml.
package esp32

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/AbdullahKhalid786/fleetd/internal/driver/hub"
)

// hwConfig reads the esp32 devices from deploy/agent.hardware.yaml. (Parsed here rather than via
// internal/agent, which imports this package.)
func hwConfig(t *testing.T) Config {
	t.Helper()
	root, _ := filepath.Abs("../../..")
	data, err := os.ReadFile(filepath.Join(root, "deploy/agent.hardware.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Golden  map[string]string `yaml:"golden_images"`
		Devices []struct {
			ID, Model, Driver string
			ByIDPath          string `yaml:"by_id_path"`
			HubLocation       string `yaml:"hub_location"`
			HubPort           int    `yaml:"hub_port"`
		} `yaml:"devices"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Golden: map[string]string{}}
	for m, p := range raw.Golden {
		cfg.Golden[m] = filepath.Join(root, p)
	}
	for _, d := range raw.Devices {
		if d.Driver != "esp32" {
			continue
		}
		cfg.Devices = append(cfg.Devices, Device{ID: d.ID, Model: d.Model, ByIDPath: d.ByIDPath,
			HubLocation: d.HubLocation, HubPort: d.HubPort})
	}
	return cfg
}

func hwDriver(t *testing.T) *Driver {
	t.Helper()
	d, err := New(hwConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestHWMeasure records the timings docs/hardware.md is based on. Run explicitly:
// go test -tags hardware -run TestHWMeasure -v ./internal/driver/esp32
func TestHWMeasure(t *testing.T) {
	if os.Getenv("FLEETD_MEASURE") == "" {
		t.Skip("set FLEETD_MEASURE=1")
	}
	d := hwDriver(t)
	ctx := context.Background()
	for _, dev := range d.cfg.Devices {
		dv := d.devices[dev.ID]
		// Does opening the port reset the board? Listen 2 s for READY right after open.
		p, err := d.openPort(dv)
		if err != nil {
			t.Fatal(err)
		}
		err = waitLine(ctx, p, 2*time.Second, "READY")
		p.Close()
		t.Logf("%s open->READY seen (open resets board?): %v", dev.ID, err == nil)

		for i := range 3 {
			start := time.Now()
			err := d.Probe(ctx, dev.ID)
			t.Logf("%s probe#%d %v err=%v", dev.ID, i, time.Since(start).Round(time.Millisecond), err)
		}
		for i := range 5 {
			p, _ := d.openPort(dv)
			_ = p.SetDTR(false)
			_ = p.SetRTS(true)
			time.Sleep(100 * time.Millisecond)
			_ = p.ResetInputBuffer()
			_ = p.SetRTS(false)
			start := time.Now()
			err := waitLine(ctx, p, 10*time.Second, "READY")
			p.Close()
			t.Logf("%s reset->READY#%d %v err=%v", dev.ID, i, time.Since(start).Round(time.Millisecond), err)
		}
		if os.Getenv("FLEETD_MEASURE_FLASH") != "" {
			for i := range 3 {
				start := time.Now()
				err := d.Flash(ctx, dev.ID, nil)
				flash := time.Since(start)
				start = time.Now()
				herr := d.waitHealthy(ctx, dv, 20*time.Second)
				t.Logf("%s flash#%d %v err=%v; flash->PONG %v err=%v", dev.ID, i,
					flash.Round(time.Millisecond), err, time.Since(start).Round(time.Millisecond), herr)
			}
		}
		if os.Getenv("FLEETD_MEASURE_CYCLE") != "" {
			for i := range 3 {
				start := time.Now()
				err := d.cfg.Hub.Cycle(ctx, dev.HubLocation, dev.HubPort, 2*time.Second)
				uh := time.Since(start)
				start = time.Now()
				perr := hub.WaitPath(ctx, dev.ByIDPath, true, 30*time.Second)
				enum := time.Since(start)
				start = time.Now()
				herr := d.waitHealthy(ctx, dv, 20*time.Second)
				t.Logf("%s cycle#%d uhubctl=%v err=%v; on->by-id %v err=%v; by-id->PONG %v err=%v", dev.ID, i,
					uh.Round(time.Millisecond), err, enum.Round(time.Millisecond), perr,
					time.Since(start).Round(time.Millisecond), herr)
			}
		}
	}
}

func TestHWProbeAll(t *testing.T) {
	d := hwDriver(t)
	for _, dev := range d.cfg.Devices {
		if err := d.Probe(context.Background(), dev.ID); err != nil {
			t.Errorf("%s: %v", dev.ID, err)
		}
	}
}

func TestHWReboot(t *testing.T) {
	d := hwDriver(t)
	for _, dev := range d.cfg.Devices {
		start := time.Now()
		if err := d.Reboot(context.Background(), dev.ID); err != nil {
			t.Errorf("%s: %v", dev.ID, err)
			continue
		}
		t.Logf("%s reboot->READY %v", dev.ID, time.Since(start).Round(time.Millisecond))
		if err := d.Probe(context.Background(), dev.ID); err != nil {
			t.Errorf("%s probe after reboot: %v", dev.ID, err)
		}
	}
}

// TestHWConsole checks the console round-trip and that the golden firmware is line-oriented:
// "PING" without a newline gets no answer until the newline arrives.
func TestHWConsole(t *testing.T) {
	d := hwDriver(t)
	id := d.cfg.Devices[0].ID
	ctx := context.Background()
	c, err := d.Console(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	p := c.(*console).port
	if _, err := c.Write([]byte("\nPING")); err != nil {
		t.Fatal(err)
	}
	if err := waitLine(ctx, p, 1500*time.Millisecond, "PONG"); err == nil {
		t.Fatal("PONG for a PING without newline: firmware is not line-oriented")
	}
	if _, err := c.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	if err := waitLine(ctx, p, 2*time.Second, "PONG"); err != nil {
		t.Fatalf("no PONG after completing the line: %v", err)
	}
	// An over-long line is ignored as a whole, even though it ends in PING.
	if _, err := c.Write([]byte(strings.Repeat("x", 100) + "PING\n")); err != nil {
		t.Fatal(err)
	}
	if err := waitLine(ctx, p, 1500*time.Millisecond, "PONG"); err == nil {
		t.Fatal("PONG for an over-long line")
	}
}

func TestHWFlashGolden(t *testing.T) {
	d := hwDriver(t)
	for _, dev := range d.cfg.Devices {
		start := time.Now()
		if err := d.Flash(context.Background(), dev.ID, nil); err != nil {
			t.Errorf("%s: %v", dev.ID, err)
			continue
		}
		if err := d.waitHealthy(context.Background(), d.devices[dev.ID], d.cfg.Timeouts.Boot); err != nil {
			t.Errorf("%s not healthy after flash: %v", dev.ID, err)
		}
		t.Logf("%s flash golden %v", dev.ID, time.Since(start).Round(time.Millisecond))
	}
}

func TestHWPowerCycle(t *testing.T) {
	d := hwDriver(t)
	for _, dev := range d.cfg.Devices {
		start := time.Now()
		if err := d.PowerCycle(context.Background(), dev.ID); err != nil {
			t.Errorf("%s: %v", dev.ID, err)
			continue
		}
		t.Logf("%s powercycle->PONG %v", dev.ID, time.Since(start).Round(time.Millisecond))
	}
}
