# fleetd

A self-hosted device cloud in Go: it pools USB-attached devices (3x ESP32-S3, 1x Raspberry Pi Zero W),
leases them over gRPC with PostgreSQL-backed fencing, flashes and talks to them remotely, recovers
broken devices automatically (reboot -> USB power-cycle -> reflash), and exports Prometheus metrics and
OpenTelemetry traces.

- Design and scope: `docs/spec.md`
- Build decisions and study guide: `docs/build-log.md`
- Hardware and measured timings: `docs/hardware.md`
- Results: `docs/results/`

## Status (2026-12-02)

| Item | Status | Evidence |
|---|---|---|
| Phases 0–3: leasing, fencing, agent, reconciler | DONE, verified | property test (10,000 ops, 0 violations), `test/e2e` |
| Phases 4–5: ESP32 driver, uhubctl power-cycle, recovery ladder on hardware | DONE, verified | `docs/hardware.md`, `docs/results/recovery-campaign.md` (hang→reboot, usb-drop→powercycle, crashloop→reflash; 1 run each) |
| Phase 6: Pi driver (SSH probe/reboot, power-cycle, console) | PARTIAL | driver hardware tests pass; **no Pi reflash**, pi-crash scenario not run (script install needs the Pi sudo password) |
| Prometheus metrics (`/metrics`, :9090) | DONE, verified | `TestMetricsScrape` (e2e), real sample `docs/results/metrics-sample.txt` |
| Flash RPC, console relay, fleetctl (ls/reserve/flash/release/probe-serial) | DONE, verified on hardware | `TestFlashRPC`; reserve → 4 MiB flash (27 s) → probe-serial PONG → release on esp-02 |
| GitHub Actions: `ci.yml`, `hardware-test.yml` | PARTIAL | `ci.yml` **green** on GitHub (`docs/results/ci-run.md`); **no green hardware run yet**: the self-hosted runner is not registered (needs `gh auth login` on the agent host; `gh` and the runner are downloaded to `~/.local/bin` and `~/actions-runner`) |
| OpenTelemetry traces (Jaeger) | DONE, verified | `docs/results/trace-sample.md`: Flash and recover traces span fleetd and the agent (trace context carried in `Command.trace_context`) |
| k3s deployment | NOT DONE (manifests only) | `deploy/k8s/*.yaml` + `Dockerfile` written (the image builds and runs), **not deployed**: k3s is not installed (needs sudo) |

Known gaps: one trace per RPC rather than per lease; Console relay is minimal (one session per device,
output dropped if the client is slow); no auth; Pi reflash not built.
