package recovery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/fake"
)

const devID = "esp-01"

var (
	esp1   = driver.DeviceInfo{ID: devID, Model: "esp32s3"}
	golden = []byte("golden-image")
)

func TestRecoverLadder(t *testing.T) {
	tests := []struct {
		name       string
		failures   int // probes that fail before the device is healthy
		wantStep   string
		quarantine bool
		wantCalls  []string
	}{
		{"healthy", 0, "", false, []string{"probe esp-01"}},
		{"fixed by reboot", 1, "reboot", false, []string{
			"probe esp-01", "reboot esp-01", "probe esp-01"}},
		{"fixed by powercycle", 2, "powercycle", false, []string{
			"probe esp-01", "reboot esp-01", "probe esp-01",
			"powercycle esp-01", "probe esp-01"}},
		{"fixed by reflash", 3, "reflash", false, []string{
			"probe esp-01", "reboot esp-01", "probe esp-01",
			"powercycle esp-01", "probe esp-01", "flash esp-01", "probe esp-01"}},
		{"quarantined", 4, "", true, []string{
			"probe esp-01", "reboot esp-01", "probe esp-01",
			"powercycle esp-01", "probe esp-01", "flash esp-01", "probe esp-01"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := fake.New(esp1)
			d.Break(devID, tc.failures)

			step, err := Recover(context.Background(), d, devID, golden)

			if got := errors.Is(err, ErrQuarantine); got != tc.quarantine {
				t.Fatalf("err = %v, want quarantine=%v", err, tc.quarantine)
			}
			if !tc.quarantine && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if step != tc.wantStep {
				t.Errorf("step = %q, want %q", step, tc.wantStep)
			}
			if !slices.Equal(d.Calls(), tc.wantCalls) {
				t.Errorf("Calls = %q\nwant    %q", d.Calls(), tc.wantCalls)
			}
		})
	}
}

func TestRecoverUnknownDevice(t *testing.T) {
	d := fake.New(esp1)
	step, err := Recover(context.Background(), d, "nope", golden)

	if !errors.Is(err, driver.ErrUnknownDevice) {
		t.Errorf("err = %v, want ErrUnknownDevice", err)
	}
	if errors.Is(err, ErrQuarantine) {
		t.Errorf("err = %v, must not be ErrQuarantine", err)
	}
	if step != "" {
		t.Errorf("step = %q, want empty", step)
	}
	if len(d.Calls()) != 0 {
		t.Errorf("Calls = %q, want no steps attempted", d.Calls())
	}
}

// spyDriver embeds *fake.Driver, so it has all the fake's methods, and
// overrides a few to observe or change behaviour.
type spyDriver struct {
	*fake.Driver
	flashed            []byte
	afterReboot        func() // if set, runs after Reboot
	rebootErr          error  // if set, Reboot returns it
	vanishOnPowerCycle bool   // if set, the probe after PowerCycle reports the device missing
	vanishNextProbe    bool
}

func (s *spyDriver) Flash(ctx context.Context, id string, image []byte) error {
	s.flashed = image
	return s.Driver.Flash(ctx, id, image)
}

func (s *spyDriver) Reboot(ctx context.Context, id string) error {
	err := s.Driver.Reboot(ctx, id)
	if s.afterReboot != nil {
		s.afterReboot()
	}
	if s.rebootErr != nil {
		return s.rebootErr
	}
	return err
}

func (s *spyDriver) PowerCycle(ctx context.Context, id string) error {
	s.vanishNextProbe = s.vanishOnPowerCycle
	return s.Driver.PowerCycle(ctx, id)
}

func (s *spyDriver) Probe(ctx context.Context, id string) error {
	if s.vanishNextProbe {
		s.vanishNextProbe = false
		return fmt.Errorf("probe %s: %w", id, driver.ErrUnknownDevice)
	}
	return s.Driver.Probe(ctx, id)
}

func TestRecoverPassesGoldenToFlash(t *testing.T) {
	spy := &spyDriver{Driver: fake.New(esp1)}
	spy.Break(devID, 3) // fails until after reflash

	step, err := Recover(context.Background(), spy, devID, golden)
	if err != nil || step != "reflash" {
		t.Fatalf("Recover = (%q, %v), want (reflash, nil)", step, err)
	}
	if !bytes.Equal(spy.flashed, golden) {
		t.Errorf("Flash got %q, want %q", spy.flashed, golden)
	}
}

func TestRecoverCancelledMidLadder(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	spy := &spyDriver{Driver: fake.New(esp1), afterReboot: cancel}
	spy.Break(devID, 4) // would end in quarantine if not cancelled

	step, err := Recover(ctx, spy, devID, golden)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrQuarantine) {
		t.Errorf("err = %v, must not be ErrQuarantine", err)
	}
	if step != "" {
		t.Errorf("step = %q, want empty", step)
	}
	if slices.Contains(spy.Calls(), "powercycle esp-01") {
		t.Errorf("powercycle ran after cancellation: Calls = %q", spy.Calls())
	}
}

// TestRecoverDeviceVanishesMidLadder checks that ErrUnknownDevice from a
// probe inside the ladder (USB re-enumeration) does not stop recovery.
func TestRecoverDeviceVanishesMidLadder(t *testing.T) {
	spy := &spyDriver{Driver: fake.New(esp1), vanishOnPowerCycle: true}
	spy.Break(devID, 2) // initial and post-reboot probes fail

	step, err := Recover(context.Background(), spy, devID, golden)
	if err != nil || step != "reflash" {
		t.Fatalf("Recover = (%q, %v), want (reflash, nil)", step, err)
	}
}

// TestRecoverSkipsFailedStep checks that a step returning an error is
// skipped without a probe, and the ladder moves on to the next step.
func TestRecoverSkipsFailedStep(t *testing.T) {
	spy := &spyDriver{Driver: fake.New(esp1), rebootErr: errors.New("serial port busy")}
	spy.Break(devID, 1) // only the initial probe fails

	step, err := Recover(context.Background(), spy, devID, golden)
	if err != nil || step != "powercycle" {
		t.Fatalf("Recover = (%q, %v), want (powercycle, nil)", step, err)
	}
	want := []string{"probe esp-01", "reboot esp-01", "powercycle esp-01", "probe esp-01"}
	if !slices.Equal(spy.Calls(), want) {
		t.Errorf("Calls = %q\nwant    %q", spy.Calls(), want)
	}
}

// hungRebootDriver's Reboot blocks until its context ends, like a reset that never completes.
// It provides step timeouts, so Recover must cut the reboot short and escalate.
type hungRebootDriver struct{ *fake.Driver }

func (h hungRebootDriver) Reboot(ctx context.Context, id string) error {
	<-ctx.Done()
	return ctx.Err()
}

func (h hungRebootDriver) StepTimeouts() driver.StepTimeouts {
	return driver.StepTimeouts{Reboot: 50 * time.Millisecond}
}

func TestRecoverHungStepTimesOut(t *testing.T) {
	f := fake.New(driver.DeviceInfo{ID: "d1"})
	f.Break("d1", 1) // initial probe fails; the timed-out reboot is skipped; probe after powercycle passes
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	step, err := Recover(ctx, hungRebootDriver{f}, "d1", nil)
	if err != nil || step != "powercycle" {
		t.Fatalf("step=%q err=%v, want powercycle after the hung reboot timed out", step, err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("took %v: the hung reboot consumed the overall deadline", time.Since(start))
	}
}
