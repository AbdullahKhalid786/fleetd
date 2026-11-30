package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// ErrStaleToken means a command carried a fencing token lower than one the
// agent has already accepted for that device.
var ErrStaleToken = errors.New("stale fencing token")

// Fencing remembers the highest fencing token accepted per device and
// rejects anything lower. This is what stops a paused or partitioned old
// lease holder from touching a device that has been leased again: fleetd's
// tokens only go up, so the old holder's commands arrive with a lower one.
//
// The map is persisted to a JSON file before a higher token is accepted,
// so restarting the agent cannot reset the fence.
type Fencing struct {
	mu      sync.Mutex
	path    string // "" means memory only (tests)
	highest map[string]int64
}

// LoadFencing reads the state file. A missing file means a fresh agent.
func LoadFencing(path string) (*Fencing, error) {
	f := &Fencing{path: path, highest: map[string]int64{}}
	if path == "" {
		return f, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read fencing state: %w", err)
	}
	if err := json.Unmarshal(data, &f.highest); err != nil {
		// Refuse to start rather than silently forget every fence.
		return nil, fmt.Errorf("parse fencing state %s: %w", path, err)
	}
	return f, nil
}

// Admit accepts token for device if it is not lower than the highest seen.
// A higher token is persisted before Admit returns nil; if persisting
// fails the command is refused, because acting without a durable fence
// would allow an older token after a restart.
func (f *Fencing) Admit(device string, token int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := f.highest[device]
	if token < cur {
		return fmt.Errorf("device %s: token %d < highest seen %d: %w", device, token, cur, ErrStaleToken)
	}
	if token == cur {
		return nil
	}
	f.highest[device] = token
	if err := f.save(); err != nil {
		f.highest[device] = cur
		return err
	}
	return nil
}

// Highest returns the highest token accepted for device.
func (f *Fencing) Highest(device string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.highest[device]
}

// save writes the map atomically: write a temp file, fsync it, rename it
// over the old one. A crash leaves either the old or the new file, never a
// half-written one. Caller holds f.mu.
func (f *Fencing) save() error {
	if f.path == "" {
		return nil
	}
	data, err := json.Marshal(f.highest)
	if err != nil {
		return fmt.Errorf("encode fencing state: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".fencing-*")
	if err != nil {
		return fmt.Errorf("save fencing state: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("save fencing state: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("save fencing state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("save fencing state: %w", err)
	}
	if err := os.Rename(tmp.Name(), f.path); err != nil {
		return fmt.Errorf("save fencing state: %w", err)
	}
	return nil
}
