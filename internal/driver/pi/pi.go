// Package pi drives a Raspberry Pi Zero W over SSH (the system ssh binary, via os/exec) and the
// MEGA4 hub. See docs/spec.md section 8 and docs/hardware.md for the measured timings that set
// every timeout here.
//
// Reflash is not implemented (Flash returns driver.ErrNotSupported): the recovery ladder therefore
// ends after power-cycle, and a Pi that is still unhealthy goes to QUARANTINED, which is the
// spec's "Pi early stop".
package pi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"go.bug.st/serial"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/hub"
)

var (
	_ driver.Driver          = (*Driver)(nil)
	_ driver.PresenceChecker = (*Driver)(nil)
	_ driver.TimeoutProvider = (*Driver)(nil)
)

// Device is one Pi.
type Device struct {
	ID          string
	Model       string
	Labels      map[string]string
	SSHHost     string // ssh destination, e.g. the ~/.ssh/config alias "pi-01"
	ByIDPath    string // USB gadget serial console, /dev/serial/by-id/...
	HubLocation string
	HubPort     int
}

// Timeouts come from docs/hardware.md (measured 2026-12-02) with headroom.
type Timeouts struct {
	Connect  time.Duration // ssh ConnectTimeout per attempt
	Down     time.Duration // reboot/poweroff issued -> SSH (or gadget) gone; measured 24-26 s
	Up       time.Duration // boot -> SSH answers; measured 170-192 s
	PowerOff time.Duration // power kept off in a power-cycle
}

// DefaultTimeouts: see docs/hardware.md.
var DefaultTimeouts = Timeouts{
	Connect:  5 * time.Second,
	Down:     60 * time.Second,
	Up:       300 * time.Second,
	PowerOff: 3 * time.Second,
}

// Config configures the driver.
type Config struct {
	Devices  []Device
	SSH      string // ssh binary; "" = "ssh"
	Hub      hub.Hub
	Timeouts Timeouts
}

// Driver controls Pis. Safe for concurrent use.
type Driver struct {
	cfg     Config
	devices map[string]*device
}

type device struct {
	Device
	lock chan struct{} // 1-slot semaphore, so acquiring can respect ctx (see esp32)
}

// New returns a driver for the configured devices.
func New(cfg Config) (*Driver, error) {
	t, def := &cfg.Timeouts, DefaultTimeouts
	for _, p := range []struct {
		v *time.Duration
		d time.Duration
	}{
		{&t.Connect, def.Connect}, {&t.Down, def.Down}, {&t.Up, def.Up}, {&t.PowerOff, def.PowerOff},
	} {
		if *p.v == 0 {
			*p.v = p.d
		}
	}
	if cfg.SSH == "" {
		cfg.SSH = "ssh"
	}
	d := &Driver{cfg: cfg, devices: map[string]*device{}}
	for _, dev := range cfg.Devices {
		if dev.SSHHost == "" {
			return nil, fmt.Errorf("pi device %s: ssh_host is required", dev.ID)
		}
		d.devices[dev.ID] = &device{Device: dev, lock: make(chan struct{}, 1)}
	}
	return d, nil
}

// StepTimeouts bound each recovery step: reboot = going down + booting, power-cycle = clean
// poweroff + cut + booting. Flash is not supported.
func (d *Driver) StepTimeouts() driver.StepTimeouts {
	t := d.cfg.Timeouts
	return driver.StepTimeouts{
		Probe:      3 * t.Connect,
		Reboot:     t.Down + t.Up + 30*time.Second,
		PowerCycle: t.Down + t.PowerOff + t.Up + 30*time.Second,
	}
}

// Name returns "pi".
func (d *Driver) Name() string { return "pi" }

// Discover lists Pis whose gadget console is present.
func (d *Driver) Discover(ctx context.Context) ([]driver.DeviceInfo, error) {
	var out []driver.DeviceInfo
	for _, dev := range d.cfg.Devices {
		if hub.Exists(dev.ByIDPath) {
			out = append(out, driver.DeviceInfo{ID: dev.ID, Model: dev.Model, Labels: dev.Labels})
		}
	}
	return out, ctx.Err()
}

func (d *Driver) acquire(ctx context.Context, op, id string) (*device, error) {
	dev := d.devices[id]
	if dev == nil {
		return nil, fmt.Errorf("%s %s: %w", op, id, driver.ErrUnknownDevice)
	}
	select {
	case dev.lock <- struct{}{}:
		return dev, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%s %s: waiting for device lock: %w", op, id, ctx.Err())
	}
}

func (dev *device) release() { <-dev.lock }

