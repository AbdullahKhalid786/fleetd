# Build log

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


Phases 1–3 were built autonomously. Each entry records decisions that are not obvious from the code,
trade-offs, and shortcuts. The STUDY GUIDE at the end is the place to start reading.

## Current state / handoff (2026-12-02, end of Phase 3)

Next: **Phases 4–6 (esp32 driver, uhubctl power-cycle, pi driver)** in a new Claude Code session on
the agent laptop. Read this section first.

### Done
- Phases 0–3 are complete on branch **`dev`**, all pushed. `make lint` and `make test` (with `-race`)
  pass, the property test reports 0 violations, and there are 6 e2e scenarios.
- What exists:
  - fleetd: Postgres leasing with fencing, LISTEN/NOTIFY waits, the reaper, FleetService
    List/Reserve/Renew/Release, the AgentService.Connect stream, the agent-side Recoverer and the
    reconciler;
  - fleet-agent: YAML config, persisted fencing, heartbeats and reconnect;
  - drivers: **only the fake driver**;
  - `cmd/fleetctl`: still a stub (Phase 7).
- All commits go to `dev` (one long-lived branch, not one per phase). Commit and push only when asked.

### Files that used to be local only
- **`CLAUDE.md`** (the working rules) and **`docs/spec.md`** (the design; its "Scope cuts" override
  everything) used to be gitignored. They are **tracked from 2026-12-02**, so a fresh clone has them.
  - The 2026-12-02 hardware edits to `docs/spec.md` are included:
    - Pi Zero W (32-bit Trixie);
    - MEGA4 hub location `3-4`;
    - the Pi gadget by-id path;
    - SSH probe;
    - sudoers-allowed `fleet-*` scripts;
    - A/B reflash with no rpiboot;
    - an unreachable Pi goes to QUARANTINED;
    - line-oriented ESP32 firmware and its RGB LED.
- **`docs/hardware.md`** (wiring, the device-to-MEGA4-port map, measured Pi boot timings): the spec
  refers to it for every Pi timeout and for the port map, but it **was not on the main PC**. Find it
  or recreate it before Phase 5/6. Never guess timings.
- `docs/phase0-walkthrough.md` (a Phase 0 study guide, excluded via `.git/info/exclude`) is optional.
- Claude Code's memory notes are per machine and don't carry over. Their content is summarised here.

### Working agreement (from CLAUDE.md and our conversations)
- The Phases 1–3 "autonomous, don't wait for OK" override **has ended**. For Phases 4–6, go back to
  the default:
  - work one step at a time;
  - explain the design (what, why, rejected alternatives) and **wait for an OK** before coding;
  - summarise after coding;
  - explain new Go features in C++/Python terms.
