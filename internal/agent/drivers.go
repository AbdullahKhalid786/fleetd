package agent

import (
	"github.com/AbdullahKhalid786/fleetd/internal/driver"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/esp32"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/fake"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/hub"
)

// driverFactory builds one driver instance for all devices that use it.
type driverFactory func(cfg Config, devices []DeviceConfig) (driver.Driver, error)

// driverFactories maps a config "driver" name to its constructor.
var driverFactories = map[string]driverFactory{
	"fake":  newFake,
	"esp32": newESP32,
}

func newFake(_ Config, devices []DeviceConfig) (driver.Driver, error) {
	infos := make([]driver.DeviceInfo, len(devices))
	for i, d := range devices {
		infos[i] = driver.DeviceInfo{ID: d.ID, Model: d.Model, Labels: d.Labels}
	}
	return fake.New(infos...), nil
}

func newESP32(cfg Config, devices []DeviceConfig) (driver.Driver, error) {
	ec := esp32.Config{
		Golden:  cfg.GoldenImages,
		Esptool: cfg.Tools.Esptool,
		Hub:     hub.Hub{Uhubctl: cfg.Tools.Uhubctl},
	}
	for _, d := range devices {
		ec.Devices = append(ec.Devices, esp32.Device{
			ID: d.ID, Model: d.Model, Labels: d.Labels,
			ByIDPath: d.ByIDPath, HubLocation: d.HubLocation, HubPort: d.HubPort,
		})
	}
	return esp32.New(ec)
}