// ssh runs a command on the Pi. BatchMode means it never waits for a password prompt.
func (d *Driver) ssh(ctx context.Context, dev *device, remote ...string) (string, error) {
	args := []string{"-o", "BatchMode=yes",
		"-o", fmt.Sprintf("ConnectTimeout=%d", int(d.cfg.Timeouts.Connect/time.Second)),
		dev.SSHHost}
	cmd := exec.CommandContext(ctx, d.cfg.SSH, append(args, remote...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return strings.TrimSpace(out.String()), err
}

// Probe succeeds if `ssh <host> true` succeeds: the OS is up and usable, which a ping would not
// show.
func (d *Driver) Probe(ctx context.Context, id string) error {
	dev, err := d.acquire(ctx, "probe", id)
	if err != nil {
		return err
	}
	defer dev.release()
	if out, err := d.ssh(ctx, dev, "true"); err != nil {
		return fmt.Errorf("probe %s: ssh: %w: %w (%s)", id, driver.ErrNoResponse, err, out)
	}
	return nil
}

// Present reports whether the gadget console exists: used while the Pi is leased.
func (d *Driver) Present(ctx context.Context, id string) error {
	dev := d.devices[id]
	if dev == nil {
		return fmt.Errorf("present %s: %w", id, driver.ErrUnknownDevice)
	}
	if !hub.Exists(dev.ByIDPath) {
		return fmt.Errorf("present %s: %s missing: %w", id, dev.ByIDPath, driver.ErrNoResponse)
	}
	return nil
}

// Reboot runs `sudo reboot`, waits for SSH to go away, then for it to come back.
func (d *Driver) Reboot(ctx context.Context, id string) error {
	dev, err := d.acquire(ctx, "reboot", id)
	if err != nil {
		return err
	}
	defer dev.release()
	// The connection usually drops while reboot runs, so its exit status means nothing; whether
	// the Pi went down is checked below.
	if out, err := d.ssh(ctx, dev, "sudo", "-n", "/usr/sbin/reboot"); err != nil && ctx.Err() == nil &&
		strings.Contains(out, "sudo:") {
		return fmt.Errorf("reboot %s: %s", id, out)
	}
	if err := d.waitSSH(ctx, dev, false, d.cfg.Timeouts.Down); err != nil {
		return fmt.Errorf("reboot %s: %w", id, err)
	}
	if err := d.waitSSH(ctx, dev, true, d.cfg.Timeouts.Up); err != nil {
		return fmt.Errorf("reboot %s: %w", id, err)
	}
	return nil
}

// PowerCycle shuts the Pi down cleanly if it is reachable (protects the SD card), waits for the
// gadget console to vanish (kernel halted), cuts power on the MEGA4 port, and waits for SSH.
func (d *Driver) PowerCycle(ctx context.Context, id string) error {
	dev, err := d.acquire(ctx, "powercycle", id)
	if err != nil {
		return err
	}
	defer dev.release()
	t := d.cfg.Timeouts
	sctx, cancel := context.WithTimeout(ctx, 3*t.Connect)
	_, perr := d.ssh(sctx, dev, "sudo", "-n", "/usr/sbin/poweroff")
	cancel()
	if perr == nil || hub.Exists(dev.ByIDPath) {
		// Reachable (or kernel alive): give the clean shutdown time to finish. A crashed kernel
		// keeps the gadget present, so this ends at the timeout and we cut power anyway.
		if err := hub.WaitPath(ctx, dev.ByIDPath, false, t.Down); err == nil {
			if err := sleep(ctx, 5*time.Second); err != nil { // let the SoC finish halting
				return err
			}
		}
	}
	if err := d.cfg.Hub.Cycle(ctx, dev.HubLocation, dev.HubPort, t.PowerOff); err != nil {
		return fmt.Errorf("powercycle %s: %w", id, err)
	}
	if err := d.waitSSH(ctx, dev, true, t.Up); err != nil {
		return fmt.Errorf("powercycle %s: %w", id, err)
	}
	return nil
}

// waitSSH polls `ssh true` until it succeeds (up=true) or fails (up=false), or timeout.
func (d *Driver) waitSSH(ctx context.Context, dev *device, up bool, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		_, err := d.ssh(ctx, dev, "true")
		if (err == nil) == up {
			return nil
		}
		if ctx.Err() != nil {
			state := "up"
			if !up {
				state = "down"
			}
			return fmt.Errorf("ssh not %s within %s: %w", state, timeout, driver.ErrNoResponse)
		}
		if err := sleep(ctx, time.Second); err != nil && ctx.Err() == nil {
			return err
		}
	}
}

// Flash is not supported: the Pi reflash design (spec section 8) is not built yet.
func (d *Driver) Flash(ctx context.Context, id string, image []byte) error {
	return fmt.Errorf("flash %s: %w", id, driver.ErrNotSupported)
}

// Console opens the USB gadget serial console (a login getty runs on it). The device stays locked
// until Close.
func (d *Driver) Console(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	dev, err := d.acquire(ctx, "console", id)
	if err != nil {
		return nil, err
	}
	p, err := serial.Open(dev.ByIDPath, &serial.Mode{BaudRate: 115200})
	if err != nil {
		dev.release()
		return nil, fmt.Errorf("console %s: open %s: %w: %w", id, dev.ByIDPath, driver.ErrNoResponse, err)
	}
	return &console{Port: p, dev: dev}, nil
}

type console struct {
	serial.Port
	dev  *device
	once sync.Once
}

func (c *console) Close() error {
	var err error
	c.once.Do(func() {
		err = c.Port.Close()
		c.dev.release()
	})
	return err
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
