package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFencingAdmit(t *testing.T) {
	f, err := LoadFencing("")
	if err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		token   int64
		wantErr error
		highest int64
	}{
		{1, nil, 1},
		{1, nil, 1}, // equal is fine (several commands per lease)
		{3, nil, 3},
		{2, ErrStaleToken, 3},
		{0, ErrStaleToken, 3},
		{4, nil, 4},
	}
	for i, s := range steps {
		if err := f.Admit("esp-01", s.token); !errors.Is(err, s.wantErr) {
			t.Errorf("step %d: Admit(%d) = %v, want %v", i, s.token, err, s.wantErr)
		}
		if got := f.Highest("esp-01"); got != s.highest {
			t.Errorf("step %d: highest = %d, want %d", i, got, s.highest)
		}
	}
	if err := f.Admit("esp-02", 1); err != nil {
		t.Errorf("devices are fenced independently: %v", err)
	}
}

func TestFencingSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fencing.json")
	f, err := LoadFencing(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Admit("esp-01", 7); err != nil {
		t.Fatal(err)
	}
	// "Restart": load the same file into a new Fencing.
	f2, err := LoadFencing(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f2.Admit("esp-01", 6); !errors.Is(err, ErrStaleToken) {
		t.Errorf("after restart Admit(6) = %v, want ErrStaleToken", err)
	}
}

func TestFencingCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fencing.json")
	os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := LoadFencing(path); err == nil {
		t.Error("corrupt state file was accepted; agent must refuse to start")
	}
}

func TestFencingPersistFailureRefuses(t *testing.T) {
	f, err := LoadFencing(filepath.Join(t.TempDir(), "missing-dir", "fencing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Admit("esp-01", 1); err == nil {
		t.Error("Admit succeeded although the fence could not be saved")
	}
	if f.Highest("esp-01") != 0 {
		t.Error("in-memory fence advanced although saving failed")
	}
}
