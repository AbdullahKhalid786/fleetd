// Package hub switches USB port power on the agent host's hub (the UUGear MEGA4) by running the
// uhubctl binary, and waits for USB devices to re-enumerate afterwards. Both real drivers (esp32
// and pi) use it for PowerCycle.
package hub

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ErrTimeout means a device path did not appear (or disappear) in time.
var ErrTimeout = errors.New("timed out waiting for device path")

// Hub runs uhubctl. The zero value uses "uhubctl" from PATH.
type Hub struct {
	Uhubctl string // path to the uhubctl binary; "" = "uhubctl"
}

func (h Hub) bin() string {
	if h.Uhubctl == "" {
		return "uhubctl"
	}
	return h.Uhubctl
}

// Cycle turns port off, waits off (uhubctl -d, whole seconds, at least 1), and turns it on again.
func (h Hub) Cycle(ctx context.Context, location string, port int, off time.Duration) error {
	secs := max(1, int(off.Round(time.Second)/time.Second))
	return h.run(ctx, location, port, "cycle", "-d", strconv.Itoa(secs))
}

// Off cuts power to port.
func (h Hub) Off(ctx context.Context, location string, port int) error {
	return h.run(ctx, location, port, "off")
}

// On restores power to port.
func (h Hub) On(ctx context.Context, location string, port int) error {
	return h.run(ctx, location, port, "on")
}

func (h Hub) run(ctx context.Context, location string, port int, action string, extra ...string) error {
	if location == "" || port <= 0 {
		return fmt.Errorf("uhubctl %s: hub location and port must be configured (got %q, %d)", action, location, port)
	}
	args := append([]string{"-l", location, "-p", strconv.Itoa(port), "-a", action}, extra...)
	cmd := exec.CommandContext(ctx, h.bin(), args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.WaitDelay = 2 * time.Second // see esp32.Flash: don't let an inherited pipe block past ctx
	err := cmd.Run()
	// uhubctl exits 0 even when it found no matching hub (e.g. missing permissions), so check
	// its output as well as the exit status.
	if err == nil && !strings.Contains(out.String(), "Sent power") {
		err = errors.New("no power change reported (hub not found or no permission?)")
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		return fmt.Errorf("uhubctl %s: %w; output: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return nil
}

// WaitPath polls until path exists (present=true) or is gone (present=false), until timeout or
// ctx ends. Polling every 100 ms is simpler than inotify and costs nothing at this scale.
func WaitPath(ctx context.Context, path string, present bool, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		if Exists(path) == present {
			return nil
		}
		select {
		case <-ctx.Done():
			want := "appear"
			if !present {
				want = "disappear"
			}
			return fmt.Errorf("%s did not %s within %s: %w", path, want, timeout, ErrTimeout)
		case <-tick.C:
		}
	}
}

// Exists reports whether path exists (following symlinks, so a dangling by-id link is "absent").
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
