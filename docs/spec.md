# Fleetd: Spec (v2)

Fleetd is a self-hosted device cloud written in Go. It pools a small fleet of USB-attached devices,
leases them to developers and CI jobs over gRPC, gives remote access (flash and serial console),
recovers broken devices automatically, and reports everything through metrics and traces.

This file is the source of truth for design and scope. If something here conflicts with code or
older notes, this file wins.

---

## 1. Goals: what must be true when the project is done

These map one-to-one to claims on my CV. Every item must be literally true and demonstrable.

1. Lease, flash and remotely access **4 physical devices across 2 hardware types**
   (3x ESP32-S3, 1x Raspberry Pi Zero W) for developers (`fleetctl`) and **GitHub Actions CI**.
2. **PostgreSQL-backed leasing with fencing tokens**; **zero double allocations over 10,000 concurrent
   operations**, including tests with **control-plane crashes** and **network partitions**.
3. **Automated fault recovery: reboot -> USB power-cycle -> reflash**, resolving injected failures
   without manual intervention.
4. **Prometheus metrics and OpenTelemetry traces**; control plane **deployed on k3s**.

Tech claimed: Go, gRPC, PostgreSQL, k3s, Prometheus, OpenTelemetry.

## 2. Scope cuts (do NOT build these)

Envoy, grpc-gateway / HTTP JSON API, WireGuard, TCP port-forwarding, Ansible, Android devices,
smart plugs, lease preemption, web UI, multi-site federation, authentication beyond a static
bearer token. Ask before adding any library or component not listed in this spec.

## 3. Hardware and topology

| Machine | Runs |
| --- | --- |
| Main PC (Windows + WSL2, mirrored networking) | `fleetd`, PostgreSQL, Prometheus, Grafana, Jaeger, all on k3s; GitHub Actions self-hosted runner; `fleetctl` |
| Spare Linux laptop ("agent host") | `fleet-agent` (native, not in Kubernetes, needs USB access) |

Devices, all on the agent host via one hub:

| Device | Qty | Plugged into MEGA4 via | Notes |
| --- | --- | --- | --- |
| ESP32-S3 DevKitC-1 N16R8 | 3 | **COM/UART** USB-C port | Serial via on-board USB-UART bridge; DTR/RTS wired to BOOT/EN |
| Raspberry Pi Zero W (not 2 W) | 1 | its **USB** (data) micro-USB port, not PWR | Powered from the hub so power-cycling works; USB gadget serial; 32-bit Raspberry Pi OS Lite (Trixie) |

Hub: **UUGear MEGA4** (per-port power switching), controlled with **uhubctl**, powered by its own
5V USB-C supply, connected to the agent host with a USB 3.0 extension cable. It appears as two
logical hubs (USB2 + USB3); uhubctl handles both.
MEGA4 uhubctl **hub location is `3-4`**; devices use **ports 1-4** (which device is on which port:
`docs/hardware.md`, the source of truth for physical wiring and measured timings).

Device identity: always use stable paths under `/dev/serial/by-id/` (contain the board's USB serial
number), never `/dev/ttyACM*`, which can change after a power-cycle. The agent config maps each
device ID to its by-id path and its MEGA4 hub location + port number.
The Pi's serial console is a USB gadget with fixed identity strings, so its by-id path is stable:
`/dev/serial/by-id/usb-fleetd_pi-01_pi01-if00`.

## 4. Architecture

```
fleetctl / CI job --gRPC--> fleetd (API, scheduler, reaper, reconciler, recovery, relay, telemetry)
                               |  SQL                      ^ one bidi gRPC stream per agent,
                           PostgreSQL                      | opened BY the agent (dial-out)
                                                   fleet-agent (drivers, probes, fencing check)
                                                           | USB
                                                     MEGA4 hub -> 3x ESP32-S3, 1x Pi Zero W
```

Binaries: `cmd/fleetd`, `cmd/fleet-agent`, `cmd/fleetctl`.

Principles:
- **PostgreSQL is the only source of truth** for devices and leases. fleetd holds no state that
  would be lost on crash.
- Agents **dial out** to fleetd (work behind NAT, no inbound ports). One long-lived bidirectional
  stream carries hello, heartbeats, commands, results and console bytes.
- The agent holds almost no state: only the **highest fencing token seen per device**.
- Reconciliation is **level-triggered**: it compares current DB state with current agent reports
  on every pass, so missed events and restarts self-correct.

## 5. Data model

