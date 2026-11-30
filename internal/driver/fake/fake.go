package fake

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
)

// Compile-time check that *Driver implements driver.Driver.
var _ driver.Driver = (*Driver)(nil)

// Driver is an in-memory driver for tests. It is safe for concurrent use:
// mu guards broken and calls.
type Driver struct {
	devices []driver.DeviceInfo // never modified after New, so no lock needed

	mu     sync.Mutex
	broken map[string]int // remaining probe failures per device ID
	calls  []string       // every device action in order, e.g. "probe esp-01"
}

// New returns a fake driver that knows about the given devices.
func New(devices ...driver.DeviceInfo) *Driver {
	return &Driver{
		// Clone so a caller passing New(list...) can't change our list later.
		devices: slices.Clone(devices),
		broken:  make(map[string]int),
	}
}

// Break makes the next n probes of device id fail.
func (f *Driver) Break(id string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broken[id] = n
}

// Calls returns a copy of every device action so far, in order, e.g.
// "probe esp-01". Calls that fail before acting (cancelled context,
// unknown ID) are not recorded. It is a copy so the caller can read it
// while other goroutines keep using the driver.
func (f *Driver) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// Name returns "fake".
func (f *Driver) Name() string { return "fake" }

// Discover returns a copy of the devices passed to New.
func (f *Driver) Discover(ctx context.Context) ([]driver.DeviceInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("discover: %w", err)
	}
	return slices.Clone(f.devices), nil
}

// Probe fails with driver.ErrNoResponse while the device is broken (see Break).
func (f *Driver) Probe(ctx context.Context, id string) error {
	if err := f.record(ctx, "probe", id); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.broken[id] > 0 {
		f.broken[id]--
		return fmt.Errorf("probe %s: %w", id, driver.ErrNoResponse)
	}
	return nil
}

// Reboot records the call and succeeds.
func (f *Driver) Reboot(ctx context.Context, id string) error {
	return f.record(ctx, "reboot", id)
}

// PowerCycle records the call and succeeds.
func (f *Driver) PowerCycle(ctx context.Context, id string) error {
	return f.record(ctx, "powercycle", id)
}

// Flash records the call and succeeds. The image contents are ignored.
func (f *Driver) Flash(ctx context.Context, id string, image []byte) error {
	return f.record(ctx, "flash", id)
}

// Console is not supported by the fake.
func (f *Driver) Console(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	if err := f.record(ctx, "console", id); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("console %s: %w", id, driver.ErrNotSupported)
}

// record checks the context and the device ID, then appends the action to
// the call log. It returns an error, without recording, if either check
// fails.
func (f *Driver) record(ctx context.Context, action, id string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s %s: %w", action, id, err)
	}
	known := slices.ContainsFunc(f.devices, func(d driver.DeviceInfo) bool { return d.ID == id })
	if !known {
		return fmt.Errorf("%s %s: %w", action, id, driver.ErrUnknownDevice)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, action+" "+id)
	return nil
}
