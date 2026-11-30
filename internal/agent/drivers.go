package agent

import (
	"github.com/AbdullahKhalid786/fleetd/internal/driver"
	"github.com/AbdullahKhalid786/fleetd/internal/driver/fake"
)

// driverFactory builds one driver instance for all devices that use it.
type driverFactory func(devices []DeviceConfig) (driver.Driver, error)

// driverFactories maps a config "driver" name to its constructor. Phases
// 4–6 add "esp32" and "pi" here.
var driverFactories = map[string]driverFactory{
	"fake": newFake,
}

func newFake(devices []DeviceConfig) (driver.Driver, error) {
	infos := make([]driver.DeviceInfo, len(devices))
	for i, d := range devices {
		infos[i] = driver.DeviceInfo{ID: d.ID, Model: d.Model, Labels: d.Labels}
	}
	return fake.New(infos...), nil
}