Device states: `AVAILABLE`, `LEASED`, `RECOVERING`, `QUARANTINED`, `OFFLINE`.

Allowed transitions (anything else is an error):

| From | To | When |
| --- | --- | --- |
| Available | Leased | Reserve succeeds |
| Available | Recovering | Probe fails while idle |
| Available | Offline | Agent disconnected / device missing |
| Leased | Recovering | Release or lease expiry (cleanup before reuse) |
| Leased | Offline | Agent disconnected |
| Recovering | Available | Recovery succeeded |
| Recovering | Quarantined | All recovery steps failed |
| Recovering | Offline | Agent disconnected |
| Quarantined | Recovering | Admin action |
| Offline | Recovering | Device reappears (always cleaned before reuse) |

Tables (PostgreSQL, migrations in `internal/store/migrations`):

- `devices(id PK, model, host_id, labels jsonb, state, fencing_token bigint, consecutive_failures int,
  last_used_at, last_heartbeat)`
- `leases(id uuid PK, device_id, owner, fencing_token bigint, created_at, expires_at, released_at)`
- At most one active lease per device (enforce in the transaction; add a partial unique index on
  `leases(device_id) WHERE released_at IS NULL`).

## 6. Leasing and fencing

**Reserve(model, labels, ttl, owner)**, one transaction:
1. `SELECT id FROM devices WHERE state='AVAILABLE' AND <matches> ORDER BY last_used_at
   FOR UPDATE SKIP LOCKED LIMIT 1`
2. Set state LEASED, `fencing_token = fencing_token + 1`, return the new token.
3. Insert the lease row.

- If nothing matches: wait until the request deadline, woken by Postgres `LISTEN/NOTIFY` when a
  device becomes AVAILABLE, then retry. Return `RESOURCE_EXHAUSTED` on deadline.
- TTL default 30 min, max 4 h. **Renew** extends `expires_at`; requires a matching fencing token.
- **Release**: marks the lease released, device -> RECOVERING (cleanup), `mark_dirty` forces reflash.
- **Reaper** goroutine: every 5 s, expires leases past `expires_at` + 30 s grace -> RECOVERING.
- **Fencing**: every device command (flash, console, reboot, power-cycle) carries the lease's
  fencing token. The **agent** keeps the highest token seen per device and **rejects any command
  with a lower token**. This prevents a stale holder (paused, partitioned) from acting on a device
  that has since been re-leased. fleetd also rejects RPCs whose token doesn't match the active lease.
- Errors use gRPC codes: `RESOURCE_EXHAUSTED` (nothing free), `FAILED_PRECONDITION` (stale/mismatched
  token), `NOT_FOUND` (unknown lease or device).

**Implementation notes (Phases 1–3):**
- The device fencing token is incremented when a device **enters** LEASED and again when it
  **leaves** LEASED (release, expiry, offline). The old holder's token is therefore stale for every
  later command, including recovery. Each lease cycle moves the token by exactly 2.
- Any transition out of LEASED ends the active lease. In particular **LEASED -> OFFLINE revokes the
  lease**, so "a device has an active lease iff it is LEASED" always holds.
- Renew is accepted while the lease is still active, including in the grace period after
  `expires_at` and before the reaper ends it.
- Reserve also requires `owner`; bad TTL or missing owner -> `INVALID_ARGUMENT`.
- Reserve waits via LISTEN/NOTIFY plus a fallback re-check every 2 s. On deadline it returns
  `RESOURCE_EXHAUSTED`.
- All lease times use Postgres `clock_timestamp()`.
- Lock order in every transaction touching both tables: device row, then lease row.
- Extra columns and indexes: `devices.needs_reflash` (set by `mark_dirty`, cleared on AVAILABLE) and a
  unique index on `leases(device_id, fencing_token)`.

## 7. Agent

- Config file (YAML): host_id, fleetd address, devices list (id, model, driver, by-id path,
  hub location, hub port, labels).
- On start: discover devices, connect `AgentService.Connect`, send `Hello` with inventory.
- Every 10 s: probe each device, send `Heartbeat` with per-device health.
- Executes `Command`s (reboot, power_cycle, flash, console open/data/close) after the fencing check;
  replies with `CommandResult`.
- Reconnects with exponential backoff; re-sends `Hello` after every reconnect.

**Implementation notes (Phase 3):**
- **Config:** YAML with unknown keys rejected. `state_file` is required. Optional tuning keys:
  `heartbeat_interval` (10s), `probe_timeout` (5s), `command_timeout` (10m), `reconnect_min` (500ms),
  `reconnect_max` (30s). Non-fake drivers must use `/dev/serial/by-id/` paths.
