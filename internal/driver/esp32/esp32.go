// Package esp32 drives ESP32-S3 DevKitC-1 boards running the golden firmware in firmware/golden,
// attached over their USB-UART bridge (COM port). See docs/spec.md section 8 and docs/hardware.md.
//
// Every device is addressed only by its /dev/serial/by-id path. Each operation opens the port,
// does its work and closes it again, so the port is free for esptool between operations, and a
// per-device lock makes sure two operations (probe, flash, console...) never share it.
package esp32

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/hub"
)

// Compile-time checks.
var (
	_ driver.Driver          = (*Driver)(nil)
	_ driver.PresenceChecker = (*Driver)(nil)
	_ driver.TimeoutProvider = (*Driver)(nil)
)

// StepTimeouts are the recovery step limits, from docs/hardware.md with ample headroom:
// probe measured < 0.1 s, reboot 0.25 s, power-cycle 2.7 s, flash 27 s.
func (d *Driver) StepTimeouts() driver.StepTimeouts {
	return driver.StepTimeouts{Probe: 5 * time.Second, Reboot: 5 * time.Second,
		PowerCycle: 20 * time.Second, Flash: 90 * time.Second}
}

// Present reports whether the device's by-id path exists, without touching the port: the health
// check used while the device is leased (it may be running user firmware).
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

// ErrNoGolden means Flash was asked for the golden image but none is configured or readable.
var ErrNoGolden = errors.New("no golden image configured")

// Device is one attached board.
type Device struct {
	ID          string
	Model       string
	Labels      map[string]string
	ByIDPath    string // /dev/serial/by-id/...
	HubLocation string // uhubctl -l
	HubPort     int    // uhubctl -p
}

// Timeouts for the firmware protocol and the hardware. Values come from the measurements in
// docs/hardware.md (with headroom); zero fields get those defaults.
type Timeouts struct {
	Pong      time.Duration // PING -> PONG (spec: 2 s)
	Ready     time.Duration // reset released -> READY line
	PowerOff  time.Duration // how long power stays off in a power-cycle
	Enumerate time.Duration // power on -> by-id path present again
	Boot      time.Duration // by-id path present -> firmware answers PING
}

// DefaultTimeouts are derived from docs/hardware.md (measured 2026-12-02).
var DefaultTimeouts = Timeouts{
	Pong:      2 * time.Second,
	Ready:     3 * time.Second,
	PowerOff:  2 * time.Second,
	Enumerate: 5 * time.Second,
	Boot:      3 * time.Second,
}

// Config configures the driver.
type Config struct {
	Devices  []Device
	Golden   map[string]string // model -> golden merged .bin, flashed when Flash gets an empty image
	Esptool  string            // esptool binary; "" = "esptool" from PATH
	Hub      hub.Hub
	Timeouts Timeouts
}

// Driver controls a set of ESP32 boards. Safe for concurrent use.
type Driver struct {
	cfg     Config
	devices map[string]*device // fixed after New; no lock needed to read it
	open    func(path string) (port, error)
}

type device struct {
	Device
	// lock is a semaphore (channel with room for one token) rather than a sync.Mutex, because
	// acquiring it must give up when ctx is cancelled, and Mutex.Lock can't be interrupted.
	lock chan struct{}
}

// New returns a driver for the configured devices.
func New(cfg Config) (*Driver, error) {
	t, d := &cfg.Timeouts, DefaultTimeouts
	setDefault(&t.Pong, d.Pong)
	setDefault(&t.Ready, d.Ready)
	setDefault(&t.PowerOff, d.PowerOff)
	setDefault(&t.Enumerate, d.Enumerate)
	setDefault(&t.Boot, d.Boot)
	if cfg.Esptool == "" {
		cfg.Esptool = "esptool"
	}
	drv := &Driver{cfg: cfg, devices: make(map[string]*device), open: openSerial}
	for _, dev := range cfg.Devices {
		if dev.ByIDPath == "" {
			return nil, fmt.Errorf("esp32 device %s: by-id path is required", dev.ID)
		}
		drv.devices[dev.ID] = &device{Device: dev, lock: make(chan struct{}, 1)}
	}
	return drv, nil
}

func setDefault(v *time.Duration, def time.Duration) {
	if *v == 0 {
		*v = def
	}
}

