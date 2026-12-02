package driver

import (
	"context"
	"errors"
	"io"
	"time"
)

// Sentinel errors shared by all drivers. Check them with errors.Is.
var (
	ErrNotSupported  = errors.New("operation not supported")
	ErrUnknownDevice = errors.New("unknown device")
	ErrNoResponse    = errors.New("device not responding")
)

// DeviceInfo describes a device a driver can see.
type DeviceInfo struct {
	ID     string // stable ID; the agent config maps it to a /dev/serial/by-id path
	Model  string
	Labels map[string]string
}

// Driver controls one hardware type. Every method except Name takes a
// context first and must return promptly once it is cancelled.
type Driver interface {
	// Name identifies the driver, e.g. "esp32".
	Name() string
	// Discover lists the devices this driver can currently see.
	Discover(ctx context.Context) ([]DeviceInfo, error)
	// Probe returns nil if the device is healthy.
	Probe(ctx context.Context, id string) error
	// Reboot performs a soft or hardware reset.
	Reboot(ctx context.Context, id string) error
	// PowerCycle cuts and restores the device's USB power.
	PowerCycle(ctx context.Context, id string) error
	// Flash writes image to the device.
	Flash(ctx context.Context, id string, image []byte) error
	// Console opens a byte stream to the device's console. The caller
	// must Close it.
	Console(ctx context.Context, id string) (io.ReadWriteCloser, error)
}

// PresenceChecker is implemented by drivers that can tell whether a device is still attached
// without talking to it. The agent uses it instead of Probe for LEASED devices, which may be
// running user firmware that must not receive health-check traffic.
type PresenceChecker interface {
	Present(ctx context.Context, id string) error
}

// StepTimeouts bounds each recovery step for one hardware type, so a hung step cannot consume
// the whole command deadline. Zero means "no limit beyond the caller's context".
type StepTimeouts struct {
	Probe, Reboot, PowerCycle, Flash time.Duration
}

// TimeoutProvider is implemented by drivers that know their own step timeouts (from the measured
// timings in docs/hardware.md).
type TimeoutProvider interface {
	StepTimeouts() StepTimeouts
}
