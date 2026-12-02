# fleetd: how it works and where it stands (2026-12-02)

## What it is
A self-hosted "device cloud" in Go. It pools 4 USB devices (3x ESP32-S3, 1x Raspberry Pi Zero W) on one
agent laptop, leases them to developers and CI over gRPC, lets the holder flash and talk to them,
recovers broken devices automatically, and reports through Prometheus and OpenTelemetry.

## The pieces
```
fleetctl / CI ──gRPC──> fleetd ──SQL──> PostgreSQL (the only source of truth)
                          ^
                          │ one long-lived bidi gRPC stream, opened BY the agent
                          │
                     fleet-agent ──USB──> MEGA4 hub (per-port power) ──> 3x ESP32-S3, Pi Zero W
```
- **fleetd** (`cmd/fleetd`): API, scheduler, lease reaper, recoverer, reconciler, /metrics, traces.
- **fleet-agent** (`cmd/fleet-agent`): runs next to the hardware; drivers, health probes, fencing check.
- **fleetctl** (`cmd/fleetctl`): `ls`, `reserve`, `flash`, `probe-serial`, `release`.
- **fleet-inject** (`cmd/fleet-inject`): fault injection for testing recovery.

## Core ideas (what to be able to explain)
1. **Leasing in one Postgres transaction.** Reserve does `SELECT ... FOR UPDATE SKIP LOCKED LIMIT 1`, sets
   the device LEASED, bumps its fencing token, inserts the lease. A partial unique index makes a second
   active lease on one device impossible, even if the code had a bug.
2. **Waiting without polling.** If nothing is free, Reserve waits on Postgres `LISTEN/NOTIFY`. The NOTIFY
   is sent inside the transaction that frees a device, so it only fires if that transaction commits.
3. **Fencing tokens.** A number per device that only goes up: +1 when a lease starts, +1 when it ends.
   Every command carries it. The **agent** remembers the highest token per device, saves it to disk
   *before* acting, and rejects anything lower. A paused or partitioned old lease holder therefore can't
   touch a device that was re-leased.
4. **Device states:** AVAILABLE, LEASED, RECOVERING, QUARANTINED, OFFLINE. All changes go through one
   function (`store.TransitionDevice`) that checks the transition table.
5. **Level-triggered control loops.** The reconciler and recoverer compare *current* DB state with
   *current* agent reports every pass, so missed events and crashes fix themselves on the next pass.
6. **Recovery runs on the agent** (so a network blip can't interrupt it), but only fleetd changes
   states. Ladder: probe → reboot → USB power-cycle → reflash golden image; the first step after which
   the probe passes wins; if all fail → QUARANTINED. Each step has its own timeout.
7. **Leased devices are never probed with PING** (they may run user firmware). fleetd tells the agent
   which devices are leased (`LeaseState`, the full set after every heartbeat); for those the agent only
   checks the USB device is still present.

## Hardware drivers
- **ESP32** (`internal/driver/esp32`): serial at 115200 via `/dev/serial/by-id/...` (stable names).
  Golden firmware answers `PING`→`PONG`, `HANG` freezes it. Reboot = pulse the RTS line (resets the chip
  through the board's auto-reset circuit). Flash = `esptool write-flash 0x0 merged.bin`. Power-cycle =
  `uhubctl` on the MEGA4 port.
- **Pi** (`internal/driver/pi`): probe = `ssh pi-01 true`; reboot = `sudo reboot` and wait for SSH;
  power-cycle = clean `poweroff`, cut power, wait for SSH (~3 min on the hotspot); console = USB gadget
  serial. **No reflash**: an unhealthy Pi after power-cycle is quarantined.
- No root needed on the agent: a udev rule (`deploy/udev/52-uhubctl.rules`) gives the `dialout` group
  access to the hub and serial ports.

## Two flows end to end
- **CI job:** `fleetctl reserve --model esp32-s3` → `fleetctl flash fw.bin` (fleetd checks lease and
  token, marks the device dirty, relays a Flash command to the agent, the agent runs esptool) →
  `fleetctl probe-serial` (console relayed through fleetd: PING→PONG) → `fleetctl release --dirty`
  → device RECOVERING → agent reflashes golden → AVAILABLE.
- **Broken idle device:** heartbeat probe fails → fleetd moves it to RECOVERING → recoverer sends
  `Recover` with the current token → agent runs the ladder → result OK → AVAILABLE (or QUARANTINED).

## Observability
- **Metrics** (`:9090/metrics`): `fleetd_devices{state,model}`, `fleetd_lease_wait_seconds`,
  `fleetd_leases_total{result}`, `fleetd_recovery_total{step,result}`,
  `fleetd_recovery_duration_seconds{step}`, `fleetd_agent_connected`.
- **Traces** (OTLP → Jaeger): a span per RPC, plus `recover` and per-step spans. Commands to the agent
  carry the trace context, so the agent's work appears in the same trace as fleetd's.

## Status
| Area | Status |
|---|---|
| Leasing, fencing, reaper, LISTEN/NOTIFY, agent, reconciler | Done. Property test: 10,000 ops, 50 goroutines, 4 crash-restarts, 0 violations |
| ESP32 driver + recovery on real hardware | Done. hang→reboot 2.3 s, USB drop→power-cycle 2.9 s, crash-loop→reflash 38 s |
| Pi driver | Partial: probe, reboot, power-cycle, console work; no reflash; pi-crash test not run |
| Metrics, traces | Done, verified on hardware (`docs/results/`) |
| Flash RPC, console relay, fleetctl | Done, verified on hardware |
| CI | `ci.yml` green on GitHub; hardware workflow written but no green run (self-hosted runner not registered yet: needs `gh auth login`) |
| k3s | Manifests + Dockerfile only, **not deployed** |
| Not built | Auth, admin unquarantine, Pi reflash, one-trace-per-lease, Grafana dashboard, failure campaign for crash/partition, postmortems |

## Numbers worth remembering
ESP32 reset→READY 0.15 s, flash 27 s (4 MB image), power-cycle→healthy 2.6 s. Pi reboot→SSH ~3 min
(Wi-Fi/mDNS on a phone hotspot, kernel itself is up in under a minute). Agent command timeout 20 min,
fleetd's 21 min (fleetd's must be longer so the agent reports first).

## Where to read more
`docs/spec.md` (design), `docs/build-log.md` (every decision + study guide + interview questions),
`docs/hardware.md` (wiring, timings), `docs/results/` (evidence).
