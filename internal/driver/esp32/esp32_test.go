package esp32

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
)

// fakePort simulates a board on the other end of the serial line. respond is called with each
// complete line the driver writes and returns what the "firmware" prints back.
type fakePort struct {
	mu      sync.Mutex
	out     []byte // bytes waiting to be read by the driver
	written []byte
	events  []string // "dtr=false", "rts=true", ...
	closed  bool
	respond func(line string) string
	onReset func() string // printed when RTS goes true -> false
	rts     bool
}

func (p *fakePort) Read(b []byte) (int, error) {
	p.mu.Lock()
	n := copy(b, p.out)
	p.out = p.out[n:]
	p.mu.Unlock()
	if n == 0 {
		time.Sleep(5 * time.Millisecond) // behave like a short read timeout
	}
	return n, nil
}

func (p *fakePort) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.written = append(p.written, b...)
	for _, line := range strings.Split(string(b), "\n") {
		if line != "" && p.respond != nil {
			p.out = append(p.out, p.respond(line)...)
		}
	}
	return len(b), nil
}

func (p *fakePort) Close() error                       { p.closed = true; return nil }
func (p *fakePort) SetReadTimeout(time.Duration) error { return nil }
func (p *fakePort) ResetInputBuffer() error            { p.mu.Lock(); p.out = nil; p.mu.Unlock(); return nil }
func (p *fakePort) SetDTR(v bool) error {
	p.events = append(p.events, "dtr="+boolStr(v))
	return nil
}

func (p *fakePort) SetRTS(v bool) error {
	p.events = append(p.events, "rts="+boolStr(v))
	if p.rts && !v && p.onReset != nil {
		p.mu.Lock()
		p.out = append(p.out, p.onReset()...)
		p.mu.Unlock()
	}
	p.rts = v
	return nil
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// newTestDriver returns a driver with one device whose by-id path is a real (temporary) file,
// talking to port.
func newTestDriver(t *testing.T, p *fakePort) (*Driver, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usb-test-if00")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := New(Config{
		Devices:  []Device{{ID: "esp-x", Model: "esp32-s3", ByIDPath: path}},
		Timeouts: Timeouts{Pong: 300 * time.Millisecond, Ready: 300 * time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.open = func(string) (port, error) { return p, nil }
	return d, path
}

func TestProbe(t *testing.T) {
	tests := []struct {
		name    string
		respond func(string) string
		wantErr bool
	}{
		{"pong", func(l string) string {
			if l == "PING" {
				return "PONG\r\n"
			}
			return ""
		}, false},
		{"noise before pong", func(l string) string {
			if l == "PING" {
				return "ESP-ROM:esp32s3\r\n\x80garbage\r\nPONG\r\n"
			}
			return ""
		}, false},
		{"glitch byte on pong line", func(l string) string { return "\x80PONG\r\n" }, false},
		{"silent", func(string) string { return "" }, true},
		{"wrong answer", func(string) string { return "PONGX\r\nCRASHLOOP\r\n" }, true},
		{"pong without newline", func(string) string { return "PONG" }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &fakePort{respond: tt.respond}
			d, _ := newTestDriver(t, p)
			err := d.Probe(context.Background(), "esp-x")
			if (err != nil) != tt.wantErr {
				t.Fatalf("Probe err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, driver.ErrNoResponse) {
				t.Errorf("err = %v, want ErrNoResponse", err)
			}
			if got := string(p.written); got != "\nPING\n" {
				t.Errorf("written %q, want %q", got, "\nPING\n")
			}
			if !p.closed {
				t.Error("port not closed")
			}
		})
	}
}

func TestProbeMissingPathAndUnknownID(t *testing.T) {
	p := &fakePort{}
	d, path := newTestDriver(t, p)
	if err := d.Probe(context.Background(), "nope"); !errors.Is(err, driver.ErrUnknownDevice) {
		t.Errorf("unknown id: err = %v, want ErrUnknownDevice", err)
	}
	os.Remove(path) // USB dropped: configured but absent
	err := d.Probe(context.Background(), "esp-x")
	if !errors.Is(err, driver.ErrNoResponse) || errors.Is(err, driver.ErrUnknownDevice) {
		t.Errorf("missing path: err = %v, want ErrNoResponse (not ErrUnknownDevice)", err)
	}
}

func TestReboot(t *testing.T) {
	p := &fakePort{onReset: func() string { return "ESP-ROM:esp32s3-20210327\r\n\x80READY\r\n" }}
	d, _ := newTestDriver(t, p)
	if err := d.Reboot(context.Background(), "esp-x"); err != nil {
		t.Fatal(err)
	}
	want := "dtr=false rts=true rts=false"
	if got := strings.Join(p.events, " "); got != want {
		t.Errorf("line events %q, want %q", got, want)
	}

	silent := &fakePort{}
	d, _ = newTestDriver(t, silent)
	if err := d.Reboot(context.Background(), "esp-x"); !errors.Is(err, driver.ErrNoResponse) {
		t.Errorf("no READY: err = %v, want ErrNoResponse", err)
	}
}

func TestLockRespectsContext(t *testing.T) {
	p := &fakePort{}
	d, _ := newTestDriver(t, p)
	con, err := d.Console(context.Background(), "esp-x") // holds the device lock until Close
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := d.Probe(ctx, "esp-x"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("probe during console: err = %v, want DeadlineExceeded", err)
	}
	con.Close()
	con.Close() // second Close must not release the lock twice (that would block forever)
	p.respond = func(string) string { return "PONG\n" }
	if err := d.Probe(context.Background(), "esp-x"); err != nil {
		t.Errorf("probe after console closed: %v", err)
	}
}

// writeScript creates an executable shell script standing in for esptool/uhubctl.
func writeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFlash(t *testing.T) {
	dir := t.TempDir()
	golden := filepath.Join(dir, "golden.bin")
	os.WriteFile(golden, []byte("GOLDEN"), 0o600)
	argsFile := filepath.Join(dir, "args")

	tests := []struct {
		name     string
		image    []byte
		golden   map[string]string
		script   string
		wantErr  error  // nil = success
		wantOut  string // substring expected in the error
		wantFile string // content of the file passed to esptool
	}{
		{name: "golden", golden: map[string]string{"esp32-s3": golden},
			script: `echo "$@" > ` + argsFile + `; cp "${11}" ` + argsFile + `.img`, wantFile: "GOLDEN"},
		{name: "user image", image: []byte("USER"), golden: map[string]string{},
			script: `echo "$@" > ` + argsFile + `; cp "${11}" ` + argsFile + `.img`, wantFile: "USER"},
		{name: "no golden configured", golden: map[string]string{}, wantErr: ErrNoGolden},
		{name: "esptool fails", image: []byte("X"),
			script: "echo 'A fatal error occurred: Failed to connect'; exit 2", wantOut: "Failed to connect"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &fakePort{}
			d, path := newTestDriver(t, p)
			d.cfg.Golden = tt.golden
			d.cfg.Esptool = writeScript(t, tt.script)
			err := d.Flash(context.Background(), "esp-x", tt.image)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			case tt.wantOut != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantOut) {
					t.Fatalf("err = %v, want it to contain esptool output %q", err, tt.wantOut)
				}
				return
			case err != nil:
				t.Fatal(err)
			}
			args, _ := os.ReadFile(argsFile)
			wantPrefix := "--chip esp32s3 --port " + path + " --before default-reset --after hard-reset write-flash 0x0 "
			if !strings.HasPrefix(string(args), wantPrefix) {
				t.Errorf("esptool args %q, want prefix %q", args, wantPrefix)
			}
			img, _ := os.ReadFile(argsFile + ".img")
			if string(img) != tt.wantFile {
				t.Errorf("flashed %q, want %q", img, tt.wantFile)
			}
		})
	}
}