// Name returns "esp32".
func (d *Driver) Name() string { return "esp32" }

// Discover lists the configured devices whose by-id path currently exists.
func (d *Driver) Discover(ctx context.Context) ([]driver.DeviceInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("discover: %w", err)
	}
	var out []driver.DeviceInfo
	for _, dev := range d.cfg.Devices {
		if hub.Exists(dev.ByIDPath) {
			out = append(out, driver.DeviceInfo{ID: dev.ID, Model: dev.Model, Labels: dev.Labels})
		}
	}
	return out, nil
}

// acquire takes the device's lock, giving up if ctx ends first. The caller must call release.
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

// Probe sends PING and expects a PONG line within the Pong timeout. Other lines (boot messages,
// noise) are skipped.
func (d *Driver) Probe(ctx context.Context, id string) error {
	dev, err := d.acquire(ctx, "probe", id)
	if err != nil {
		return err
	}
	defer dev.release()
	if err := d.ping(ctx, dev); err != nil {
		return fmt.Errorf("probe %s: %w", id, err)
	}
	return nil
}

// ping opens the port, sends "\nPING\n" and waits for "PONG". The leading newline ends any
// partial line sitting in the firmware's buffer, which then ignores it as an empty line.
func (d *Driver) ping(ctx context.Context, dev *device) error {
	p, err := d.openPort(dev)
	if err != nil {
		return err
	}
	defer p.Close()
	_ = p.ResetInputBuffer() // drop anything printed before we asked
	if _, err := p.Write([]byte("\nPING\n")); err != nil {
		return fmt.Errorf("write PING: %w: %w", driver.ErrNoResponse, err)
	}
	return waitLine(ctx, p, d.cfg.Timeouts.Pong, "PONG")
}

// openPort opens the device's serial port. A missing by-id path (USB dropped, board unplugged)
// is reported as ErrNoResponse, not ErrUnknownDevice: the device is configured, just not
// answering, and a power-cycle may bring it back.
func (d *Driver) openPort(dev *device) (port, error) {
	if !hub.Exists(dev.ByIDPath) {
		return nil, fmt.Errorf("%s missing: %w", dev.ByIDPath, driver.ErrNoResponse)
	}
	p, err := d.open(dev.ByIDPath)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w: %w", dev.ByIDPath, driver.ErrNoResponse, err)
	}
	return p, nil
}

// Reboot pulses EN low through the RTS line (DTR stays false, so IO0 stays high and the chip
// boots normally rather than into its download mode), then waits for READY.
func (d *Driver) Reboot(ctx context.Context, id string) error {
	dev, err := d.acquire(ctx, "reboot", id)
	if err != nil {
		return err
	}
	defer dev.release()
	if err := d.reset(ctx, dev); err != nil {
		return fmt.Errorf("reboot %s: %w", id, err)
	}
	return nil
}

func (d *Driver) reset(ctx context.Context, dev *device) error {
	p, err := d.openPort(dev)
	if err != nil {
		return err
	}
	defer p.Close()
	if err := p.SetDTR(false); err != nil {
		return fmt.Errorf("set DTR: %w", err)
	}
	if err := p.SetRTS(true); err != nil { // EN low: chip held in reset
		return fmt.Errorf("set RTS: %w", err)
	}
	if err := sleep(ctx, 100*time.Millisecond); err != nil {
		return err
	}
	_ = p.ResetInputBuffer()
	if err := p.SetRTS(false); err != nil { // EN high: chip starts
		return fmt.Errorf("clear RTS: %w", err)
	}
	return waitLine(ctx, p, d.cfg.Timeouts.Ready, "READY")
}

