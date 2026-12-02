# Fleetd: instructions for Claude Code

Design, scope and phases: `docs/spec.md`. Its "Scope cuts" section overrides anything else.
Module path: `github.com/AbdullahKhalid786/fleetd`

## Who I am and how to work with me
I'm learning Go while building this (background: C++ and Python). I must be able to explain every
line of this project in a job interview, so understanding matters more than speed.

- Work on **one phase or step at a time**, only what I ask for.
- **Before writing code**, explain the design in plain words (what, why, alternatives you rejected)
  and wait for my OK.
- **After writing code**, summarise: what each new or changed file does, the key decisions, anything
  subtle, and what could break it.
- When you use a Go feature I may not know (goroutines, channels, select, context, generics,
  closures, embedding, defer, etc.), explain it briefly in C++/Python terms the first time.
- Keep code simple and idiomatic. **No new libraries, frameworks or components without asking.**
  Approved libraries: grpc, protobuf, pgx, cobra, prometheus client_golang, OpenTelemetry,
  go.bug.st/serial, testcontainers-go, gopkg.in/yaml.v3.
- Prefer the standard library. No clever abstractions, no premature generality.

## Code rules
- Every hardware operation takes `context.Context` first and respects cancellation/timeouts.
- Wrap errors with context using `fmt.Errorf("...: %w", err)`; use sentinel errors and `errors.Is`.
- Never panic for runtime failures; return errors.
- Table-driven tests alongside code; use the fake driver for anything not needing hardware.
- Generated code in `gen/` is never edited by hand; change the protos and run `make proto`.
- Device identity uses `/dev/serial/by-id/` paths, never `/dev/ttyACM*`.

## Definition of done for any task
1. `make lint` and `make test` pass (tests run with `-race`).
2. You've summarised the change as described above.
3. You've listed any open questions or shortcuts taken.

## Things I write myself (don't write these)
- `docs/design.md`: my own-words explanation of the system, updated each phase.
- `docs/postmortems/*`: written by me from failure-injection results.
