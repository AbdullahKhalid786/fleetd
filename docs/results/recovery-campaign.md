# Recovery campaign (Phase 5.2)

Real hardware, 2026-12-02. Each run: inject the fault with `fleet-inject`, check the device probes
unhealthy, run `recovery.Recover` with the real driver and per-step timeouts, assert the fixing step.
Test: `go test -tags hardware -run TestHWRecoveryCampaign -v ./internal/recovery`.
One run per scenario (the user cut the plan from 3 runs to 1 to save time).

| Fault | Device | Expected step | Fixing step | Time to recover | Result |
|---|---|---|---|---|---|
| esp-hang (`HANG`, firmware frozen) | esp-01 | reboot | reboot | 2.3 s | pass |
| usb-drop (sysfs `authorized=0`) | esp-02 | powercycle | powercycle | 2.9 s | pass |
| esp-crashloop (crashloop firmware) | esp-03 | reflash | reflash | 38 s | pass |
| pi-crash (kernel panic via sysrq) | pi-01 | powercycle | — | — | **not run**: `/usr/local/sbin/fleet-crash` must be installed on the Pi first (`sh deploy/pi/install.sh pi-01`, needs the Pi sudo password) |
| pi-corrupt | pi-01 | reflash | — | — | **not built**: Pi reflash (6.2) skipped by decision |

Full-stack demo (fleetd + Postgres + agent with real drivers), same day:

| Event | Outcome |
|---|---|
| Agent connects with 4 real devices | all 4 RECOVERING -> probed healthy (`step none`) -> AVAILABLE |
| Reserve esp32-s3, flash custom (crashloop) firmware, `Release(mark_dirty)` | recovery `step reflash`, AVAILABLE ~30 s after release |
| `HANG` on AVAILABLE esp-02 | heartbeat probe fails -> RECOVERING -> `step reboot` -> AVAILABLE, 17 s after injection (most of it waiting for the next 10 s heartbeat) |
