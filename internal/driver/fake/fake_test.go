package fake

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
)

var (
	esp1 = driver.DeviceInfo{ID: "esp-01", Model: "esp32s3"}
	esp2 = driver.DeviceInfo{ID: "esp-02", Model: "esp32s3"}
)

// action calls one Driver method by name so tests can loop over all of them.
func action(t *testing.T, ctx context.Context, d *Driver, name, id string) error {
	t.Helper()
	switch name {
	case "probe":
		return d.Probe(ctx, id)
	case "reboot":
		return d.Reboot(ctx, id)
	case "powercycle":
		return d.PowerCycle(ctx, id)
	case "flash":
		return d.Flash(ctx, id, []byte{0x01})
	case "console":
		_, err := d.Console(ctx, id)
		return err
	}
	t.Fatalf("unknown action %q", name)
	return nil
}

var allActions = []string{"probe", "reboot", "powercycle", "flash", "console"}

func TestBreak(t *testing.T) {
	tests := []struct {
		name   string
		breakN int
		probes int
		want   []bool // true = probe succeeded
	}{
		{"healthy", 0, 2, []bool{true, true}},
		{"one failure", 1, 3, []bool{false, true, true}},
		{"two failures", 2, 3, []bool{false, false, true}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := New(esp1, esp2)
			d.Break("esp-01", tc.breakN)
			for i := range tc.probes {
				err := d.Probe(context.Background(), "esp-01")
				if ok := err == nil; ok != tc.want[i] {
					t.Fatalf("probe %d: err = %v, want success=%v", i, err, tc.want[i])
				}
				if err != nil && !errors.Is(err, driver.ErrNoResponse) {
					t.Errorf("probe %d: err = %v, want ErrNoResponse", i, err)
				}
			}
			// Breaking esp-01 must not affect esp-02.
			if err := d.Probe(context.Background(), "esp-02"); err != nil {
				t.Errorf("esp-02 probe: %v", err)
			}
		})
	}
}

func TestCallsRecorded(t *testing.T) {
	d := New(esp1, esp2)
	ctx := context.Background()
	for _, a := range allActions {
		_ = action(t, ctx, d, a, "esp-01") // console returns ErrNotSupported; still recorded
	}
	_ = d.Reboot(ctx, "esp-02")

	want := []string{
		"probe esp-01", "reboot esp-01", "powercycle esp-01",
		"flash esp-01", "console esp-01", "reboot esp-02",
	}
	if !slices.Equal(d.Calls(), want) {
		t.Errorf("Calls = %q, want %q", d.Calls(), want)
	}
}

func TestRejectedCalls(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name    string
		ctx     context.Context
		id      string
		wantErr error
	}{
		{"cancelled context", cancelled, "esp-01", context.Canceled},
		{"unknown device", context.Background(), "nope", driver.ErrUnknownDevice},
	}
	for _, tc := range tests {
		for _, a := range allActions {
			t.Run(tc.name+"/"+a, func(t *testing.T) {
				d := New(esp1)
				err := action(t, tc.ctx, d, a, tc.id)
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("err = %v, want %v", err, tc.wantErr)
				}
				if len(d.Calls()) != 0 {
					t.Errorf("Calls = %q, want none", d.Calls())
				}
			})
		}
	}
}

func TestConsoleNotSupported(t *testing.T) {
	d := New(esp1)
	rwc, err := d.Console(context.Background(), "esp-01")
	if !errors.Is(err, driver.ErrNotSupported) {
		t.Errorf("err = %v, want ErrNotSupported", err)
	}
	if rwc != nil {
		t.Errorf("rwc = %v, want nil", rwc)
	}
}

func TestDiscover(t *testing.T) {
	tests := []struct {
		name    string
		devices []driver.DeviceInfo
		wantIDs []string
	}{
		{"none", nil, nil},
		{"two", []driver.DeviceInfo{esp1, esp2}, []string{"esp-01", "esp-02"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := New(tc.devices...)
			got, err := d.Discover(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, info := range got {
				ids = append(ids, info.ID)
			}
			if !slices.Equal(ids, tc.wantIDs) {
				t.Errorf("IDs = %q, want %q", ids, tc.wantIDs)
			}
		})
	}

	t.Run("returns a copy", func(t *testing.T) {
		d := New(esp1)
		got, _ := d.Discover(context.Background())
		got[0].ID = "changed"
		if err := d.Probe(context.Background(), "esp-01"); err != nil {
			t.Errorf("fake's device list was modified through Discover result: %v", err)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := New(esp1).Discover(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	})
}

func TestName(t *testing.T) {
	if got := New().Name(); got != "fake" {
		t.Errorf("Name() = %q, want %q", got, "fake")
	}
}

// TestConcurrentUse hammers one fake from many goroutines. Run with -race:
// before the mutex this reported data races on broken and calls.
func TestConcurrentUse(t *testing.T) {
	d := New(esp1, esp2)
	d.Break("esp-01", 100)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			ctx := context.Background()
			id := []string{"esp-01", "esp-02"}[i%2]
			for range 20 {
				_ = d.Probe(ctx, id)
				_ = d.Reboot(ctx, id)
				_ = d.Calls()
			}
			d.Break("esp-02", 1)
		})
	}
	wg.Wait()
	if got := len(d.Calls()); got != 50*20*2 {
		t.Errorf("recorded %d calls, want %d", got, 50*20*2)
	}
	// 25 goroutines probed esp-01 500 times in total, more than its 100
	// failures, so the counter must have reached zero exactly once, not gone negative.
	failures := 0
	for range 10 {
		if d.Probe(context.Background(), "esp-01") != nil {
			failures++
		}
	}
	if failures != 0 {
		t.Errorf("esp-01 still broken after 500 probes (100 failures): %d", failures)
	}
}