func TestFlashCancelled(t *testing.T) {
	p := &fakePort{}
	d, _ := newTestDriver(t, p)
	d.cfg.Esptool = writeScript(t, "sleep 10")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := d.Flash(ctx, "esp-x", []byte("X"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("esptool was not killed when ctx expired")
	}
}

func TestPowerCycle(t *testing.T) {
	p := &fakePort{respond: func(string) string { return "PONG\n" }}
	d, path := newTestDriver(t, p)
	d.devices["esp-x"].HubLocation, d.devices["esp-x"].HubPort = "3-4", 2
	// The fake uhubctl removes the by-id path and recreates it shortly after, like re-enumeration.
	d.cfg.Hub.Uhubctl = writeScript(t, `echo "$@" > `+path+`.args; rm -f `+path+
		`; (sleep 0.3; touch `+path+`) & echo "Sent power off request"; echo "Sent power on request"`)
	if err := d.PowerCycle(context.Background(), "esp-x"); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(path + ".args")
	if got, want := strings.TrimSpace(string(args)), "-l 3-4 -p 2 -a cycle -d 2"; got != want {
		t.Errorf("uhubctl args %q, want %q", got, want)
	}

	// uhubctl that finds no hub (exit 0, no "Sent power") must be an error.
	d.cfg.Hub.Uhubctl = writeScript(t, `echo "No compatible devices detected!"`)
	if err := d.PowerCycle(context.Background(), "esp-x"); err == nil ||
		!strings.Contains(err.Error(), "No compatible devices") {
		t.Errorf("err = %v, want uhubctl output in error", err)
	}
}