- **Fencing state:** the highest token per device is persisted atomically (temp file + fsync + rename)
  *before* a higher-token command runs. If saving fails, the command is refused. A corrupt file stops
  the agent from starting.
- **Command execution:** the device lock is taken first, then the token is checked. Commands run on the
  agent's lifetime context, not the stream's, so a reconnect does not abort a recovery; the result is
  sent on whichever stream is current. A command interrupted by agent shutdown sends no result.
- **Heartbeats:** probes skip a device that is busy with a command.
- **Reconnect:** exponential backoff with ±20% jitter.

## 8. Drivers

Interface (`internal/driver`): `Name`, `Discover`, `Probe`, `Reboot`, `PowerCycle`, `Flash(image []byte)`,
`Console -> io.ReadWriteCloser`. Every method except Name takes `context.Context` first.
Implementations live in sub-packages: `internal/driver/fake`, `internal/driver/esp32`, `internal/driver/pi`.

Flash image semantics: an **empty (nil) image means "flash the golden image stored locally on the
agent host for this device's type"**; recovery uses this. A non-empty image is user firmware and is
expected to be small (ESP32, a few MB). Large OS images (Pi) never travel over gRPC: they are
pre-staged on the agent host.

**fake**: in-memory, `Break(id, n)` makes the next n probes fail; records calls; used by all unit
tests and the property test. Must be made concurrency-safe (mutex) by Phase 2.

**esp32** (ESP32-S3 running the golden firmware in `firmware/golden`):
- Golden firmware (Arduino, built with arduino-cli, fqbn `esp32:esp32:esp32s3`): 115200 baud;
  prints `READY` on boot; `PING` -> `PONG`; `HANG` -> prints `HANGING` then freezes (fault injection).
- The firmware is **line-oriented**: it buffers input and acts only on a complete line ending in
  `\n`. Partial input or noise does nothing, so the driver always sends `PING\n` / `HANG\n`.
- It drives the on-board RGB LED as a visible status: **green** = ready, **blue blink** on each
  `PING`, **red** on `HANG`.
- Probe: send `PING`, expect `PONG` within 2 s.
- Reboot: hardware reset via serial lines: DTR=false, RTS=true (EN low) ~100 ms, then RTS=false;
  wait for `READY`.
- PowerCycle: `uhubctl -l <hub-location> -p <port> -a cycle`, then wait for the by-id path to
  reappear (USB re-enumeration) before probing.
- Flash: `esptool --chip esp32s3 -p <port> write-flash 0x0 <merged.bin>`.
- Console: the serial port itself as an io.ReadWriteCloser.

**pi** (Raspberry Pi Zero W, single-core ARMv6, 32-bit Raspberry Pi OS Lite (Trixie), headless):
- Boot is slow on the Zero W. Every Pi timeout (probe, reboot-to-SSH, power-cycle-to-SSH, reflash)
  is set from the **measured timings in `docs/hardware.md`**, with headroom, not guessed.
- Probe: an SSH command (`true`) succeeds within the probe timeout. **Not ping**: the network stack
  answering ICMP does not mean the OS is usable.
- Reboot: `ssh ... sudo reboot` (passwordless sudo), then wait for SSH to come back.
- Poweroff (clean shutdown before a power-cycle, where useful): `ssh ... sudo poweroff`.
- PowerCycle: uhubctl on its MEGA4 port (hub location `3-4`), then wait for SSH.
- Privileges: the agent's SSH user has passwordless sudo only for `reboot`, `poweroff` and the
  root-owned `/usr/local/sbin/fleet-*` scripts (allowed by sudoers). All privileged reflash steps live
  in those scripts; the agent never runs arbitrary commands as root.
- Flash: **A/B root partitions** (rpiboot/usbboot is not used). Over SSH, a `fleet-*` script writes
  the pre-staged golden rootfs to the inactive root partition, switches `root=` in `cmdline.txt`, and
  reboots. Reflash needs SSH, so a Pi that **never becomes reachable after a power-cycle** cannot be
  reflashed and goes to **QUARANTINED**.
- Console: USB serial gadget at `/dev/serial/by-id/usb-fleetd_pi-01_pi01-if00` (SSH session as
  fallback).

