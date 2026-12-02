// Package inject holds the fault-injection helpers shared by cmd/fleet-inject and the hardware
// recovery tests.
package inject

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SysfsDevice returns the sysfs directory of the USB device behind a /dev/serial/by-id path:
// by-id link -> /dev/ttyACMn -> /sys/class/tty/ttyACMn/device (the USB *interface*, e.g.
// 3-4.1:1.0) -> its parent, the USB device (3-4.1), which has the `authorized` file.
func SysfsDevice(byID string) (string, error) {
	tty, err := filepath.EvalSymlinks(byID)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", byID, err)
	}
	iface, err := filepath.EvalSymlinks(filepath.Join("/sys/class/tty", filepath.Base(tty), "device"))
	if err != nil {
		return "", fmt.Errorf("sysfs for %s: %w", tty, err)
	}
	return filepath.Dir(iface), nil
}

// USBDrop deauthorizes the device: the kernel disconnects it and its by-id path disappears. It stays
// gone until it is re-enumerated (a power-cycle).
func USBDrop(byID string) error {
	dir, err := SysfsDevice(byID)
	if err != nil {
		return err
	}
	f := filepath.Join(dir, "authorized")
	if err := os.WriteFile(f, []byte("0"), 0); err != nil {
		return fmt.Errorf("write %s: %w (is deploy/udev/52-uhubctl.rules installed?)", f, err)
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(byID); err != nil {
			fmt.Printf("usb-drop: %s deauthorized, %s gone\n", filepath.Base(dir), byID)
			return nil
		}
	}
	return fmt.Errorf("usb-drop: %s still present", byID)
}

// Reader is the read side of a serial port with a read timeout.
type Reader interface {
	Read([]byte) (int, error)
	SetReadTimeout(time.Duration) error
}

// WaitLine reads until a line containing want arrives or timeout passes.
func WaitLine(p Reader, timeout time.Duration, want string) error {
	_ = p.SetReadTimeout(100 * time.Millisecond)
	var got []byte
	buf := make([]byte, 256)
	for end := time.Now().Add(timeout); time.Now().Before(end); {
		n, err := p.Read(buf)
		if err != nil {
			return err
		}
		got = append(got, buf[:n]...)
		for _, line := range bytes.Split(got, []byte("\n")) {
			if strings.Contains(string(line), want) {
				return nil
			}
		}
	}
	return fmt.Errorf("no %q within %s (got %q)", want, timeout, got)
}
