package esp32

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"go.bug.st/serial"

	"github.com/AbdullahKhalid786/fleetd/internal/driver"
)

// port is the part of serial.Port the driver uses. Tests substitute a fake.
type port interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
	SetDTR(bool) error
	SetRTS(bool) error
	SetReadTimeout(time.Duration) error
	ResetInputBuffer() error
}

// openSerial opens path at 115200 8N1 with DTR and RTS both de-asserted from the start.
// On the DevKitC's auto-reset circuit, both lines de-asserted means "EN high, IO0 high": opening the
// port does not reset the board. (Without InitialStatusBits, Linux asserts both on open, and the
// transition can glitch EN.)
func openSerial(path string) (port, error) {
	return serial.Open(path, &serial.Mode{
		BaudRate:          115200,
		InitialStatusBits: &serial.ModemOutputBits{DTR: false, RTS: false},
	})
}

// printable keeps only printable ASCII. Resetting the chip glitches the UART line, which shows up
// as a stray byte such as 0x80 in front of the first line ("\x80READY"); without this the line
// would never compare equal.
func printable(b []byte) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c >= 0x20 && c <= 0x7e {
			out = append(out, c)
		}
	}
	return strings.TrimSpace(string(out))
}

// waitLine reads lines from p until one equals want (after trimming whitespace), timeout passes,
// or ctx ends. Lines are compared after printable(). Other lines are ignored: boot ROM messages, an echo, noise.
func waitLine(ctx context.Context, p port, timeout time.Duration, want string) error {
	deadline := time.Now().Add(timeout)
	if err := p.SetReadTimeout(50 * time.Millisecond); err != nil {
		return fmt.Errorf("set read timeout: %w", err)
	}
	var pending []byte
	buf := make([]byte, 256)
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("waiting for %s: %w", want, err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no %s within %s: %w", want, timeout, driver.ErrNoResponse)
		}
		n, err := p.Read(buf) // returns 0, nil after the 50 ms read timeout
		if err != nil {
			return fmt.Errorf("read: %w: %w", driver.ErrNoResponse, err)
		}
		pending = append(pending, buf[:n]...)
		for {
			i := bytes.IndexByte(pending, '\n')
			if i < 0 {
				break
			}
			line := printable(pending[:i])
			pending = pending[i+1:]
			if line == want {
				return nil
			}
		}
		if len(pending) > 4096 { // a "line" this long is garbage (wrong baud rate?); drop it
			pending = pending[:0]
		}
	}
}