**Implementation notes (Phases 4–6, real hardware):**
- **esp32:** port opened per operation with DTR/RTS de-asserted (opening does not reset the board);
  probe sends `\nPING\n`; lines are compared after dropping non-printable bytes (a reset glitch puts
  `\x80` before `READY`); a missing by-id path is "not responding", not "unknown device", so
  power-cycle can fix a USB drop; PowerCycle waits for the stale by-id link to vanish (uhubctl's libusb
  fallback) and then for PONG, not READY. Golden image per model: agent config `golden_images`.
- **Leased devices are never PINGed.** fleetd sends `LeaseState` (all leased device IDs of the host)
  after Hello and every heartbeat; the agent only checks presence (by-id path) of leased devices.
- **Dirty tracking:** a user image flashed through the agent marks the device dirty; the next Recover
  flashes golden first and reports step `reflash`.
- **pi:** probe = `ssh pi-01 true` (system ssh, BatchMode); reboot = `sudo -n reboot` then wait for
  SSH down/up; power-cycle = clean `sudo poweroff` if reachable, wait for the gadget console to vanish,
  uhubctl cycle, wait for SSH. Measured: SSH back ~190 s after reboot, ~170 s after power-on; most of it
  is Wi-Fi + mDNS on the phone hotspot (the kernel is up in 35–56 s).
- **Pi reflash is NOT built** (Phase 6.2 was skipped by decision). `Flash` returns NOT_SUPPORTED, the
  ladder skips it, so a Pi still unhealthy after power-cycle goes to QUARANTINED (the "early stop").
  The card has a single root partition (no A/B layout yet); USB boot via rpiboot was not tested.
- **Fault injection:** `cmd/fleet-inject` (esp-hang, esp-crashloop, usb-drop, pi-crash). usb-drop needs
  no sudo: the udev rule gives the dialout group write access to `authorized` of MEGA4 devices.

## 9. Recovery

`internal/recovery.Recover(ctx, driver, id, golden) (step string, err error)`:
probe -> if healthy return. Else for each step in [reboot, powercycle, reflash]: run it (skip on
error), probe; return the first step after which the probe passes. If all fail, return an error
wrapping `ErrQuarantine`. Each step has its own timeout via ctx.
Phase 4/5: add a per-step timeout column; a hung step must not consume the whole deadline.
Per-step timeouts are per driver: the Pi's come from the measured boot timings in `docs/hardware.md`
(the Zero W boots much slower than an ESP32 resets). Pi special case: if the Pi is still unreachable
over SSH after the power-cycle step, reflash is impossible (it runs over SSH), so the ladder ends and
the device goes to QUARANTINED.
fleetd's recovery passes `golden = nil` to mean "use the agent's local golden image" (see section 8);
the golden image is never sent from fleetd.

Triggered by: failed probe while AVAILABLE, lease release, lease expiry, device reappearing.
ConsecutiveFailures is kept for metrics and alerting, not for state decisions.
Every step is a trace span and increments `fleetd_recovery_total{step,result}`.

**Implementation notes (Phase 3):**
- Recovery **runs on the agent** (`Command.Recover{reflash}`), next to the device, so a network blip
  can't interrupt it halfway. fleetd's `Recoverer` decides when and applies the outcome:
  - It scans RECOVERING devices every 1 s.
  - It sends Recover with the device's current token, and `reflash = needs_reflash`.
  - Results: OK -> AVAILABLE, FAILED -> QUARANTINED, UNKNOWN_DEVICE -> OFFLINE.
  - Errors and timeouts leave the device RECOVERING, to be retried on the next scan.
- All triggers funnel into the RECOVERING state:
  - an unhealthy heartbeat on an AVAILABLE device (LEASED devices are left alone);
  - Release or expiry;
  - a new device in a Hello;
  - an OFFLINE device being reported again.

**Implementation notes (Phases 4–5):**
- Per-step timeouts are implemented: a driver may provide `StepTimeouts()` (probe, reboot, power-cycle,
  flash) and `Recover` runs every probe and step under its own `context.WithTimeout`. A step that returns
  NOT_SUPPORTED is skipped. ESP32: 5 s / 5 s / 20 s / 90 s. Pi: 15 s / 390 s / 393 s / –.
- Worst-case Pi ladder ~14 min (probe 15 s + reboot 390 s + probe + power-cycle 393 s + probe), so the hardware agent uses `command_timeout: 20m` and fleetd
  `--recovery-timeout 21m` (fleetd's must stay larger than the agent's).

## 10. Reconciler