- **Go stays on 1.25** (the user's decision). Use `GOTOOLCHAIN=local` with `go get`/`go mod tidy`:
  a plain tidy once silently bumped `go.mod` to 1.26. Pinned versions: grpc v1.84.0, protobuf
  v1.36.12, pgx v5.13.0, testcontainers-go v0.44.0.
- `go.bug.st/serial` is approved but **not yet in go.mod**. Add it in Phase 4 with GOTOOLCHAIN=local,
  choosing a version whose `go` line is ≤ 1.25.
- Running external tools (`esptool`, `uhubctl`, `arduino-cli`, `ssh`) with `os/exec` is stdlib. Any
  new Go library still needs asking.

### Laptop setup checklist
- Go 1.25.x, gcc (needed by `-race`), and Docker (testcontainers; the DB, property and e2e tests fail
  at TestMain without it). The user must be in the `docker` group.
- buf, protoc-gen-go and protoc-gen-go-grpc in PATH, only if the protos change (`make proto`).
- Hardware tools:
  - arduino-cli with the esp32 core (fqbn `esp32:esp32:esp32s3`);
  - esptool;
  - uhubctl: needs root or a udev rule for the MEGA4;
  - the user in `dialout` for serial;
  - an SSH key for the Pi user.
- Where fleetd runs: the spec says the main PC. For driver work on the laptop, a local fleetd is
  simplest (Postgres in Docker plus `bin/fleetd`; see the demo script). Unit tests of the drivers
  shouldn't need fleetd at all.

### Open threads to build in Phases 4–6
- **Golden image location:** an empty Flash image (and Recover with reflash) means "flash this device
  type's local golden image". The agent config has **no field for where that image lives** yet. Add
  one (for example, a per-driver golden path) in Phase 4.
- **Per-step recovery timeouts:** there is a TODO in `internal/recovery/recovery.go`. The ESP32 and
  the Pi need very different values, and the Pi's must come from `docs/hardware.md`.
- **Probe timeout:** `probe_timeout` is one global value (5 s). An SSH probe on the slow Zero W may
  need more. The fix might be per driver or per device.
- **Command timeouts:** agent `command_timeout` is 10m and fleetd's `RecoveryTimeout` is 11m.
  - fleetd's must stay larger than the agent's, so that the agent reports a result before fleetd
    gives up.
  - Check that the worst-case Pi ladder fits inside them: reboot plus power-cycle (two slow boots)
    plus A/B reflash.
- **Pi early stop:** if the Pi is still unreachable after the power-cycle step, skip reflash and
  quarantine. Today any FAILED result already becomes QUARANTINED, so this only needs driver/ladder
  logic in Phase 6.
- **Driver registration:**
  - `internal/agent/drivers.go` has only `"fake"`. Add `esp32` and `pi` factories.
  - Config validation already requires `/dev/serial/by-id/` paths for non-fake drivers.
- **Real devices start in RECOVERING:** a newly reported device starts RECOVERING, so the first
  connect of a real board immediately runs a Recover on it. If the probe fails, it will reboot or
  reflash. Expect this, and make sure the golden image is staged first.
- **ESP32 protocol:** always send full lines (`PING\n`). After opening the port, wait for `READY` or
  drain the input first, because opening the port may toggle DTR/RTS and reset the board.

### Known issues
See "Known gaps and shortcuts (end of Phase 3)" below:
- ambiguous Reserve commits (no idempotency key);
- no auth;
- Flash and Console unimplemented;
- no unquarantine RPC;
- no metrics or traces;
- sequential probes;
- `make test` takes about 55 s (use `go test -short ./...`).

## Environment

- **Docker for testcontainers.** WSL had no Docker; `docker.io` was installed. Claude Code's shell
  predates the `docker` group, so `/var/run/docker.sock` was made world-writable (`chmod 666`) as a
  dev-only shortcut. It resets when Docker restarts; the clean fix is restarting the shell/session.
- **Library versions pinned for Go 1.25** (we chose to stay on 1.25): pgx v5.13.0,
  testcontainers-go v0.44.0 (v0.45 needs Go 1.26), yaml.v3 v3.0.1. Always run `go get`/`go mod tidy`
  with `GOTOOLCHAIN=local` so an incompatible version errors instead of silently upgrading Go.

## Phase 1.1: store and migrations

- **Hand-written migration runner** (`internal/store/migrate.go`), no library, as instructed.
  `//go:embed migrations/*.sql` compiles the SQL files into the binary, so fleetd needs no files on
  disk. Files apply in filename order (`0001_...`); each runs in its own transaction together with
  its `schema_migrations` row, so a crash can't leave a half-applied migration recorded as done.
- **Advisory lock around migrations** (`pg_advisory_lock`). Two fleetd processes starting together
  (e.g. a k3s rollout) would otherwise race to apply the same migration. Advisory locks belong to a
  connection, so `Migrate` acquires one dedicated connection for lock, work and unlock.
- **Extra columns beyond spec section 5**: `needs_reflash` (implements Release's `mark_dirty`: the next
  recovery reflashes first). Extra index `leases(device_id, fencing_token)` UNIQUE: a token can never
  be issued twice for a device, enforced by the database rather than trusted to code.
- **State stored as text with a CHECK constraint**, using `fleet.State.String()` names. Readable in
  `psql`, and `fleet.ParseState` (new) converts back. A Postgres ENUM type was rejected: altering
  enums in migrations is awkward and buys nothing here.
- **`store.TransitionDevice` is the single place where device state changes in the DB.** It locks the
  row, checks the caller's expected `from` state (`ErrStateMismatch` if someone else moved it first),
  validates the move with the existing `fleet.Device.Transition` (so the Phase 0 transition table is
  the real rule, not a copy in SQL), and applies all side effects:
  - fencing token +1 on entering LEASED **and** on leaving LEASED (your instruction: the old holder's
    token is stale for every later command, including recovery);
  - leaving LEASED for any reason ends the active lease (see the decision below);
  - entering AVAILABLE clears `needs_reflash` and runs `pg_notify('device_available', id)`, which
    Postgres delivers only if the transaction commits.
- **Decision: LEASED -> OFFLINE revokes the lease.** Spec 16 allows "lease survives or is revoked
  cleanly". Keeping the lease while the device is OFFLINE would let the device go OFFLINE ->
  RECOVERING -> AVAILABLE with a lease still active, which either blocks forever (unique index) or
  needs extra rules. Revoking keeps one invariant everywhere: *a device has an active lease if and
  only if it is LEASED*. Blips don't trigger this: OFFLINE is decided by the reconciler after 60 s of
  silence, not on the first stream error (Phase 3).
- **Lock ordering: device row first, then lease row**, in every transaction that touches both
  (`LockDevice` comment). Without a fixed order, Release (lease then device) and the reconciler
  (device then lease) could deadlock; Postgres would detect it and abort one, but avoiding it is
  simpler than retrying.
- **Times use `clock_timestamp()`** (Postgres wall clock at the moment of the statement) rather than
  `now()` (start of the transaction). Still Postgres time, as required, but lease `created_at` /
  `released_at` then reflect the real order in which locks were obtained, which the Phase 2 property
  test relies on to check that leases on one device never overlap.
- **`DBTX` interface** (Exec/Query/QueryRow) lets helpers run on a pool or inside a transaction. Same
  trick as sqlc-generated code, without the generator.
- **Tests use a real Postgres** (`internal/testdb`): one testcontainers container per test binary
  (started in `TestMain`), and a brand-new database per test (`CREATE DATABASE test_<pid>_<n>`,
  dropped in `t.Cleanup`). Isolation of one-container-per-test, at a fraction of the cost (~6 s
  per package). `FLEETD_TEST_DATABASE_URL` switches to an existing server without Docker.
  `testdb` is a normal package, but only `_test.go` files import it, so testcontainers never ends up
  in the fleetd binary.

## Phase 1.2: Reserve, Renew, Release

- **Reserve is one transaction**: `SELECT ... FOR UPDATE SKIP LOCKED LIMIT 1` ordered by
  `last_used_at NULLS FIRST, id`, then `TransitionDevice(AVAILABLE -> LEASED)` (bumps the token),
  then `INSERT INTO leases`. `SKIP LOCKED` means concurrent Reserves don't queue behind one row;
  each skips rows another transaction holds and takes the next device. `NULLS FIRST` puts
  never-used devices first; `id` breaks ties so results are deterministic in tests.
- **Label matching uses JSONB containment** (`labels @> $2::jsonb`): the device's labels must
  contain every requested pair. Labels are sent as a JSON string because that is unambiguous for pgx.
- **TTL in SQL**: `clock_timestamp() + make_interval(secs => $n)` with the TTL as float seconds, so
  expiry is computed from Postgres time, never the fleetd host clock. 0 means default (30 min); negative
  or > max (4 h) is `ErrInvalidArgument`. **Owner is required** (`ErrInvalidArgument` otherwise): a
  lease without an owner is undebuggable.
- **Added a 4th sentinel, `ErrInvalidArgument`**, beyond the three requested, so bad requests map to
  gRPC `INVALID_ARGUMENT` instead of `INTERNAL`.
- **Renew within the grace period is allowed.** A lease past `expires_at` but not yet reaped is
  still the device's active lease (device still LEASED, nobody else can hold it), so accepting the
  renew is safe and kinder to a slightly late client. Once the reaper ends it, renew returns
  `ErrStaleToken`.
- **Stale-token rule in one place** (`checkLease`): lease must be active (`released_at IS NULL`)
  and the token must equal the lease's token. Because leaving LEASED always ends the lease, an
  active lease implies the device is LEASED under that token, so no separate device check is needed.
- **Release locks device first, then lease**: it reads the lease's `device_id` without a lock,
  locks the device, then locks and checks the lease (lock order from 1.1).
- **Invalid lease IDs** (not a UUID) produce Postgres error 22P02; treated as `ErrLeaseNotFound`
  rather than a 500-style internal error. No UUID library needed.

## Phase 1.3: waiting for a device (LISTEN/NOTIFY)

- **NOTIFY is sent inside the transaction** that makes a device AVAILABLE (`TransitionDevice`).
  Postgres only delivers it if that transaction commits, so a waiter is never woken for a change
  that was rolled back.
- **One dedicated connection, not from the pool** (`pgx.ConnectConfig` with the pool's settings).
  A LISTEN belongs to its connection; borrowing a pool connection would either leak the LISTEN to
  the next borrower or tie up a pool slot forever. It gets `application_name=fleetd-listener` so it
  is identifiable in `pg_stat_activity` (and killable in tests).
- **Fan-out with per-waiter channels, buffer 1, non-blocking send.** Each waiting Reserve has its
  own `chan struct{}`; the listener does `select { case ch <- struct{}{}: default: }` to every one.
  The listener can never block on a slow waiter, and a waiter that already has a pending wake-up
  doesn't need a second one. Trade-off: every waiter wakes for every freed device ("thundering
  herd"); all but one find nothing and wait again. Fine for tens of waiters; a per-model queue would
  be the next step if it ever mattered.
- **Subscribe before trying.** Reserve registers its channel *before* its attempt. Otherwise a
  device freed between "attempt failed" and "start waiting" would be a lost wake-up.
- **Belt and braces: `PollInterval` (default 2 s).** While waiting, Reserve also re-checks on a
  timer. Notifications are lost while the listener is reconnecting; the listener also broadcasts
  once after each (re)connect, but the poll bounds the worst case. Tests set it to 1 h to prove
  wake-ups come from NOTIFY.
- **On deadline Reserve returns an error wrapping both `ErrNoDevice` and the context error**
  (`fmt.Errorf("%w: %w", ...)`, multiple `%w` since Go 1.20). The gRPC layer maps ErrNoDevice to
  `RESOURCE_EXHAUSTED` as the spec says. With no deadline at all, Reserve waits until the client
  cancels; clients should always set one (fleetctl will).
- **No goroutine per waiter.** Waiting happens in the caller's own goroutine (the gRPC handler's),
  in a `select` on ctx, wake channel and poll timer. `defer unsubscribe()` guarantees the waiter is
  removed on every return path; `TestNoGoroutineLeak` checks both the waiter set and
  `runtime.NumGoroutine()` (goleak would be nicer, but isn't an approved library).
- **Listener reconnects with exponential backoff** (100 ms to 5 s, reset after a successful LISTEN).
  `TestListenerReconnects` kills its backend with `pg_terminate_backend` and checks a waiter is
  still woken.

## Phase 1.4: reaper

- **`ExpireLeases` is exported and separate from `RunReaper`.** Tests (and the reconciler later)
  call one pass directly; `RunReaper` is only the loop: run once immediately (so leases that
  expired while fleetd was down are reaped at startup), then on every `time.Ticker` tick, until ctx
  is cancelled. Errors are logged and retried on the next tick; one bad pass never kills the loop.
- **One transaction per pass**, as requested. Candidates are found without locks, sorted by
  device ID; then each device is locked (device-first order) and its lease **re-checked**, because
  between the candidate query and the lock it may have been renewed or released. All comparisons
  use `clock_timestamp()`, never the fleetd clock. Trade-off: if one device fails, the whole pass
  rolls back and is retried 5 s later; with tens of devices that's simpler than per-device
  transactions and still correct.
- **`time.Ticker` vs `time.After` in a loop**: a Ticker is one timer reused for the whole loop and
  must be stopped (`defer ticker.Stop()`); it also keeps a steady cadence regardless of how long
  each pass takes.

## Phase 1.5: gRPC server and `cmd/fleetd`

- **`internal/server` handlers are thin**: convert proto to domain, call the scheduler or store,
  convert back, map errors. All proto conversions are in `convert.go`; nothing below
  `internal/server` imports generated code, so the domain stays free of protobuf.
- **Error mapping (`errors.go`)**: ErrInvalidArgument -> INVALID_ARGUMENT, ErrNoDevice ->
  RESOURCE_EXHAUSTED, ErrStaleToken -> FAILED_PRECONDITION, ErrLeaseNotFound / ErrDeviceNotFound
  -> NOT_FOUND, context errors -> DEADLINE_EXCEEDED / CANCELED, anything else -> INTERNAL with a
  generic message (details are logged, not leaked to clients). **Order matters:** ErrNoDevice is
  checked before DeadlineExceeded because a timed-out Reserve wraps both.
- **`internal/controlplane.Run` holds all wiring**, so `cmd/fleetd` (flags, signals) and the
  end-to-end tests (Phase 3.5) run exactly the same startup and shutdown code. `cmd/fleetd` stays a
  small `main` that parses config and calls `Run`.
- **The caller creates the `net.Listener`** and passes it in. Tests listen on `127.0.0.1:0` (any free
  port) and read the port back, with no race between "pick a port" and "bind it".
- **Config via the standard `flag` package, with environment-variable defaults** (`FLEETD_*`). A flag
  on the command line beats the env var. cobra is reserved for `fleetctl` (spec 12); fleetd has no
  subcommands, so `flag` is enough. An unparsable duration env var exits with an error instead of
  silently using the default.
- **Graceful shutdown order**: `signal.NotifyContext` cancels ctx on SIGINT/SIGTERM ->
  `GracefulStop` (finish in-flight RPCs, max `ShutdownTimeout`, then `Stop`) -> cancel background
  loops -> `wg.Wait()` -> close the pool. Background loops use their own context
  (`context.WithoutCancel(ctx)` + cancel) so the listener and reaper keep working while in-flight
  RPCs drain, and stop only afterwards.
- **`sync.WaitGroup.Go`** (new in Go 1.25) starts a goroutine and does Add/Done for you.
- **gRPC reflection is registered** so `grpcurl` can list and call services without proto files.
- **Logs are `log/slog` JSON** (spec 14); trace IDs come in Phase 8.
- **`--dev-seed`** inserts three AVAILABLE `fake` devices (`fake-1..3`, host `dev-seed`). In Phase 3
  this changes; see 3.3.
- **No auth yet.** The spec allows a static bearer token; it was not requested for these phases.

## Phase 2.1: concurrency-safe fake driver

- **One `sync.Mutex` guards `broken` and the call log.** `devices` is set once in `New` and never
  written again, so it needs no lock (immutable after construction).
- **Breaking API change: `Calls` is now a method returning a copy, not an exported field.** An
  exported slice can't be protected by a mutex; any reader could race with writers. Returning a
  clone means callers can inspect it while other goroutines keep using the driver. Tests were
  updated (`d.Calls` -> `d.Calls()`).
- **The lock is never held while calling out**: `record` and `Probe` lock only around the map/slice
  updates. Holding a mutex across a slow call (like a real serial operation) would serialise every
  device behind one lock.
- `TestConcurrentUse` hammers one fake from 50 goroutines; under `-race` it fails without the mutex.

## Phase 2.2: property test

`internal/scheduler/property_test.go`, run with `make property` (verbose, prints the summary). It also
runs in `make test`; `go test -short` skips it. A run takes ~40 s with `-race`.

- **Shape**: 10,000 operations from 50 goroutines over 20 devices on a testcontainers Postgres. TTLs
  100–400 ms, grace 50 ms, reaper every 20 ms, so leases really do expire during the run.
- **Operation mix**: reserve 35%, renew 20%, release 20% (25% of them dirty), let-expire 10%,
  paused client 10%, wrong token 5%. A *paused client* forgets about its lease until the database
  shows it has ended (released or reaped), then tries Renew or Release with the old token, which
  must be rejected. Waiting on the DB instead of sleeping a fixed time makes the check deterministic
  even when a restart pauses the reaper.
- **"Recovery" is simulated** by a loop that moves RECOVERING devices back to AVAILABLE, because the
  real recovery (Phase 3) needs agents. Without it the pool would drain after 20 leases.
- **Restarts**: an `instance` is one "fleetd process" (its own pgx pool, scheduler, listener, reaper,
  recovery loop). At 20/40/60/80% of operations the instance is stopped (context cancelled, so
  in-flight transactions roll back like a crash; goroutines joined; pool closed), there's 50 ms
  downtime, and a new instance starts on the same database. 4 restarts; the test fails if fewer than 3
  happened. Workers wait for a live instance before *counting* an operation (otherwise the downtime
  burned thousands of ops on instant failures); operations in flight at the crash still fail, which is
  the realistic part.
- **Invariants checked continuously** (every 25 ms, each a single SQL statement so it sees one
  consistent snapshot) and again at the end:
  1. no device has two active leases;
  2. a device is LEASED **iff** it has an active lease;
  3. an active lease's token equals its device's current token.
- **History invariants at the end**:
  4. ordering each device's leases by token, every lease starts strictly after the previous one was
     released (no overlap; tokens increase in real time; this is why `clock_timestamp()` is used);
  5. each device's token equals 2 x (leases issued) - (1 if one is active): the token moved exactly
     once on entering and once on leaving LEASED, never otherwise.
- **In-test bookkeeping**: every issued token is recorded per device. A token issued twice is a
  violation. If Renew/Release *succeeds* with token t on a device for which the test already holds a
  newer issued token, a stale token was accepted, which is a violation. Wrong tokens (token-1..-3) must
  always be rejected. (Bookkeeping doesn't check issue *order*, because a goroutine can be descheduled
  between commit and recording; the SQL history check covers order instead.)
- **Pool size 30 for the test instance**: the pgxpool default (8 conns) starved 50 workers and most
  Reserves timed out waiting for a connection, which made the run meaningless. The first version
  "passed" with 8,434 failed reserves; the summary's per-outcome counts are there to catch exactly
  that. A typical run now: ~3,100 leases, ~650 paused-client rejections, ~300 wrong-token rejections,
  violations=0.
- Remaining "error (restart or deadline)" outcomes (~350 of 10,000) are Reserve's 500 ms deadline
  expiring mid-transaction under `-race` load, plus transactions killed by restarts. They are expected
  and not violations.

## Phase 3.1: proto changes for agent-side recovery

- **`Recover {bool reflash}` is a new Command action.** Recovery runs **on the agent**, next to the
  device: the whole ladder (minutes, with a reflash) completes even if the network blips halfway,
  whereas driving each step from fleetd would leave a device half-recovered on a disconnect. fleetd
  still decides *when* to recover and owns every state transition: it sends Recover, waits for the
  result, then moves the device to AVAILABLE or QUARANTINED. `reflash=true` (from
  `Release(mark_dirty)`, stored as `devices.needs_reflash`) flashes the local golden image before the
  ladder.
- **`CommandResult.success` (bool) became `CommandStatus status` (enum)** at the same field number 2,
  plus the requested `recovery_step` (field 4). A bool couldn't tell fleetd *why* a command didn't
  run, and fleetd needs to react differently: FAILED on Recover means quarantine, STALE_TOKEN means
  fencing worked, UNKNOWN_DEVICE means the device is gone (-> OFFLINE), NOT_SUPPORTED means "not in
  this phase yet". Changing a field's type is normally a breaking change; it's acceptable here only
  because the API has never been released. (bool and enum are both varints on the wire, so old bytes
  even decode, with `true` reading as OK.)
- **`recovery_step` is `"none"`** when the device was already healthy, rather than `""`, so "healthy,
  no step needed" can't be confused with "field not set". It doubles as the `step` label for the
  Phase 8 metric `fleetd_recovery_total{step,result}`.

## Phase 3.2: the agent (`internal/agent`, `cmd/fleet-agent`)

- **Config** is YAML (`gopkg.in/yaml.v3`) decoded with `KnownFields(true)`, so a typo such as
  `heartbeat_intreval` is an error instead of being silently ignored. All problems are collected
  and reported together. `state_file` is required (where fencing tokens persist). The CLAUDE.md rule
  is enforced in config validation: any non-fake driver must use a `/dev/serial/by-id/...` path;
  `/dev/ttyACM0` is rejected. Durations like `10s` parse directly into `time.Duration`.
- **Driver registry**: `driverFactories map[string]driverFactory`, one constructor per driver name.
  Devices are grouped by driver and **one driver instance serves all its devices** (a real ESP32
  driver will want to share uhubctl/esptool state). Only `fake` exists now; Phases 4–6 add entries.
- **Fencing (`fencing.go`)**: highest token per device, `token < highest` is rejected, equal is
  allowed (one lease sends several commands with the same token). **A higher token is written to
  disk before the command runs**; if saving fails the command is refused, because acting without a
  durable fence would let an older token through after a restart. Saving is atomic: write a temp
  file in the same directory, `fsync`, `rename` over the old one. A crash leaves the old or new file,
  never a torn one. A corrupt state file stops the agent from starting rather than silently resetting
  every fence.
- **Fence check happens after taking the device lock.** Checking first would let a command admitted
  with token 5 wait for the lock, get overtaken by token 7, then run anyway after it.
- **One `sync.Mutex` per device** serialises hardware access. Heartbeat probes use `TryLock` and skip
  a busy device for that round: probing a device mid-reflash would fail and look like a fault.
  (`TryLock` is usually a smell; here "skip if busy" is exactly the semantics we want.)
- **Commands run on the agent's lifetime context, not the stream's.** If the stream breaks mid-
  recovery the ladder keeps going, and the result is sent on whichever stream is current when it
  finishes (`sendCurrent`). If there is none, the result is dropped and fleetd times out and retries;
  Recover is safe to repeat (a second run just probes healthy and reports `"none"`). A
  `sync.WaitGroup` (`commands`) lets `Run` wait for running commands at shutdown.
- **Shutdown is never reported as failure.** If a command fails only because the agent is shutting
  down (context cancelled), no result is sent. Reporting FAILED for an interrupted Recover would
  make fleetd quarantine a device that may be fine.
- **Reconnect**: exponential backoff from `reconnect_min` (500 ms) doubling to `reconnect_max` (30 s),
  with ±20% jitter so many agents don't reconnect in lockstep after a fleetd restart; reset after a
  session that lasted longer than `reconnect_max`. Every new stream starts with `Hello`.
- **Concurrent Sends are not allowed on a gRPC stream**, but one Send concurrent with one Recv is.
  The heartbeat goroutine and command goroutines all send, so `session.send` holds a mutex; the
  receive loop needs none.
- **Probes run sequentially in each heartbeat round.** With 4 devices x 5 s probe timeout a slow
  round could exceed the 10 s interval; parallel probes are an easy later change if real hardware
  needs it.
- Results for `ConsoleOpen/Data/Close` are `NOT_SUPPORTED` until the Phase 7 relay.

## Phase 3.3: fleetd side of Connect, and the recovery loop

- **`server.AgentServer`** implements `AgentService.Connect`. The first message must be a Hello with
  a `host_id` (else `INVALID_ARGUMENT`). Its devices are upserted (`store.UpsertReportedDevice`):
  **new devices are inserted as RECOVERING**, so a never-seen board is cleaned before anyone can
  lease it; existing ones keep their state and get the reported model, labels and host.
  (`RETURNING xmax = 0` is the Postgres idiom for "was this ON CONFLICT row inserted or updated?".)
- **Registry: one session per host, in memory.** A second stream from the same host *replaces* the
  first (the old one ends with `ABORTED`), which is what happens when an agent reconnects before
  fleetd noticed the old TCP connection died. The registry is lost on a fleetd restart and that's
  fine: agents reconnect and re-send Hello; nothing durable lives here.
- **Connect's goroutine structure**: the handler starts one goroutine that loops on `Recv` and
  handles messages, and itself `select`s on (receive error | replaced | fleetd shutdown). When the
  handler returns, gRPC cancels the stream, the receiving goroutine's `Recv` fails and it exits, so
  it can't leak. `AgentServer.Shutdown()` is called before `GracefulStop`, because GracefulStop waits
  for all handlers and agent streams never end by themselves.
- **Heartbeats** update `last_heartbeat` for the listed devices (one `UPDATE ... id = ANY($2)`), and
  an unhealthy device that is AVAILABLE goes to RECOVERING (spec 9: failed probe while idle).
  `ErrStateMismatch` (device is LEASED, already RECOVERING, ...) is ignored: no action needed.
  An unhealthy **LEASED** device is deliberately left alone; the user may be flashing it.
- **Dispatch = request/response over a stream.** Each command gets a random `command_id`
  (crypto/rand, 8 bytes hex); a `pending map[command_id]chan *CommandResult` (buffer 1) is registered
  *before* sending; the receive loop delivers results by ID; Dispatch `select`s on (result |
  ctx.Done | stream closed). `defer` removes the pending entry on every path, so a late result for a
  timed-out command is simply dropped. When a stream ends, `close(sess.done)` wakes every waiter at
  once with `ErrAgentNotConnected`: closing a channel is a broadcast; sending would wake only one.
- **`reconcile.Recoverer`** (spec 9 triggers all funnel into RECOVERING): every 1 s it lists
  RECOVERING devices and, for each whose agent is connected and that isn't already in flight
  (`inFlight` set), dispatches `Recover{reflash: needs_reflash}` with the device's **current
  fencing token** (one above the last lease's, so the old holder is fenced out). Results: OK ->
  AVAILABLE (+NOTIFY via TransitionDevice), FAILED -> QUARANTINED, UNKNOWN_DEVICE -> OFFLINE. Errors
  and timeouts leave the device RECOVERING and the next pass retries; that's the level-triggered
  part. The move is guarded with `from = RECOVERING`, so if the reconciler moved it OFFLINE meanwhile,
  that decision wins.
- **The `Dispatcher` interface is defined in `reconcile`, where it is used**, not in `server`.
  This is the Go idiom "accept interfaces, return structs": reconcile doesn't import the gRPC server
  package, and tests pass a fake dispatcher.
- **Timeouts**: fleetd waits 11 min for a Recover, longer than the agent's own 10 min command
  timeout, so normally the agent reports FAILED before fleetd gives up waiting.
- **`--dev-seed` changed meaning** (from 1.5): instead of inserting AVAILABLE rows (which the
  reconciler would now mark OFFLINE because no agent reports them), it runs an **in-process agent**
  with three fake devices connected to fleetd's own port. So `fleetd --dev-seed` alone exercises the
  real Hello -> RECOVERING -> Recover -> AVAILABLE path. Verified by hand against Docker Postgres.
- slog's JSON handler prints integer-kinded types as numbers even if they have `String()`, so state
  and status values are logged with `.String()` explicitly.

## Phase 3.4: reconciler

- **`reconcile.Reconciler.RunOnce`** reads all devices and the AgentServer's host reports and applies
  spec 10's rules (listed in its doc comment). Every move is guarded on the state the decision was
  based on (`store.Move(id, d.State, to)`), so a concurrent change (a Reserve, the recoverer) wins and
  the reconciler simply re-evaluates next pass. That's what "level-triggered" buys: no event has to be
  delivered exactly once; the next pass sees the truth.
- **"Silent" is measured from the last message of any kind**, heartbeats included. A host that has
  not been heard from since fleetd started is measured from fleetd's start time, so after a fleetd
  restart a host that never comes back still goes OFFLINE after 60 s, and hosts that do come back get
  the full 60 s to reconnect first. A **brief disconnect is tolerated**: a disconnected host stays
  "not silent" until 60 s pass, so a network blip doesn't flip devices OFFLINE (and, for a LEASED
  device, revoke the lease).
- **"Not reported" only counts while the agent is connected.** The inventory is the device list from
  the latest Hello; a device missing from a *live* agent's inventory goes OFFLINE immediately.
- **QUARANTINED is left alone**, even when its host is silent: the table has no QUARANTINED -> OFFLINE
  edge, and only an admin action should change it.
- **"LEASED with expired lease -> RECOVERING" reuses `scheduler.ExpireLeases`** (via a one-method
  `LeaseExpirer` interface) instead of re-implementing it, so the rule, grace period and locking
  are identical to the reaper's. The reaper (5 s) usually gets there first; the reconciler is the
  safety net.
- **`HostReport` lives in `reconcile`**; `server.AgentServer.Reports()` returns
  `[]reconcile.HostReport` and so satisfies `reconcile.Reporter`. Dependency direction: server ->
  reconcile (for one plain struct), never reconcile -> server.
- **Testable time**: the Reconciler has a `now func() time.Time` field (defaults to `time.Now`) that
  tests replace, so "silent for 2 minutes" is tested without sleeping.

## Phase 3.5: end-to-end tests (`test/e2e`)

- **Real everything except hardware**: `controlplane.New` + `Run` (the exact wiring `cmd/fleetd`
  uses), testcontainers Postgres, real gRPC over `127.0.0.1:<random port>`, and `agent.New` +
  `Run` with the fake driver, all in one test process. Intervals are shrunk (reconcile 100 ms,
  silence 1 s, heartbeat 100 ms) so each scenario takes 0.2–1.5 s.
- **`controlplane` was split into `New` (build) and `Run` (serve)** so tests can reach components,
  e.g. `cp.Agents.Dispatch` to send a command carrying the old holder's token. The package-level
  `controlplane.Run(ctx, cfg)` still does both for `cmd/fleetd`.
- **Scenarios**: agent connects -> RECOVERING -> AVAILABLE; reserve + dirty release -> reflash ->
  AVAILABLE, and the agent's fence is now old token + 1; permanently broken device -> heartbeat
  unhealthy -> full ladder ran -> QUARANTINED (others unaffected); agent killed -> OFFLINE after the
  silence window -> agent restarted with the same fencing file -> RECOVERING -> AVAILABLE; a LEASED
  device going OFFLINE revokes its lease (renew fails); a command with the old holder's token is
  answered STALE_TOKEN and the device is not touched.
- **"Broken 4 times"** is implemented as "permanently broken" (`Break(id, 1000)`): heartbeat probes run
  concurrently with recovery and also consume fake failures, so an exact count of 4 would be racy.
  What matters, and is asserted, is that all four probes of the ladder failed and every step ran.
- **Flakiness check**: the suite was run repeatedly (`-count=8` / `-count=30`). That found one real
  bug: lease `created_at` and `expires_at` each called `clock_timestamp()` in the same INSERT and
  could differ by 1 µs, so a 1-minute lease was sometimes 1m0.000001s. Fixed by reading the clock once
  (`FROM (SELECT clock_timestamp() AS ts)`), not by loosening the test.
- `E2E_LOG=1 go test ./test/e2e -v` prints fleetd's and the agent's logs, useful when a scenario fails.

## Finishing

- **`deploy/fleet-agent.example.yaml`** is a commented agent config with two fake devices, and a
  commented-out real ESP32 entry showing the required `/dev/serial/by-id/` path.
- **`docs/spec.md`** gained "Implementation notes" under sections 6, 7, 9, 10, 11 and 16. These record
  where the build clarified or extended the spec: token +2 per lease, LEASED -> OFFLINE revokes the
  lease, recovery on the agent, CommandStatus, the silence rules and the property-test shape.
  `docs/spec.md` is gitignored, so these notes exist only on your machine.
- **Manual verification:** I ran the real binaries against Postgres in Docker. The demo script below
  was executed exactly as written, using the grpcurl Docker image.

### Known gaps and shortcuts (end of Phase 3)

- **Ambiguous commits.** If the connection drops or the deadline expires exactly as Reserve's
  transaction commits, the lease exists but the caller never learns of it. The final property run
  shows this: 3,160 leases in the database against 3,157 successful Reserves. Safety holds: nobody
  else can lease that device, and the orphan lease expires through its TTL. An idempotency key on
  Reserve (client-chosen request ID, stored in a unique column) would let the client retry and get the
  same lease back. Not built yet.
- **No authentication.** The spec's static bearer token isn't implemented.
- **FleetService Flash and Console** return UNIMPLEMENTED, and agent console actions return
  NOT_SUPPORTED (Phase 7).
- **Admin unquarantine isn't exposed** (spec 12, `fleetctl admin unquarantine`). QUARANTINED -> RECOVERING
  works in `store.Move` but has no RPC yet.
- **`ConsecutiveFailures` is never reset by an admin action**, and nothing alerts on it yet (Phase 8).
- **No metrics, traces or structured trace IDs** yet (Phase 8). Logs are slog JSON.
- **Agent probes are sequential per heartbeat round**, which is fine for 4 devices.
- **One reaper pass is one transaction for all expired leases.** One bad row delays the whole batch
  by 5 s.
- **Thundering herd on NOTIFY.** Every waiting Reserve wakes for every freed device. Fine at this scale.
- **`make test` now takes about 55 s**, mostly the property test. Use `go test -short ./...` for quick
  iterations.
- **Docker socket shortcut:** `chmod 666 /var/run/docker.sock` was used because the Claude Code shell
  predated the `docker` group. It resets when Docker restarts; re-login fixes it properly.

## Phase 4.1: firmware build

- **`make firmware`** compiles every sketch in `SKETCHES` (golden, crashloop) with arduino-cli (esp32
  core 4.0.0, fqbn `esp32:esp32:esp32s3`) and copies the *merged* image to
  `firmware/<sketch>/build/<sketch>.merged.bin`. A merged image holds bootloader, partition table and
  app at their offsets in one file, so it is always written at `0x0`; the driver never needs to know
  the offsets. It is 4 MB (padded to the configured flash size), which is why a flash takes ~27 s.
  `firmware/*/build/` is gitignored: images are build output, rebuilt from source on the agent host.
- **Golden sketch is now strictly line-oriented**: a fixed 32-byte buffer, a command runs only on `\n`,
  an over-long line is discarded as a whole, no Arduino `String` (heap fragmentation on a device that
  never reboots). `readStringUntil` was rejected because it acts on partial input after its 1 s timeout.
  `LINE_MAX` clashed with a libc macro, hence `LINE_CAP`.
- **Crashloop sketch** prints `CRASHLOOP` (never `READY`/`PONG`), waits 300 ms, then writes through a
  null pointer: the ESP-IDF panic handler reboots the chip and it happens again forever. Reboot and
  power-cycle can't fix it; only a reflash can, which is the point of the fault.
- **`buf` was missing on this laptop**, so `make lint` failed; installed with `go install
  github.com/bufbuild/buf/cmd/buf@latest` (a dev tool binary, not a module dependency).

## Phase 4.2: esp32 driver (`internal/driver/esp32`, `internal/driver/hub`)

- **Library:** `go.bug.st/serial` **v1.8.0**, the newest version, whose `go` line is exactly 1.25
  (added with `GOTOOLCHAIN=local`; go.mod still says `go 1.25.0`).
- **Open per operation, not a long-lived port.** Every Probe/Reboot opens the port, works, closes it.
  esptool needs exclusive access to the same port, and an always-open port would have to be handed
  over and back. Opening costs ~40 ms.
- **Open with DTR and RTS de-asserted** (`InitialStatusBits`). Measured: opening the port does **not**
  reset the boards (no `READY` within 2 s of open, 3/3 boards).
- **Per-device lock is a 1-slot channel (semaphore), not `sync.Mutex`.** Acquiring it must give up when
  the context ends (a probe must not wait forever behind a 27 s flash or an open console);
  `Mutex.Lock` can't be interrupted. C++ analogy: a `std::counting_semaphore<1>` with `try_acquire_for`.
  Python: `asyncio.Semaphore(1)` inside `asyncio.wait_for`.
- **Console holds the lock until Close** (released exactly once via `sync.Once`), so no probe or flash can
  share the port with an interactive user.
- **Probe sends `\nPING\n`** — the leading newline terminates any partial line left in the firmware's
  buffer by noise; the firmware ignores the resulting empty line. Lines before `PONG` are skipped.
- **Reset glitch byte (found on hardware):** after the RTS reset the first line arrives as
  `\x80READY\r\n` — the UART line glitches while EN toggles. An exact match never saw `READY`. Lines are
  now compared after keeping only printable ASCII (`printable`). Captured raw boot output is in the
  serial.go comment and `docs/hardware.md`.
- **Reboot** = DTR false, RTS true (EN low) for 100 ms, input buffer flushed, RTS false, wait for `READY`.
  Verified that DTR=true+RTS=true does *not* reset (the auto-reset circuit needs the lines to differ).
- **A missing by-id path is `ErrNoResponse`, not `ErrUnknownDevice`.** UNKNOWN_DEVICE makes fleetd mark
  the device OFFLINE and `recovery.Recover` stop immediately; a USB drop is exactly what power-cycle
  fixes, so it must look like "not answering". `ErrUnknownDevice` is reserved for IDs not in the config.
- **PowerCycle waits for PONG, not READY**: power returns to the chip and the USB-UART bridge at the same
  moment, the chip prints `READY` within ~150 ms, usually before the bridge has enumerated and the port
  can be opened. So after the by-id path reappears it pings until healthy (`waitHealthy`).
- **uhubctl exits 0 when it finds no hub** (e.g. no permission), so `hub.run` also requires
  `Sent power` in its output; otherwise the error includes uhubctl's output.
- **Flash** runs `esptool --chip esp32s3 --port <by-id> --before default-reset --after hard-reset
  write-flash 0x0 <file>` via `exec.CommandContext`. A user image is written to a temp file first and
  removed afterwards; nil/empty = the golden image for the device's **model** (`golden_images` in the agent
  config, keyed by model). On failure the error carries the last 20 lines of esptool output.
- **`cmd.WaitDelay` (found by a unit test):** `CommandContext` kills the process when ctx ends, but if a
  child process inherited its stdout pipe, `Wait` keeps blocking until the pipe closes — so a "timed-out"
  flash could run on. `WaitDelay = 2s` makes Wait give up on the pipes 2 s after the kill.
- **Agent config** gained `golden_images` (model -> path) and optional `tools` (esptool, uhubctl, ssh,
  rpiboot paths; empty = PATH). Driver factories now receive the whole config.
- **Tests:** unit tests use a fake port (scripted firmware replies, records DTR/RTS changes) and shell
  scripts standing in for esptool/uhubctl. Hardware tests (`//go:build hardware`, `make hwtest`) read
  `deploy/agent.hardware.yaml`.

## Phase 4.3: udev rule (`deploy/udev/52-uhubctl.rules`)

Install (once, on the agent host):
```bash
sudo cp deploy/udev/52-uhubctl.rules /etc/udev/rules.d/
sudo udevadm control --reload
sudo udevadm trigger --action=add --subsystem-match=usb --subsystem-match=block
```
- Scope is only the MEGA4 (2109:2817/0817), the devices plugged into it, and a Pi in USB-boot mode.
  The agent runs as a normal `dialout` user, never root.
- **Two mistakes in the first installed version, found on hardware:** (1) the per-port `disable` files
  live under the hub's *interface* (`3-4:1.0`, driver `hub`), not under the hub device, so that match never
  fired; (2) `udevadm trigger` sends `change` by default but the `authorized` rule runs on `add`. The repo
  file is fixed (`DRIVER=="hub"`, `--action=add`). The installed old copy still works: uhubctl falls back to
  libusb port control via the hub's device node, and `authorized` permissions apply on every re-add (each
  power-cycle, and at boot).