// PowerCycle cuts the board's USB power on the MEGA4 for PowerOff, restores it, waits for the
// by-id path to reappear (USB re-enumeration), then waits until the firmware answers PING.
//
// It waits for PONG rather than the READY line: the board starts booting the moment power returns,
// in parallel with the USB-UART bridge enumerating, so READY is usually printed before the port
// can be opened.
func (d *Driver) PowerCycle(ctx context.Context, id string) error {
	dev, err := d.acquire(ctx, "powercycle", id)
	if err != nil {
		return err
	}
	defer dev.release()
	t := d.cfg.Timeouts
	if err := d.cfg.Hub.Cycle(ctx, dev.HubLocation, dev.HubPort, t.PowerOff); err != nil {
		return fmt.Errorf("powercycle %s: %w", id, err)
	}
	// With uhubctl's libusb fallback the kernel only notices the disconnect when power comes back,
	// so the old by-id link can still exist for a moment after uhubctl returns. Wait (briefly) for
	// it to go before waiting for the new one; if it is already gone this returns at once.
	_ = hub.WaitPath(ctx, dev.ByIDPath, false, 2*time.Second)
	if err := hub.WaitPath(ctx, dev.ByIDPath, true, t.Enumerate); err != nil {
		return fmt.Errorf("powercycle %s: %w: %w", id, driver.ErrNoResponse, err)
	}
	if err := d.waitHealthy(ctx, dev, t.Boot); err != nil {
		return fmt.Errorf("powercycle %s: %w", id, err)
	}
	return nil
}

// waitHealthy pings repeatedly until a PONG arrives or timeout passes.
func (d *Driver) waitHealthy(ctx context.Context, dev *device, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for ctx.Err() == nil {
		if last = d.ping(ctx, dev); last == nil {
			return nil
		}
		_ = sleep(ctx, 100*time.Millisecond) // e.g. port not openable yet while udev settles
	}
	return fmt.Errorf("not healthy within %s: %w", timeout, last)
}

// Flash writes image at offset 0x0 with esptool. image must be a merged binary (bootloader,
// partition table and app in one file). An empty image means the golden image for the device's model (Config.Golden).
// esptool resets the board into its bootloader itself (DTR/RTS) and hard-resets it afterwards.
func (d *Driver) Flash(ctx context.Context, id string, image []byte) error {
	dev, err := d.acquire(ctx, "flash", id)
	if err != nil {
		return err
	}
	defer dev.release()

	file := d.cfg.Golden[dev.Model]
	if len(image) == 0 {
		if file == "" {
			return fmt.Errorf("flash %s: model %q: %w", id, dev.Model, ErrNoGolden)
		}
		if _, err := os.Stat(file); err != nil {
			return fmt.Errorf("flash %s: golden image: %w: %w", id, ErrNoGolden, err)
		}
	} else {
		tmp, err := writeTemp(image)
		if err != nil {
			return fmt.Errorf("flash %s: %w", id, err)
		}
		defer os.Remove(tmp)
		file = tmp
	}
	if !hub.Exists(dev.ByIDPath) {
		return fmt.Errorf("flash %s: %s missing: %w", id, dev.ByIDPath, driver.ErrNoResponse)
	}

	// exec.CommandContext kills esptool if ctx ends (per-step timeout or shutdown).
	cmd := exec.CommandContext(ctx, d.cfg.Esptool,
		"--chip", "esp32s3", "--port", dev.ByIDPath,
		"--before", "default-reset", "--after", "hard-reset",
		"write-flash", "0x0", file)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	// After ctx kills esptool, stop waiting for its output pipe after 2 s: a child process that
	// inherited the pipe would otherwise keep Wait (and this step) blocked past its deadline.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fmt.Errorf("flash %s: esptool: %w; output:\n%s", id, err, tail(out.String(), 20))
	}
	return nil
}

func writeTemp(image []byte) (string, error) {
	f, err := os.CreateTemp("", "fleetd-esp32-*.bin")
	if err != nil {
		return "", fmt.Errorf("temp image: %w", err)
	}
	if _, err := f.Write(image); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", fmt.Errorf("temp image: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", fmt.Errorf("temp image: %w", err)
	}
	return f.Name(), nil
}

// tail returns the last n lines of s (esptool's progress output is long; the end has the error).
func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Console returns the open serial port. The device stays locked (no probes, no flashing) until
// the caller closes it.
func (d *Driver) Console(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	dev, err := d.acquire(ctx, "console", id)
	if err != nil {
		return nil, err
	}
	p, err := d.openPort(dev)
	if err != nil {
		dev.release()
		return nil, fmt.Errorf("console %s: %w", id, err)
	}
	return &console{port: p, dev: dev}, nil
}

// console releases the device lock exactly once, when closed.
type console struct {
	port
	dev  *device
	once sync.Once
}

func (c *console) Close() error {
	var err error
	c.once.Do(func() {
		err = c.port.Close()
		c.dev.release()
	})
	return err
}

// sleep waits d or until ctx ends.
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
