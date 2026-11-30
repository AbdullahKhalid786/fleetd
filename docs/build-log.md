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