Every 15 s compare DB vs latest agent reports:
- LEASED but lease expired -> RECOVERING
- AVAILABLE/LEASED but not reported by its agent -> OFFLINE
- reported but unknown to DB -> register as RECOVERING
- agent silent > 60 s -> all its devices OFFLINE
- OFFLINE device reported again -> RECOVERING

**Implementation notes (Phase 3):**
- **"Silent":** measured from the last message of any kind. A host not heard from since fleetd started
  is measured from the start time.
- **Disconnects:** a disconnect shorter than the silence window changes nothing.
- **"Not reported":** applies only while the agent is connected.
- **QUARANTINED:** never changed by the reconciler.
- **Expired leases:** handled by reusing the reaper's `ExpireLeases`.
- **Concurrency:** every move is guarded on the observed state.

## 11. API

Protos in `api/fleetd/v1` (package `fleetd.v1`), generated with buf into `gen/fleetd/v1`.
buf STANDARD lint: every RPC has its own `XxxRequest`/`XxxResponse`; enums have `_UNSPECIFIED = 0`.

`FleetService`:
| RPC | Kind |
| --- | --- |
| ListDevices | unary |
| Reserve / Renew / Release | unary |
| Flash | server streaming (progress) |
| Console | bidirectional streaming (first message carries lease_id + fencing_token) |

`AgentService.Connect`: bidirectional stream opened by the agent (`ConnectRequest` = agent -> fleetd,
`ConnectResponse` = fleetd -> agent, as STANDARD lint requires).
Agent -> fleetd (oneof): Hello, Heartbeat, CommandResult, ConsoleOutput {device_id, data}.
fleetd -> agent (oneof): Command {command_id, device_id, fencing_token, oneof action: Reboot,
PowerCycle, Flash {image}, ConsoleOpen, ConsoleData {data}, ConsoleClose}.
FleetService.Console's first message is `ConsoleStart {lease_id, fencing_token}` (named so it does
not clash with the agent's `ConsoleOpen` in the same proto package).

Images: `Flash.image` (agent command) empty = agent flashes its local golden image; non-empty = small
user firmware sent in one message (must fit gRPC's 4 MB default). `FlashRequest.image` (FleetService)
is user firmware only; fleetd rejects an empty one with `INVALID_ARGUMENT`. Users restore the golden
image with `Release(mark_dirty = true)`. Large OS images are pre-staged on the agent host, never sent over gRPC.

fleetd relays Flash and Console between the client stream and the agent stream.

**Implementation notes (Phase 3):**
- **Recover action:** `Command` gained a `Recover {bool reflash}` action (field 10).
- **CommandResult:** `success` was replaced by `CommandStatus status` (OK, FAILED, STALE_TOKEN,
  UNKNOWN_DEVICE, NOT_SUPPORTED), and `recovery_step` was added. Its value is "none" if the device was
  already healthy.
- **Hello:** the first message on Connect must be a Hello with `host_id`. A new stream from the same
  host replaces the old one.
- **Not implemented yet (Phase 7):** FleetService Flash and Console return `UNIMPLEMENTED`; console
  actions return NOT_SUPPORTED.

## 12. CLI (`fleetctl`, cobra)

`ls`, `reserve --model --ttl`, `renew`, `release [--dirty]`, `flash <lease> <file>`, `console <lease>`
(raw terminal mode), `admin unquarantine <device>`. Lease ID + token can be read from env vars so CI
scripts can chain commands.

## 13. CI integration

GitHub Actions **self-hosted runner** on the main PC. Workflow `.github/workflows/hardware-test.yml`:
build firmware -> `fleetctl reserve --model esp32-s3` -> `fleetctl flash` -> run a serial test
(expect `PONG`) -> `fleetctl release` in an `if: always()` step. A normal hosted workflow runs
`make lint` and `make test` on every push.

## 14. Observability

- Metrics (Prometheus client_golang): `fleetd_devices{state,model}`, `fleetd_lease_wait_seconds`
  (histogram), `fleetd_lease_duration_seconds`, `fleetd_recovery_total{step,result}`,
  `fleetd_agent_connected`, gRPC request metrics.
- Traces (OpenTelemetry -> Jaeger): one trace per lease covering reserve, flash, console, release,
  recovery; context propagated over gRPC to the agent.
- Logs: `log/slog` JSON with lease_id, device_id, trace_id.
- A Grafana dashboard JSON committed in `deploy/grafana/`.

## 15. Deployment

k3s in WSL: manifests in `deploy/k8s/` for fleetd, PostgreSQL, Prometheus, Grafana, Jaeger.
fleetd's gRPC port reachable from the agent laptop over the LAN (WSL mirrored networking +
firewall rule). Agent runs as a systemd service on the laptop.

