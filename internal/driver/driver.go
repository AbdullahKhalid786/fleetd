package driver

import (
	"context"
	"errors"
	"io"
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
