package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ErrInvalidConfig wraps every configuration problem.
var ErrInvalidConfig = errors.New("invalid agent config")

// ByIDPrefix is where stable device paths live. Paths like /dev/ttyACM0
// can change after a power-cycle, so real drivers must use these.
const ByIDPrefix = "/dev/serial/by-id/"

// Config is the agent's YAML configuration file.
type Config struct {
	HostID        string `yaml:"host_id"`
	FleetdAddress string `yaml:"fleetd_address"` // host:port of fleetd's gRPC server
	// StateFile stores the highest fencing token seen per device, so an
	// agent restart doesn't forget them.
	StateFile string         `yaml:"state_file"`
	Devices   []DeviceConfig `yaml:"devices"`

	// GoldenImages maps a device model to its golden image on this host: what Flash with an empty
	// image (recovery's reflash) writes. ESP32: a merged .bin. Pi: see docs/spec.md section 8.
	GoldenImages map[string]string `yaml:"golden_images"`
	// Tools optionally overrides where external tools live ("" = look them up in PATH). Useful
	// under systemd, whose PATH doesn't include ~/.local/bin.
	Tools Tools `yaml:"tools"`

	// Optional tuning; zero means the default.
	HeartbeatInterval time.Duration `yaml:"heartbeat_interval"` // default 10s
	ProbeTimeout      time.Duration `yaml:"probe_timeout"`      // default 5s
	CommandTimeout    time.Duration `yaml:"command_timeout"`    // default 10m
	ReconnectMin      time.Duration `yaml:"reconnect_min"`      // default 500ms
	ReconnectMax      time.Duration `yaml:"reconnect_max"`      // default 30s
}

// Tools are the external programs real drivers run.
type Tools struct {
	Esptool string `yaml:"esptool"`
	Uhubctl string `yaml:"uhubctl"`
	SSH     string `yaml:"ssh"`
	Rpiboot string `yaml:"rpiboot"`
}

// DeviceConfig describes one attached device.
type DeviceConfig struct {
	ID          string            `yaml:"id"`
	Model       string            `yaml:"model"`
	Driver      string            `yaml:"driver"`       // "fake", "esp32" or "pi"
	ByIDPath    string            `yaml:"by_id_path"`   // /dev/serial/by-id/...; optional for fake
	HubLocation string            `yaml:"hub_location"` // uhubctl -l value, e.g. "1-1"
	HubPort     int               `yaml:"hub_port"`     // uhubctl -p value
	SSHHost     string            `yaml:"ssh_host"`     // pi only: ssh destination (e.g. a ~/.ssh/config alias)
	Labels      map[string]string `yaml:"labels"`
}

// LoadConfig reads and validates a YAML config file.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read agent config: %w", err)
	}
	return ParseConfig(data)
}

// ParseConfig parses and validates YAML config. Unknown keys are errors,
// so a typo like "heartbeat_intreval" isn't silently ignored.
func ParseConfig(data []byte) (Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	cfg = cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) withDefaults() Config {
	if c.HeartbeatInterval == 0 {
		c.HeartbeatInterval = 10 * time.Second
	}
	if c.ProbeTimeout == 0 {
		c.ProbeTimeout = 5 * time.Second
	}
	if c.CommandTimeout == 0 {
		c.CommandTimeout = 10 * time.Minute
	}
	if c.ReconnectMin == 0 {
		c.ReconnectMin = 500 * time.Millisecond
	}
	if c.ReconnectMax == 0 {
		c.ReconnectMax = 30 * time.Second
	}
	return c
}

func (c Config) validate() error {
	var problems []string
	if c.HostID == "" {
		problems = append(problems, "host_id is required")
	}
	if c.FleetdAddress == "" {
		problems = append(problems, "fleetd_address is required")
	}
	if c.StateFile == "" {
		problems = append(problems, "state_file is required")
	}
	if len(c.Devices) == 0 {
		problems = append(problems, "at least one device is required")
	}
	seen := map[string]bool{}
	for i, d := range c.Devices {
		where := fmt.Sprintf("devices[%d]", i)
		switch {
		case d.ID == "":
			problems = append(problems, where+": id is required")
		case seen[d.ID]:
			problems = append(problems, where+": duplicate id "+d.ID)
		}
		seen[d.ID] = true
		if d.Model == "" {
			problems = append(problems, where+": model is required")
		}
		if d.Driver != "fake" && !strings.HasPrefix(d.ByIDPath, ByIDPrefix) {
			problems = append(problems, fmt.Sprintf("%s: by_id_path must start with %s (got %q)", where, ByIDPrefix, d.ByIDPath))
		}
		if _, ok := driverFactories[d.Driver]; !ok {
			problems = append(problems, fmt.Sprintf("%s: unknown driver %q", where, d.Driver))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("%w: %s", ErrInvalidConfig, strings.Join(problems, "; "))
	}
	return nil
}
