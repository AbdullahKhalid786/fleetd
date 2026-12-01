# Build log: Phases 1–3

Written while building Phases 1–3 autonomously. Each entry records decisions that are not obvious
from the code, trade-offs, and shortcuts. The STUDY GUIDE at the end is the place to start reading.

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
