package recovery

import (
	"context"
	"errors"
	"fmt"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
)

// ErrQuarantine means every recovery step was tried and the device is still
// unhealthy. The caller should move the device to Quarantined.
var ErrQuarantine = errors.New("all recovery steps failed")

// Recover tries to bring device id back to health using d, escalating
// through reboot, power-cycle and reflash (writing golden).
//
// golden may be nil, meaning "use the agent's local golden image"; fleetd
// always passes nil (docs/spec.md sections 8 and 9).
//
// It returns the name of the step after which the device probed healthy,
// or "" if it was already healthy. If every step fails it returns an error
// wrapping ErrQuarantine. If ctx is cancelled, or the device is unknown to
// the driver, it returns that error instead, never ErrQuarantine.
func Recover(ctx context.Context, d driver.Driver, id string, golden []byte) (step string, err error) {
	err = d.Probe(ctx, id)
	if err == nil {
		return "", nil
	}
	// A device the driver doesn't know about is missing, not broken: the
	// caller should mark it Offline. Recovery can't help, so stop here.
	if errors.Is(err, driver.ErrUnknownDevice) {
		return "", fmt.Errorf("recover %s: %w", id, err)
	}

	// TODO(Phase 4/5): add a per-step timeout column so a hung step cannot
	// consume the caller's whole deadline (docs/spec.md section 9).
	steps := []struct {
		name string
		run  func(ctx context.Context, id string) error
	}{
		{"reboot", d.Reboot},
		{"powercycle", d.PowerCycle},
		{"reflash", func(ctx context.Context, id string) error {
			return d.Flash(ctx, id, golden)
		}},
	}

	for _, s := range steps {
		// A cancelled context is not a device fault: report it rather than
		// letting every step fail and quarantining a healthy device.
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("recover %s: before %s: %w", id, s.name, err)
		}
		if err := s.run(ctx, id); err != nil {
			continue // this step failed; escalate to the next one
		}
		// Any probe error here, including ErrUnknownDevice, just means "not
		// healthy yet". A device can briefly vanish while USB re-enumerates
		// after a power-cycle or reflash, so we keep escalating.
		if err := d.Probe(ctx, id); err == nil {
			return s.name, nil
		}
	}
	return "", fmt.Errorf("recover %s: %w", id, ErrQuarantine)
}
