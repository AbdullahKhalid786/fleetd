package fake

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
)

// Compile-time check that *Driver implements driver.Driver.
var _ driver.Driver = (*Driver)(nil)

// Driver is an in-memory driver for tests.
//
// It is NOT safe for concurrent use: all methods read and write its fields
// without locking. A mutex is added in Phase 2.
type Driver struct {
	devices []driver.DeviceInfo
	broken  map[string]int // remaining probe failures per device ID

	// Calls records every device action in order, e.g. "probe esp-01".
	// Calls that fail before acting (cancelled context, unknown ID) are
	// not recorded.
	Calls []string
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
	f.broken[id] = n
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
// Calls. It returns an error, without recording, if either check fails.
func (f *Driver) record(ctx context.Context, action, id string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s %s: %w", action, id, err)
	}
	known := slices.ContainsFunc(f.devices, func(d driver.DeviceInfo) bool { return d.ID == id })
	if !known {
		return fmt.Errorf("%s %s: %w", action, id, driver.ErrUnknownDevice)
	}
	f.Calls = append(f.Calls, action+" "+id)
	return nil
}