## 16. Testing and failure injection

- Unit tests: table-driven, `go test -race ./...`.
- **Property test** (`internal/scheduler`): 10,000 random reserve/renew/release/expire operations from
  50 goroutines over 20 fake devices against real Postgres (testcontainers or a local instance),
  including simulated control-plane restarts mid-run. Invariants: never two active leases on one
  device; no stale fencing token ever accepted.
- E2E (`test/e2e`): fleetd + Postgres + agent with fake driver.
- Hardware failure campaign:

| Fault | Injection | Expected |
| --- | --- | --- |
| Firmware hang | send `HANG` | reboot fixes it |
| Crash-looping firmware | flash a bad image | reboot + power-cycle fail, reflash fixes it |
| USB drop mid-lease | uhubctl off on a leased port | lease survives or is revoked cleanly; device recovered |
| Control-plane crash | `kill -9 fleetd` with 5 active leases | all 5 valid after restart |
| Network partition | iptables drop between laptops 30 s | devices OFFLINE, no double allocation, stale command rejected by fencing |

Each notable finding gets a short postmortem in `docs/postmortems/`.

**Implementation notes (Phases 1–3):**
- **Property test** (`make property`, about 40 s):
  - TTLs of 100–400 ms; the reaper runs every 20 ms.
  - Recovery is simulated by a loop that moves RECOVERING devices back to AVAILABLE.
  - Four crash-style restarts: contexts cancelled, pools closed.
  - Invariants checked continuously and at the end (see `docs/build-log.md`).
  - Skipped under `go test -short`.
- **E2E** runs fleetd and an agent in-process over real gRPC. `fleetd --dev-seed` runs an in-process
  fake agent with 3 devices.

## 17. Repo layout

```
api/fleetd/v1/          protos
gen/fleetd/v1/          generated code (committed, never edited)
cmd/fleetd|fleet-agent|fleetctl/
internal/fleet/         Device, State, transitions
internal/driver/        Driver interface; fake/, esp32/, pi/
internal/recovery/      recovery ladder
internal/store/         Postgres access (pgx), migrations
internal/scheduler/     reserve/renew/release, reaper, LISTEN/NOTIFY waiters
internal/reconcile/     reconciler
internal/agent/         agent runtime: stream client, prober, fencing
internal/server/        gRPC service implementations, relay
internal/telemetry/     metrics, tracing, logging setup
firmware/golden/        ESP32 golden firmware
deploy/k8s/, deploy/grafana/
docs/spec.md, docs/design.md (my own words), docs/postmortems/
test/e2e/
```

## 18. Phases

| # | Deliverable | Needs hardware |
| --- | --- | --- |
| 0 | Layout, fleet types, Driver interface, fake driver, recovery ladder + tests, protos, Makefile | no |
| 1 | Postgres store + migrations, Reserve/Renew/Release, fencing, reaper, LISTEN/NOTIFY, FleetService unary RPCs | no |
| 2 | Concurrency-safe fake driver; 10,000-op property test incl. restarts | no |
| 3 | Agent + Connect stream, heartbeats, command execution with fencing check, reconciler; e2e with fake | no |
| 4 | Golden firmware + esp32 driver (probe, RTS reboot, flash, console) | ESP32s |
| 5 | uhubctl power-cycle; full recovery ladder on real devices | MEGA4 |
| 6 | pi driver (SSH probe/reboot, A/B reflash via sudoers-allowed `fleet-*` scripts) | Pi Zero W |
| 7 | fleetctl incl. flash/console streaming; CI hardware workflow | all |
| 8 | Metrics, traces, logs, Grafana; k3s deployment | all |
| 9 | Failure campaign, postmortems, README with measured numbers, demo recording | all |

## 19. Acceptance criteria (measured, recorded in README)

- [ ] 10,000-op property test: zero double allocations, zero stale tokens accepted, incl. restarts
- [ ] p95 Reserve latency with a free device (number in README)
- [ ] Injected hang, crash-loop and USB drop each recovered without manual steps (log/table)
- [ ] `kill -9` fleetd with 5 active leases: all valid after restart
- [ ] 30 s partition: no device handed out twice; stale command rejected
- [ ] Green GitHub Actions run that flashes and tests a real ESP32 via Fleetd
- [ ] Grafana dashboard screenshot; Jaeger trace screenshot of one full lease
- [ ] At least 3 postmortems
