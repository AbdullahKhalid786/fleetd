package agent

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const validConfig = `
host_id: laptop
fleetd_address: localhost:7070
state_file: /tmp/fencing.json
heartbeat_interval: 2s
devices:
  - id: esp-01
    model: esp32s3
    driver: fake
    labels: {rack: a}
`

func TestParseConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(validConfig))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HostID != "laptop" || cfg.HeartbeatInterval != 2*time.Second || cfg.ProbeTimeout != 5*time.Second {
		t.Errorf("cfg = %+v", cfg)
	}
	if d := cfg.Devices[0]; d.ID != "esp-01" || d.Labels["rack"] != "a" {
		t.Errorf("device = %+v", d)
	}
}

func TestParseConfigErrors(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantMsg string
	}{
		{"missing host", strings.Replace(validConfig, "host_id: laptop", "", 1), "host_id is required"},
		{"typo key", validConfig + "heartbeat_intreval: 1s\n", "heartbeat_intreval"},
		{"no devices", "host_id: h\nfleetd_address: a\nstate_file: s\n", "at least one device"},
		{"duplicate id", validConfig + "  - {id: esp-01, model: m, driver: fake}\n", "duplicate id esp-01"},
		{"unknown driver", validConfig + "  - {id: x, model: m, driver: nope, by_id_path: /dev/serial/by-id/x}\n", `unknown driver "nope"`},
		{"tty path not allowed", validConfig + "  - {id: x, model: m, driver: esp32, by_id_path: /dev/ttyACM0}\n", "by_id_path must start with /dev/serial/by-id/"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseConfig([]byte(tc.yaml))
			if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("err = %v, want ErrInvalidConfig containing %q", err, tc.wantMsg)
			}
		})
	}
}
