// Command fleet-inject injects hardware faults for the recovery campaign (docs/spec.md section 16).
// Run it on the agent host; devices are looked up in the agent config.
//
//	fleet-inject [--config deploy/agent.hardware.yaml] esp-hang <id>       send HANG: firmware freezes
//	fleet-inject [--config ...] esp-crashloop <id>  flash firmware/crashloop: boots, panics, repeats
//	fleet-inject [--config ...] usb-drop <id>       deauthorize the USB device: it vanishes from the bus
//	fleet-inject [--config ...] pi-crash <id>       kernel panic via sudo /usr/local/sbin/fleet-crash
//
// usb-drop writes 0 to the device's sysfs `authorized` file. deploy/udev/52-uhubctl.rules gives the
// dialout group write access to that file for devices on the MEGA4, so no sudo is needed. Only a
// power-cycle (re-enumeration) brings the device back.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"go.bug.st/serial"

	"github.com/AbdullahKhalid786/fleetd/internal/agent"
	"github.com/AbdullahKhalid786/fleetd/internal/inject"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fleet-inject:", err)
		os.Exit(1)
	}
}

func run() error {
	cfgPath := flag.String("config", "deploy/agent.hardware.yaml", "agent config listing the devices")
	crashloop := flag.String("crashloop-image", "firmware/crashloop/build/crashloop.merged.bin", "image for esp-crashloop")
	flag.Parse()
	if flag.NArg() != 2 {
		return errors.New("usage: fleet-inject [flags] esp-hang|esp-crashloop|usb-drop|pi-crash <device-id>")
	}
	fault, id := flag.Arg(0), flag.Arg(1)
	cfg, err := agent.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	var dev *agent.DeviceConfig
	for i := range cfg.Devices {
		if cfg.Devices[i].ID == id {
			dev = &cfg.Devices[i]
		}
	}
	if dev == nil {
		return fmt.Errorf("device %q not in %s", id, *cfgPath)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	switch fault {
	case "esp-hang":
		return espHang(dev.ByIDPath)
	case "esp-crashloop":
		return espCrashloop(ctx, cfg, id, *crashloop)
	case "usb-drop":
		return inject.USBDrop(dev.ByIDPath)
	case "pi-crash":
		return piCrash(ctx, cfg, dev)
	default:
		return fmt.Errorf("unknown fault %q", fault)
	}
}

// espHang sends HANG and waits for HANGING (the firmware then spins forever, RGB LED red).
func espHang(path string) error {
	p, err := serial.Open(path, &serial.Mode{BaudRate: 115200,
		InitialStatusBits: &serial.ModemOutputBits{}}) // DTR/RTS de-asserted: don't reset the board
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer p.Close()
	if _, err := p.Write([]byte("\nHANG\n")); err != nil {
		return err
	}
	if err := inject.WaitLine(p, 2*time.Second, "HANGING"); err != nil {
		return fmt.Errorf("no HANGING reply: %w", err)
	}
	fmt.Println("esp-hang: device acknowledged HANGING and is now frozen")
	return nil
}

// espCrashloop flashes the crashloop image with the real esp32 driver.
func espCrashloop(ctx context.Context, cfg agent.Config, id, image string) error {
	img, err := os.ReadFile(image)
	if err != nil {
		return fmt.Errorf("%w (run `make firmware`)", err)
	}
	cfg.StateFile = filepath.Join(os.TempDir(), "fleet-inject-fencing.json") // never touch the agent's
	a, err := agent.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		return err
	}
	if err := a.Driver(id).Flash(ctx, id, img); err != nil {
		return err
	}
	fmt.Println("esp-crashloop: crashloop firmware flashed")
	return nil
}

// piCrash panics the Pi's kernel. The ssh connection dies with the kernel, so its exit status is
// ignored; success is "SSH stops answering".
func piCrash(ctx context.Context, cfg agent.Config, dev *agent.DeviceConfig) error {
	ssh := cfg.Tools.SSH
	if ssh == "" {
		ssh = "ssh"
	}
	out, err := exec.CommandContext(ctx, ssh, "-o", "BatchMode=yes", "-o", "ConnectTimeout=5",
		dev.SSHHost, "sudo -n /usr/local/sbin/fleet-crash").CombinedOutput()
	if err != nil && len(out) > 0 {
		return fmt.Errorf("fleet-crash: %s (install it: sh deploy/pi/install.sh %s)", out, dev.SSHHost)
	}
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if exec.CommandContext(ctx, ssh, "-o", "BatchMode=yes", "-o", "ConnectTimeout=3", dev.SSHHost, "true").Run() != nil {
			fmt.Println("pi-crash: kernel panicked, SSH is gone")
			return nil
		}
	}
	return errors.New("pi-crash: SSH still answers 30 s later")
}
