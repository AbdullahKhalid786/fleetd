package recovery

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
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
//
// If d implements driver.TimeoutProvider, every probe and step runs under its own timeout, so one
// hung step (a reboot that never finishes, an esptool that stalls) fails on its own and the ladder
// escalates, instead of the hang eating the whole command deadline.
func Recover(ctx context.Context, d driver.Driver, id string, golden []byte) (step string, err error) {
	var t driver.StepTimeouts
	if tp, ok := d.(driver.TimeoutProvider); ok {
		t = tp.StepTimeouts()
	}
	probe := func() error {
		return withTimeout(ctx, t.Probe, func(c context.Context) error { return d.Probe(c, id) })
	}

	err = probe()
	if err == nil {
		return "", nil
	}
	// A device the driver doesn't know about is missing, not broken: the
	// caller should mark it Offline. Recovery can't help, so stop here.
	if errors.Is(err, driver.ErrUnknownDevice) {
		return "", fmt.Errorf("recover %s: %w", id, err)
	}

	steps := []struct {
		name    string
		timeout time.Duration
		run     func(ctx context.Context, id string) error
	}{
		{"reboot", t.Reboot, d.Reboot},
		{"powercycle", t.PowerCycle, d.PowerCycle},
		{"reflash", t.Flash, func(ctx context.Context, id string) error {
			return d.Flash(ctx, id, golden)
		}},
	}

	for _, s := range steps {
		// A cancelled context is not a device fault: report it rather than
		// letting every step fail and quarantining a healthy device.
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("recover %s: before %s: %w", id, s.name, err)
		}
		sctx, span := otel.Tracer("fleet-agent").Start(ctx, "recovery."+s.name,
			trace.WithAttributes(attribute.String("device_id", id)))
		err := withTimeout(sctx, s.timeout, func(c context.Context) error { return s.run(c, id) })
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
		if errors.Is(err, driver.ErrNotSupported) {
			continue // e.g. the Pi can't reflash: skip straight on (and so to quarantine)
		}
		if err != nil {
			continue // this step failed or timed out; escalate to the next one
		}
		// Any probe error here, including ErrUnknownDevice, just means "not
		// healthy yet". A device can briefly vanish while USB re-enumerates
		// after a power-cycle or reflash, so we keep escalating.
		if err := probe(); err == nil {
			return s.name, nil
		}
	}
	return "", fmt.Errorf("recover %s: %w", id, ErrQuarantine)
}

// withTimeout runs f under a child context limited to timeout (0 = only ctx's own deadline).
func withTimeout(ctx context.Context, timeout time.Duration, f func(context.Context) error) error {
	if timeout <= 0 {
		return f(ctx)
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return f(c)
}