- **Consequence of the libusb fallback (measured):** the kernel learns of the disconnect only when power
  returns, so the by-id link stays (stale) during the 2 s off period. `PowerCycle` therefore first waits
  (≤2 s) for the link to vanish, then for it to reappear. Power really is cut: a board frozen with `HANG`
  answers after a cycle, with no DTR/RTS involved.
- usb-drop uses this rule instead of sudo (decision: an injector that needs a password can't run unattended).

## Phase 4.4: agent behaviour for real hardware

- **Never PING a leased device.** The agent didn't know lease state, so **fleetd now sends `LeaseState`**
  (new `ConnectResponse` oneof field 2: every leased device ID of that host) after Hello and after every
  heartbeat. Level-triggered: always the full set, so a lost message is corrected 10 s later; no
  push-on-Reserve (rejected: more code paths for a ≤10 s window). The agent stores it in an
  `atomic.Bool` per device (written by the stream's receive loop, read by heartbeats). A leased device gets
  only `driver.PresenceChecker.Present` (by-id path exists); drivers without it (fake) are skipped.
  A Recover clears the flag immediately (fleetd only recovers non-leased devices).
- **Dirty tracking:** an agent `Flash` with a non-empty image sets `dirty` (before flashing: a half-written
  image is dirty too); the next Recover flashes golden first and reports step `reflash`. In memory only:
  after an agent restart the ladder still reaches reflash, because user firmware doesn't answer PING.
- **Per-step timeouts:** optional `driver.TimeoutProvider.StepTimeouts()`; `recovery.Recover` wraps every
  probe and step in its own `context.WithTimeout`. A step returning `ErrNotSupported` is skipped (Pi
  reflash). Optional interfaces (checked with a type assertion, `d.(driver.TimeoutProvider)`) keep the
  core `Driver` interface unchanged, so the fake needed no edits.
- **fleetd `--recovery-timeout`** (env `FLEETD_RECOVERY_TIMEOUT`, default 11m) so it can exceed the
  hardware agent's 20 min `command_timeout`.
- Server tests read the first message after Hello expecting a Command; they now skip LeaseState
  (`recvCommand`). Without that, `TestDispatch` hung until the 10 min test timeout.

## Phase 4.5: hardware tests

`make hwtest` (build tag `hardware`, `-p 1` because packages share the devices) runs, against
`deploy/agent.hardware.yaml`: esp32 probe x3, reboot x3, console round-trip (also proves the firmware is
line-oriented), flash golden, power-cycle; pi probe + console (login prompt on the gadget getty), reboot,
power-cycle; and the recovery campaign. All passed on 2026-12-02 (one run each, by decision).

## Phase 5: fault injection and recovery campaign

- `cmd/fleet-inject` + `internal/inject` (shared with tests). `usb-drop` resolves by-id -> ttyACMn ->
  `/sys/class/tty/ttyACMn/device` (the USB *interface*) -> parent dir (the USB *device*, which has
  `authorized`) and writes `0`. `esp-crashloop` flashes through the real esp32 driver with a throwaway
  fencing file. `pi-crash` runs `sudo -n /usr/local/sbin/fleet-crash` (`deploy/pi/fleet-crash`: sysrq `c`)
  and succeeds when SSH stops answering.
- **pi-crash not run:** the script must be root-owned in `/usr/local/sbin` (sudoers lets `fleet` run
  `fleet-*` as root, so a user-writable script would be a root hole); installing it needs the Pi's sudo
  password: `sh deploy/pi/install.sh pi-01`. Then `FLEETD_PI_CRASH=1 go test -tags hardware -run
  TestHWRecoveryCampaign/pi-crash -v ./internal/recovery`.
- Results: `docs/results/recovery-campaign.md` (esp-hang -> reboot 2.3 s, usb-drop -> powercycle 2.9 s,
  esp-crashloop -> reflash 38 s).

## Phase 6: Pi driver (`internal/driver/pi`)

- **SSH via the system binary** (`exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o",
  "ConnectTimeout=5", "pi-01", ...)`), no SSH library. The `pi-01` alias in `~/.ssh/config` holds host,
  user and key; the agent config only has `ssh_host: pi-01`.
- **Reboot** ignores the exit status of `sudo reboot` (the connection dies mid-command) unless sudo
  itself complained; success = SSH went down and came back.
- **PowerCycle** shuts down cleanly first if possible (`sudo poweroff`, wait for the gadget console to
  vanish = kernel halted, +5 s), then cuts power. A crashed kernel keeps the gadget present, so the wait
  times out and power is cut anyway.
- **6.2 Pi reflash skipped (decision, time).** Flash returns NOT_SUPPORTED; the ladder ends after
  power-cycle and an unhealthy Pi is quarantined. rpiboot isn't installed (apt was locked by
  unattended-upgrades); the USB-boot experiment and the A/B alternative are both still open.
- **Timing reality:** reboot -> SSH 2 min 54 s, power-cycle -> SSH 3 min 16 s through the driver; the
  hotspot Wi-Fi/mDNS adds ~2 min after the kernel is up.

## Finish

- `make agent-linux`: static `CGO_ENABLED=0` builds for linux/amd64 and arm64 (go.bug.st/serial is pure
  Go on Linux). `deploy/systemd/fleet-agent.service`: runs as the normal user (dialout, own ssh config),
  PATH includes `~/.local/bin` for esptool, `Restart=always`.
- **Full-stack demo on real hardware** (2026-12-02), exact commands:
```bash
make build firmware
docker run -d --name fleetd-pg -e POSTGRES_USER=fleetd -e POSTGRES_PASSWORD=fleetd \
  -e POSTGRES_DB=fleetd -p 55432:5432 postgres:17-alpine
FLEETD_DATABASE_URL='postgres://fleetd:fleetd@localhost:55432/fleetd?sslmode=disable' \
  bin/fleetd --recovery-timeout 21m                                   # terminal A
bin/fleet-agent --config deploy/agent.hardware.yaml                   # terminal B
G() { docker run --rm --network host fullstorydev/grpcurl:v1.9.3 -plaintext "$@"; }   # bash
G localhost:7070 fleetd.v1.FleetService/ListDevices          # esp-01..03, pi-01 all AVAILABLE (~1 s)
G -d '{"owner":"demo","model":"esp32-s3","ttl":"600s"}' localhost:7070 fleetd.v1.FleetService/Reserve
bin/fleet-inject esp-crashloop esp-01   # "custom firmware" (FleetService.Flash is Phase 7, so esptool)
G -d '{"lease_id":"<id>","fencing_token":"1","mark_dirty":true}' localhost:7070 fleetd.v1.FleetService/Release
#   fleetd log: "recovery finished" device esp-01 step "reflash" result AVAILABLE (~30 s)
bin/fleet-inject esp-hang esp-02
#   fleetd log: "device failed probe; recovering" then step "reboot" -> AVAILABLE (17 s after injection)
docker rm -f fleetd-pg
```

### Known gaps (end of Phase 6)
- Pi reflash (6.2) and the pi-corrupt scenario not built; pi-crash scenario not run (script install).
- One run per campaign scenario, not 3.
- FleetService Flash/Console still Phase 7, so the demo's custom firmware went on via esptool, and the
  agent's `dirty` flag is only exercised by unit tests (the release used `mark_dirty`).
- `dirty` is in memory only. LeaseState can lag a Reserve by up to one heartbeat (10 s), during which a
  just-leased device may still get one PING.
- The installed udev rule is the first version (libusb fallback); reinstall the repo copy to use sysfs.
- The Pi depends on the phone hotspot + mDNS; SSH answers ~2 min after the kernel is up.

## Metrics, Flash/Console relay, fleetctl, CI, tracing (2026-12-02, time-boxed)

- **Metrics:** `internal/telemetry` with its own `prometheus.Registry` per control plane (tests run several
  fleetd instances in one process; the global registry would panic on duplicate registration). Methods are
  nil-safe so components work with metrics off. `fleetd_devices` is refreshed from one `GROUP BY` every
  5 s and `Reset()` first so vanished label pairs disappear; `fleetd_agent_connected` is a `GaugeFunc`
  read at scrape time (can't drift). Served on its own HTTP listener (`--metrics-listen`, :9090).
  client_golang v1.23.2 (go 1.23 line).
- **Flash RPC:** checks lease + token in one join query, rejects an empty image (INVALID_ARGUMENT), marks
  `needs_reflash` *before* relaying (whatever happens, release restores golden), relays a Flash command
  via `AgentServer.Dispatch`, streams two coarse progress messages. gRPC limits raised to 16 MiB on fleetd
  (recv) and the agent (recv): an ESP32 merged image is exactly 4 MiB, just over the 4 MiB default.
- **Console relay (minimal):** fleetd validates ConsoleStart, registers a per-device output channel
  (one console per device), sends ConsoleOpen; client bytes become ConsoleData commands; agent
  ConsoleOutput messages are forwarded (dropped if the client is slow, so one console can't block the
  agent stream); ConsoleClose is always sent on exit. The agent pumps `driver.Console` reads to fleetd.
  A driver `ErrNotSupported` now maps to `NOT_SUPPORTED`.
- **fleetctl** (cobra v1.10.2): `--env-file` appends `FLEETCTL_LEASE/TOKEN/DEVICE` lines (works for
  `$GITHUB_ENV`); later commands read them from the environment. `probe-serial` re-sends PING every second
  until PONG (the firmware may still be booting after a flash).
- **CI:** `hardware-test.yml` runs only on `workflow_dispatch` and pushes to dev/main (never
  `pull_request`: a fork PR would run code on a private machine with hardware), `concurrency` serialises
  hardware runs, release is `if: always()` and `--dirty`. `ci.yml` runs lint + `go test -short -race`.
- **Runner not registered:** `gh` wasn't installed/authenticated. Downloaded `gh` 2.106.0 to
  `~/.local/bin` and actions/runner 2.338.2 to `~/actions-runner`. Remaining steps (need `gh auth login`):
  ```bash
  TOKEN=$(gh api -X POST repos/AbdullahKhalid786/fleetd/actions/runners/registration-token --jq .token)
  cd ~/actions-runner && ./config.sh --unattended --url https://github.com/AbdullahKhalid786/fleetd \
    --token "$TOKEN" --labels fleetd --name agent-laptop
  sudo ./svc.sh install && sudo ./svc.sh start
  gh workflow run hardware-test.yml --ref dev && gh run watch
  ```
  The runner needs fleetd + agent running on this host (localhost:7070).
- **Tracing:** otel v1.44.0 / otelgrpc v0.69.0 (already indirect deps). `otelgrpc.NewServerHandler()`
  gives every RPC a span; agent commands travel as messages on one long-lived stream, so the W3C context
  is injected into a new `Command.trace_context` map in `Dispatch` and extracted by the agent. Spans:
  RPCs (with lease_id/device_id), `recover` (fleetd), `agent.<Command type>`, `recovery.<step>`.
- **k3s:** manifests for Postgres (StatefulSet + PVC), fleetd (NodePort 30070 for the agent, /metrics,
  OTLP to jaeger), Prometheus (scrapes fleetd:9090), Jaeger; `deploy/k8s/Dockerfile`. **Not deployed**:
  k3s isn't installed on this host and installing needs sudo.

---

# STUDY GUIDE

## 1. Files to read, in order

Start from the domain, go down to the database, then up through the network layers.

| # | File | Role |
|---|---|---|
| 1 | `docs/spec.md` sections 4–11 | What the system must do, plus the implementation notes. |
| 2 | `internal/fleet/state.go`, `device.go`, `errors.go` | Device states, the legal transitions, and `ConsecutiveFailures`. This is the domain core. |
| 3 | `internal/store/migrations/0001_init.sql` | The schema: devices, leases, and the indexes that enforce the invariants. |
| 4 | `internal/store/store.go` | Opening the pool, `InTx`, and the `DBTX` interface. |
| 5 | `internal/store/migrate.go` | The embedded migration runner and its advisory lock. |
| 6 | `internal/store/devices.go` | Device queries. **`TransitionDevice` is the single place where state changes**, together with its side effects. |
| 7 | `internal/testdb/testdb.go` | How every DB test gets a real, fresh Postgres database. |
| 8 | `internal/scheduler/scheduler.go` | Sentinel errors, `tryReserve`, Renew, Release and `checkLease`. |
| 9 | `internal/scheduler/reserve.go` | Reserve's wait loop: subscribe, try, then `select`. |
| 10 | `internal/scheduler/listener.go` | The LISTEN connection and the fan-out to waiters through channels. |
| 11 | `internal/scheduler/reaper.go` | Expiring leases on a ticker. |
| 12 | `internal/scheduler/property_test.go` | The 10,000-operation proof: invariants and restarts. |
| 13 | `internal/server/convert.go`, `errors.go`, `fleet.go` | The FleetService gRPC layer. |
| 14 | `internal/driver/driver.go`, `fake/fake.go`, `internal/recovery/recovery.go` | The Phase 0 pieces the agent uses. |
| 15 | `internal/agent/config.go`, `drivers.go`, `fencing.go` | Agent config, the driver registry and persistent fencing. |
| 16 | `internal/agent/agent.go` | The agent runtime: session, heartbeats, command execution and reconnect. |
| 17 | `internal/server/agent.go` | fleetd's side of the stream: registry, Hello and Heartbeat handling, Dispatch. |
| 18 | `internal/reconcile/recoverer.go`, `reconciler.go` | The two level-triggered control loops. |
| 19 | `internal/controlplane/controlplane.go` | How everything is wired together, and the shutdown order. |
| 20 | `cmd/fleetd/main.go`, `cmd/fleet-agent/main.go` | Flags, environment variables, signals and `--dev-seed`. |
| 21 | `test/e2e/e2e_test.go` | Whole-system scenarios. Read these as executable documentation. |

## 2. Go concepts used, and where

| Concept | C++/Python analogy | Where |
|---|---|---|
| **Goroutine** (`go f()`) | A very cheap thread, scheduled by the Go runtime | `server/agent.go` Connect (the receive loop); `controlplane.go` (`go grpc.Serve`); `agent.go` (`a.commands.Go`) |
| **Channel**, unbuffered vs buffered | A thread-safe queue (`queue.Queue(maxsize=1)`) | `listener.go` (`make(chan struct{}, 1)` per waiter); `server/agent.go` (`pending` result chans, `recvErr`) |
| **Closing a channel as a broadcast** | `threading.Event.set()` | `server/agent.go` (`close(sess.done)` wakes every Dispatch; `close(h.session.replaced)`) |
| **`select`** | `poll`/`epoll` over channels; `asyncio.wait(FIRST_COMPLETED)` | `reserve.go` reserveOrWait (ctx / wake-up / poll timer); `reaper.go`; `server/agent.go` Dispatch and Connect; `agent.go` backoff |
| **Non-blocking send** (`select` with `default`) | `queue.put_nowait` and ignoring `Full` | `listener.go` broadcast; `server/agent.go` deliver |
| **`sync.Mutex`** | `std::mutex` / `threading.Lock` | `fake.go`, `listener.go` (the waiter set), `fencing.go`, `server/agent.go` (registry, `sendMu`) |
| **`Mutex.TryLock`** | `std::mutex::try_lock` | `agent.go` probeAll (skip a busy device) |
| **`sync.WaitGroup` and `wg.Go`** (Go 1.25) | Joining a set of threads | `controlplane.go` Run; `recoverer.go`; `agent.go` (`commands`); `property_test.go` |
| **`sync.Once`** | `std::call_once` | `listener.go` (the ready channel); `server/agent.go` Shutdown |
| **`sync/atomic` types** | `std::atomic<T>` | `testdb.go` (`atomic.Int64`); `property_test.go` (`atomic.Pointer[instance]`, the op counter) |
| **`context.Context`**: WithCancel, WithTimeout, WithoutCancel | A cancellation token plus a deadline, passed down explicitly | Everywhere. Notably `controlplane.go` (bgCtx is detached from ctx so loops outlive draining RPCs), `migrate.go` (unlock with `WithoutCancel`), `agent.go` (commands use the agent's ctx, not the stream's) |
| **`signal.NotifyContext`** | A SIGINT/SIGTERM handler that sets a flag | `cmd/fleetd/main.go`, `cmd/fleet-agent/main.go` |
| **`defer`** and its LIFO order | RAII / `finally` | `defer tx.Rollback(ctx)` after Commit (a no-op then) in `store.go`. `agent.go` runSession: `defer wg.Wait()` then `defer cancel()`, so cancel runs first |
| **`//go:embed`** | Resources compiled into the binary (`xxd -i`) | `store/migrate.go` |
| **Generics** | Templates | `grpc.BidiStreamingServer[Req, Resp]`; `pgx.CollectRows` with `pgx.RowTo[string]`; `atomic.Pointer[T]`; `slices.Clone` |
| **Implicit interfaces**, "accept interfaces, return structs" | Duck typing, checked at compile time | `store.DBTX`; `reconcile.Dispatcher`, `Reporter` and `LeaseExpirer` (defined by the consumer); `driver.Driver` |
| **Compile-time interface check** (`var _ I = (*T)(nil)`) | A `static_assert` | `server/fleet.go`, `server/agent.go`, `fake.go` |
| **Struct embedding** and field promotion | Composition that looks like inheritance | `store.Device` embeds `fleet.Device` (so `d.Transition(to)` works on a store row); FleetServer and AgentServer embed `Unimplemented...Server` |
| **Method values and closures** | Bound methods, lambdas | `recovery.go` (the steps table); every `wg.Go(func(){...})` closure capturing a per-iteration loop variable (Go 1.22+) |
| **Type switch** | `std::visit` / `match` | `agent.go` execute (`cmd.GetAction().(type)`); `server/agent.go` handle (`msg.GetMsg().(type)`) |
| **Errors**: `%w`, multiple `%w`, `errors.Is`/`As`, sentinels | Exception hierarchies, without the throwing | `scheduler.go` (sentinels, `leaseLookupErr` with `*pgconn.PgError` and code 22P02); `reserve.go` (`"%w: %w"`); `server/errors.go` (mapping errors to codes) |
| **A map as a set** (`map[K]struct{}`) | `set()` | `listener.go` waiters |
| **`time.Ticker` vs `time.NewTimer` / `time.After`** | Periodic vs one-shot timers | `reaper.go`, `recoverer.go`, `reconciler.go` (Ticker); `reserve.go` (Timer, stopped with defer) |
| **`min` / `max` built-ins** (Go 1.21) | `std::min` | `listener.go` and `agent.go` backoff |
| **Testing tools**: TestMain, `t.Cleanup`, `t.Helper`, `testing.Short`, table tests, `-race` | pytest fixtures and parametrize | `testdb.Main`, every `_test.go` file |
| **Atomic file replace** (CreateTemp, Sync, Rename) | Write to tmp then `os.replace` | `agent/fencing.go` save |

## 3. Request flows

### Reserve (`fleetctl reserve` / grpcurl -> lease)

1. **Request arrives:** a gRPC request reaches **`server.FleetServer.Reserve`** (`internal/server/fleet.go`).
   `reserveFromProto` (`convert.go`) turns the proto into a `scheduler.ReserveRequest`; a nil TTL becomes 0, meaning the default.
2. **Validation:** **`Scheduler.Reserve`** (`reserve.go`) checks that an owner is set and the TTL is in range. Otherwise it returns `ErrInvalidArgument`.
3. **Retry loop:** Reserve then calls `reserveOrWait` in a loop:
   1. **`listener.Subscribe()`** registers a buffered wake-up channel. This happens *before* trying, so no wake-up can be lost.
   2. **`tryReserve`** (`scheduler.go`) runs in one transaction (`store.InTx`):
      1. `SELECT id ... WHERE state='AVAILABLE' AND model/labels match ORDER BY last_used_at NULLS FIRST, id LIMIT 1 FOR UPDATE SKIP LOCKED`.
      2. **`store.TransitionDevice(AVAILABLE -> LEASED)`** (`devices.go`) locks the row, checks it is still AVAILABLE, and validates the move with `fleet.Device.Transition`. It then sets `fencing_token + 1`, `last_used_at`, and writes the device row.
      3. `INSERT INTO leases ...` with `created_at = ts` and `expires_at = ts + ttl`, where `ts = clock_timestamp()` is read once. It returns the lease ID.
      4. COMMIT.
   3. **If nothing matched** (`ErrNoDevice`), it `select`s on `ctx.Done()`, the wake-up channel, or a 2 s poll timer:
      - a wake-up or the timer firing means retry;
      - `ctx.Done()` returns `ErrNoDevice` wrapped together with the context error.
4. **Wake-ups:** these come from `Listener.listenOnce` (`listener.go`). `WaitForNotification` returns when another transaction that ran `pg_notify('device_available', id)` commits. `broadcast()` then does a non-blocking send to every waiter's channel.
5. **Response:** the handler converts the lease with `leaseToProto`. Errors go through `toStatus` (`server/errors.go`): `ErrNoDevice` becomes RESOURCE_EXHAUSTED, `ErrInvalidArgument` becomes INVALID_ARGUMENT, and so on.

### A recovery (dirty Release -> device AVAILABLE again)

1. **Release:** **`Scheduler.Release`** (`scheduler.go`) runs one transaction:
   1. Read the lease's device ID, then lock the device first.
   2. `checkLease`: the lease is still active and the token matches.
   3. `MarkNeedsReflash`.
   4. `TransitionDevice(LEASED -> RECOVERING)`: ends the lease and sets token + 1.
   5. COMMIT.
2. **Scan:** within about 1 s, **`Recoverer.RunOnce`** (`reconcile/recoverer.go`) lists RECOVERING devices. It skips devices whose agent isn't `Connected` and devices already in flight (`claim`), then starts `recover(d)` in a goroutine.
3. **Command:** `recover` builds `Command{device_id, fencing_token: d.FencingToken (the new one), Recover{reflash: true}}` and calls **`AgentServer.Dispatch`** (`server/agent.go`). Dispatch:
   1. assigns a random `command_id`;
   2. registers `pending[id] = chan` (buffer 1);
   3. calls `sess.send` under `sendMu`;
   4. `select`s on the result, `ctx` (11 min) or `sess.done`.
4. **On the agent** (`internal/agent/agent.go`):
   1. `runSession`'s Recv loop gets the Command and starts `handleCommand` on the agent's lifetime context.
   2. **`execute`** locks the device mutex, then calls **`fencing.Admit(id, token)`**. Admit persists the new highest token to disk before anything runs; a lower token would be refused with STALE_TOKEN.
   3. `recover` calls `Flash(ctx, id, nil)` (nil means the local golden image), then **`recovery.Recover`**: probe, then reboot / powercycle / reflash until a probe passes.
   4. The agent builds `CommandResult{OK, recovery_step: "none" | "reboot" | ...}`, and `sendCurrent` sends it on whatever stream is current.
5. **Back in fleetd:** Connect's receive goroutine gets the result, `handle` calls `sess.deliver`, which finds the pending channel and sends the result. Dispatch returns.
6. **State change:** the Recoverer maps OK to AVAILABLE and calls **`store.Move(RECOVERING -> AVAILABLE)`**. That runs `TransitionDevice`, which clears `needs_reflash` and runs `pg_notify`; then COMMIT. The Listener wakes waiting Reserves, which retry and can now lease the device.
   - FAILED would have meant QUARANTINED, with `ConsecutiveFailures` + 1.
   - UNKNOWN_DEVICE would have meant OFFLINE.
   - An error leaves the device RECOVERING; the next pass retries.

## 4. Interview questions (with short answers)

1. **How do you guarantee one device is never leased twice?** Three layers:
   - `FOR UPDATE SKIP LOCKED` in Reserve, so two transactions can't pick the same row;
   - the state check in `TransitionDevice` (it must still be AVAILABLE);
   - a partial unique index on `leases(device_id) WHERE released_at IS NULL`, so the database itself refuses a second active lease.

   The property test checks all of this under concurrency and crashes.
2. **Why SKIP LOCKED instead of plain FOR UPDATE?** Plain FOR UPDATE makes concurrent Reserves queue on the same "best" row and then find it taken. SKIP LOCKED lets each transaction take the next free row immediately, which gives better throughput and no convoy.
3. **What is a fencing token and why does the agent check it, not just fleetd?** It's a number that only ever goes up, attached to each lease. fleetd can only reject what it sees, but a paused or partitioned old holder's command could be already in flight. The agent sits next to the hardware, remembers the highest token it has seen per device, and drops anything lower. That's the last line of defence.
4. **Why increment the token when a device leaves LEASED too?** So the recovery commands after a release carry a token above the old lease's. Once the agent has seen one of them, the old holder's token is stale for *everything*, not just for lease RPCs.
5. **Why persist the agent's fencing map, and why before running the command?** Otherwise an agent restart resets every fence to 0 and a stale command would be accepted. Persisting first means the fence can never be behind an action that already happened.
6. **How do you write that file safely?** Write a temp file in the same directory, fsync, rename over the original. Rename is atomic on POSIX, so a crash leaves either the old file or the new one.
7. **How does Reserve wait without polling the database?** Postgres LISTEN/NOTIFY. The transaction that makes a device AVAILABLE runs `pg_notify`, which is delivered only on commit. One listener connection fans out to waiting Reserves through per-waiter channels. A 2 s poll remains as a safety net for notifications missed during a reconnect.
8. **What is a lost wake-up, and how do you avoid it?** A wake-up that arrives between "I checked and found nothing" and "I started waiting". Reserve subscribes *before* checking, and each channel has a buffer of 1, so a wake-up is kept until it is read.
9. **Why is the listener a separate connection, not one from the pool?** A LISTEN belongs to a connection. A pooled connection would either leak the LISTEN to the next borrower or hold a pool slot forever.
10. **What does "level-triggered" mean for your reconciler?** Each pass compares the *current* desired state with the *current* actual state, and doesn't depend on having seen events. Missed events, crashes and restarts are corrected on the next pass. The opposite, edge-triggered, breaks if one event is lost.
11. **Why does recovery run on the agent but state changes happen in fleetd?** The ladder can take minutes and must survive network blips, so it runs next to the device. But Postgres is the only source of truth, so only fleetd moves states, and it guards each move on the state its decision was based on.
12. **How do you avoid deadlocks between transactions?** A fixed lock order: device row, then lease row. Release reads the lease's device ID without a lock, locks the device, then locks and checks the lease. The reaper locks devices in sorted order.
13. **How is the gRPC request/response correlated over one bidi stream?** Each command gets a random `command_id`. fleetd keeps `pending[command_id] = chan` with a buffer of 1, the receive loop delivers results by ID, and Dispatch waits on that channel, its context, or the stream's `done` channel. The pending entry is removed with `defer`.
14. **Why `close(sess.done)` instead of sending on it?** Closing a channel makes every current and future receive return immediately, so it's a broadcast to all waiting Dispatch calls. A send wakes exactly one receiver.
15. **Why can't two goroutines call `stream.Send` at once, and what do you do?** gRPC streams aren't safe for concurrent Sends, though one Send concurrent with one Recv is fine. Heartbeats and command results both send, so `send` holds a mutex.
16. **How does fleetd shut down gracefully?**
    1. SIGTERM cancels ctx.
    2. `Agents.Shutdown()` ends the endless agent streams.
    3. `GracefulStop` drains in-flight RPCs, falling back to `Stop` after 10 s.
    4. The background loops are cancelled and joined with `wg.Wait()`.
    5. The pool is closed.

    The loops run on a context detached from the request context, so they keep working while RPCs drain.
17. **What does your property test prove, and what doesn't it?** It proves, under 50 goroutines, real Postgres and 4 crash-restarts:
    - no device ever has two active leases;
    - LEASED if and only if there's an active lease;
    - no stale token is accepted;
    - per-device leases never overlap and tokens strictly increase.

    It doesn't prove anything about real network partitions (those use the in-process stream) or real hardware timing.
18. **How did the property test initially mislead you?** Its first version "passed" while 8,434 of the operations failed: stopped instances were being reused, and the connection pool was starved. That's why it prints per-outcome counts. A safety test where nothing actually happens proves nothing.
19. **Why are new or reappearing devices put in RECOVERING, not AVAILABLE?** Nobody knows what's on them: a previous user's firmware, or a half-finished flash. Recovery probes them, and reflashes if needed, before anyone can lease them.
20. **How are DB tests isolated without mocks?** One testcontainers Postgres per test binary (started in TestMain), and a fresh `CREATE DATABASE` per test, migrated, then dropped in `t.Cleanup`. The tests are real SQL against a real server and about as fast as a shared database.

## 5. Manual demo script

Run each in its own terminal from the repo root, and check each step's output before the next.

```bash
# 0. Build
make build

# 1. Postgres (any Postgres 13+ works; the port is arbitrary)
docker run -d --name fleetd-pg -e POSTGRES_USER=fleetd -e POSTGRES_PASSWORD=fleetd \
  -e POSTGRES_DB=fleetd -p 55432:5432 postgres:17-alpine

# 2. fleetd (terminal A); migrations run automatically at startup
export FLEETD_DATABASE_URL='postgres://fleetd:fleetd@localhost:55432/fleetd?sslmode=disable'
bin/fleetd                      # listens on :7070; JSON logs on stderr

# 3. An agent with two fake devices (terminal B)
bin/fleet-agent --config deploy/fleet-agent.example.yaml
#    fleetd logs: "agent connected", "new device registered" x2, "recovery finished" x2

# 4. Talk to fleetd with grpcurl (terminal C). The Docker image avoids installing anything.
G="docker run --rm --network host fullstorydev/grpcurl:v1.9.3 -plaintext"
$G localhost:7070 list
$G localhost:7070 fleetd.v1.FleetService/ListDevices         # both DEVICE_STATE_AVAILABLE

# 5. Lease a device (note leaseId and fencingToken)
$G -d '{"owner":"me","labels":{"rack":"demo"},"ttl":"600s"}' localhost:7070 fleetd.v1.FleetService/Reserve

# 6. Renew it (int64 values are strings in proto JSON)
$G -d '{"lease_id":"<leaseId>","fencing_token":"<token>","ttl":"900s"}' localhost:7070 fleetd.v1.FleetService/Renew

# 7. Release with mark_dirty: watch fleetd's log for "recovery finished" and the device return to AVAILABLE
$G -d '{"lease_id":"<leaseId>","fencing_token":"<token>","mark_dirty":true}' localhost:7070 fleetd.v1.FleetService/Release

# 8. Fencing at the API: the same call again is rejected (FailedPrecondition)
$G -d '{"lease_id":"<leaseId>","fencing_token":"<token>"}' localhost:7070 fleetd.v1.FleetService/Renew

# 9. Look inside the database: each lease cycle moved the token by 2
docker exec fleetd-pg psql -U fleetd -c "select id,state,fencing_token from devices"
docker exec fleetd-pg psql -U fleetd -c "select device_id,fencing_token,created_at,released_at from leases"
cat /tmp/fleet-agent-fencing.json         # the agent's persisted fence

# 10. Waiting Reserve: lease both devices, then a third Reserve blocks until one is released
$G -d '{"owner":"a"}' localhost:7070 fleetd.v1.FleetService/Reserve
$G -d '{"owner":"b"}' localhost:7070 fleetd.v1.FleetService/Reserve
$G -max-time 30 -d '{"owner":"c"}' localhost:7070 fleetd.v1.FleetService/Reserve   # waits...
#    ...meanwhile, in another terminal, Release one of the first two: the waiting call returns.
#    With nothing released it ends after 30 s (the -max-time deadline) with ResourceExhausted.

# 11. Agent failure: Ctrl-C the agent. After 60 s (the silence timeout) the reconciler marks
#     its devices DEVICE_STATE_OFFLINE, and a leased one loses its lease.
#     Restart the agent: OFFLINE -> RECOVERING -> AVAILABLE.

# 12. Lease expiry: Reserve with "ttl":"5s" and wait about 40 s (TTL + 30 s grace + up to 5 s reaper).
#     The lease is reaped and the device is recovered.

# 13. One-command variant: fleetd plus an in-process agent with 3 fake devices
bin/fleetd --dev-seed

# 14. The automated proofs
make property                   # 10,000-op property test with restarts (prints a summary)
go test -race -v ./test/e2e     # whole-system scenarios (E2E_LOG=1 for logs)

# Cleanup
docker rm -f fleetd-pg
```

## 6. Phases 4–6: files in reading order

| # | File | Role |
|---|---|---|
| 1 | `docs/hardware.md` | What is plugged in where, and every measured timing. |
| 2 | `firmware/golden/golden.ino`, `firmware/crashloop/crashloop.ino` | The device side of the protocol, and the fault image. |
| 3 | `internal/driver/driver.go` | The interface plus the optional `PresenceChecker` / `TimeoutProvider`. |
| 4 | `internal/driver/hub/hub.go` | uhubctl wrapper and `WaitPath`. |
| 5 | `internal/driver/esp32/serial.go`, `esp32.go` | Serial lines, the reset pulse, esptool, power-cycle. |
| 6 | `internal/driver/pi/pi.go` | SSH via os/exec, clean power-cycle, gadget console. |
| 7 | `internal/recovery/recovery.go` | The ladder with per-step timeouts. |
| 8 | `internal/agent/agent.go` (`health`, `applyLeaseState`, `recover`) and `drivers.go` | Lease-aware probing, dirty reflash, driver construction. |
| 9 | `internal/server/agent.go` (`sendLeaseState`) | fleetd telling agents what is leased. |
| 10 | `cmd/fleet-inject`, `internal/inject` | Fault injection. |
| 11 | `internal/recovery/hw_test.go`, `docs/results/recovery-campaign.md` | The campaign and its results. |

## 7. Hardware concepts, simply

- **Serial port / UART:** two wires carrying bytes one bit at a time at an agreed speed (115200 baud). The
  ESP32's UART goes through a **USB-UART bridge chip** (CH343 here) that shows up on Linux as
  `/dev/ttyACMn`. Nothing in the protocol marks message boundaries, which is why the firmware uses lines.
- **/dev/serial/by-id:** udev creates a symlink per device named after its USB serial number. `ttyACM0`
  is just "the first one plugged in" and changes after a power-cycle; the by-id name doesn't.
- **DTR / RTS:** two spare "modem control" output lines of the serial port. The DevKitC wires them through
  two transistors to the chip's **EN** (reset) and **IO0** (boot mode) pins. RTS asserted with DTR not
  asserted pulls EN low = chip held in reset; releasing it boots normally. Both asserted = no effect (the
  circuit only acts when they differ), which is why opening the port with both lines off doesn't reset.
  esptool uses the other combination (IO0 low during reset) to enter the ROM download mode.
- **Glitch byte:** while EN toggles, the TX line floats briefly and the receiver decodes junk (`0x80`).
  Robust parsers ignore non-printable bytes.
- **esptool / merged image:** esptool talks to the chip's ROM bootloader over the same serial port. A
  merged image contains bootloader + partition table + app at their offsets, so one write at `0x0` does it.
- **uhubctl / per-port power switching (ppps):** USB hubs may switch VBUS per port. uhubctl asks the hub
  (USB control request, or Linux's sysfs `.../3-4-port1/disable`) to turn a port off and on: a real power cut.
- **USB enumeration:** after power-on the host resets the device, reads its descriptors, assigns an
  address, binds a driver (cdc_acm), and udev creates `/dev/ttyACMn` and the by-id link (~0.4 s here).
- **sysfs `authorized`:** writing `0` makes the kernel unbind and forget a USB device as if unplugged,
  while it stays powered. Only re-enumeration (power-cycle) brings it back: a realistic "USB drop".
- **udev rules:** run as root when devices appear; used here to give the `dialout` group access, so the
  agent doesn't need root. Match keys: `ATTR` = this device, `ATTRS` = this device or any parent.
- **USB gadget (g_serial):** the Pi Zero's USB port can act as a *device*; `g_serial` makes the Pi look
  like a USB serial adapter to the host, so the agent gets a console that works without network.
- **SSH as a health check:** `ssh host true` proves network, sshd, login and a process start all work,
  i.e. the OS is usable; ping only proves the kernel answers ICMP. BatchMode=yes means "fail instead of
  prompting for a password"; ConnectTimeout bounds a dead host.
- **sudoers NOPASSWD + root-owned scripts:** the agent may run exactly `reboot`, `poweroff` and
  `/usr/local/sbin/fleet-*` as root. Those scripts must be root-owned, or the fleet user could edit them and
  become root.
- **sysrq `c`:** writing `c` to `/proc/sysrq-trigger` makes the kernel panic on purpose; with no
  `panic=` timeout it never reboots, so only a power-cycle helps.

## 8. The recovery flow on real hardware (esp-hang on an AVAILABLE board)

1. `fleet-inject esp-hang esp-02` writes `\nHANG\n`; the firmware prints `HANGING` and spins.
2. Next heartbeat (≤10 s): `Agent.probeAll` -> `health` (not leased) -> `esp32.Driver.Probe`: acquire the
   semaphore, open the port (DTR/RTS off), write `\nPING\n`, `waitLine` sees no PONG in 2 s -> `ErrNoResponse`.
3. Heartbeat says unhealthy -> fleetd `handleHeartbeat` moves AVAILABLE -> RECOVERING.
4. Within 1 s the `Recoverer` dispatches `Recover{reflash:false}` with the device's current token.
5. Agent `execute` -> fencing check -> `recover` (not dirty) -> `recovery.Recover`: probe (5 s limit)
   fails -> `Reboot` (5 s limit): DTR false, RTS true 100 ms, RTS false, wait for `READY` -> probe -> PONG.
6. Result OK, step `reboot` -> fleetd moves RECOVERING -> AVAILABLE and NOTIFYs waiting Reserves.

Crashloop takes the same path but reboot and power-cycle probes fail, so the ladder reaches `Flash(nil)`
= esptool with the model's golden image (90 s limit). A USB drop fails reboot (port missing), and the
power-cycle re-enumerates the device.

## 9. More interview questions (Phases 4–6)

1. **Why open the serial port per operation?** esptool needs exclusive access to the same port; per-op
   open (~40 ms) avoids handing a long-lived port back and forth.
2. **Why a channel as a per-device lock instead of sync.Mutex?** Acquiring must give up when the context
   ends (a probe shouldn't wait behind a 27 s flash forever); `Mutex.Lock` can't be cancelled, a `select`
   on a 1-slot channel and `ctx.Done()` can.
3. **How do you reset an ESP32 from the host?** Pulse RTS with DTR de-asserted: the auto-reset circuit
   pulls EN low; release it and the chip boots normally and prints READY.
4. **Why didn't READY match at first?** A glitch byte (`0x80`) arrived in front of it during reset;
   comparing only printable ASCII fixed it. Found on hardware, then turned into a unit test.
5. **Why is a missing by-id path "not responding" and not "unknown device"?** UNKNOWN_DEVICE makes fleetd
   mark the device OFFLINE and recovery stop; a USB drop is exactly what power-cycle fixes.
6. **Why does PowerCycle wait for PONG rather than READY?** The chip boots as soon as power returns,
   usually before the USB bridge has enumerated, so READY is printed before the port can be opened.
7. **What did `cmd.WaitDelay` fix?** `CommandContext` kills the process on timeout, but `Wait` also waits
   for its output pipes; a child holding them kept a "timed-out" flash running. WaitDelay bounds that.
8. **How does the agent avoid PINGing a device someone is using?** fleetd sends LeaseState (full set of
   leased IDs) after every heartbeat; for leased devices the agent only checks the by-id path exists.
9. **Why send the full set rather than lease/unlease events?** Level-triggered: a lost message is fixed
   by the next one; events would need exactly-once delivery and replay after reconnect.
10. **Why per-step timeouts?** Without them a hung reboot could consume the whole 20-minute command
    budget and the ladder would never reach power-cycle or reflash.
11. **How do you test a timeout path without hardware?** A fake driver whose Reboot blocks until ctx ends,
    plus a 50 ms step timeout; assert the ladder escalates to power-cycle quickly.
12. **How is a USB drop injected without unplugging?** Write `0` to the device's sysfs `authorized`; the
    kernel disconnects it but it stays powered, so only re-enumeration (power-cycle) brings it back.
13. **Why does the agent not run as root?** Least privilege: udev rules grant the dialout group exactly
    the serial ports, hub port power and `authorized` files it needs.
14. **Why are the Pi scripts root-owned in /usr/local/sbin?** sudoers lets `fleet` run them as root
    without a password; if `fleet` could edit them, that would be a root shell.
15. **Why do Pi timeouts dominate the design?** SSH returns ~3 min after a reboot (Wi-Fi + mDNS); the
    worst-case ladder is ~14 min, so the agent command timeout became 20 min and fleetd's 21 min (fleetd's
    must exceed the agent's so the agent reports first).

## 10. Results

See `docs/results/recovery-campaign.md`: esp-hang -> reboot (2.3 s), usb-drop -> powercycle (2.9 s),
esp-crashloop -> reflash (38 s); full-stack demo: dirty release -> reflash, injected hang on an AVAILABLE
board recovered automatically in 17 s. Pi: reboot 2 min 54 s, power-cycle 3 min 16 s (driver tests).
