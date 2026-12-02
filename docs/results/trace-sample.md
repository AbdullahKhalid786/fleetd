# Trace sample (OpenTelemetry -> Jaeger)

Real hardware, 2026-12-02: Jaeger all-in-one 1.62 in Docker (`COLLECTOR_OTLP_ENABLED=true`, OTLP/gRPC
on :4317, UI on :16686); `fleetd --otlp-endpoint localhost:4317` and
`fleet-agent --otlp-endpoint localhost:4317`. One `fleetctl reserve -> flash -> release` of esp-03.

| Trace ID | Spans (service: operation, duration, attributes) |
|---|---|
| `d569b8f0ff43772edf87ca060af302c9` | **fleetd**: `fleetd.v1.FleetService/Flash` 27.16 s {lease_id 587aef0d-…, device_id esp-03} -> child **fleet-agent**: `agent.*fleetdv1.Command_Flash` 27.14 s {device_id esp-03, fencing_token 1} |
| `befe48a5c0d18d5d9caee1dabd2995fe` | **fleetd**: `recover` 27.17 s {device_id esp-03, reflash true} -> child **fleet-agent**: `agent.*fleetdv1.Command_Recover` 27.15 s (the golden reflash after the dirty release) |
| `fa8445aa417f74c435cba022f9b14512` | **fleetd**: `fleetd.v1.FleetService/Reserve` {lease_id, device_id esp-03} |
| `cad1a7b5d10f2595f250cbf511c374e0` | **fleetd**: `fleetd.v1.FleetService/Release` {lease_id} |

How the agent joins fleetd's trace: RPC spans come from `otelgrpc.NewServerHandler()`. A command to the
agent is a message on the long-lived Connect stream, not its own RPC, so `AgentServer.Dispatch` injects
the W3C trace context into the new `Command.trace_context` map and the agent extracts it before
starting its span. Recovery ladder steps get `recovery.<step>` child spans; the up-front golden reflash
gets `recovery.reflash` (added after this sample was taken, so it is not in the trace above).

Gaps: Reserve, Flash and Release are separate traces, not one trace per lease (fleetctl starts no
root span, and a lease ID is not a trace ID); the recover trace is not linked to the lease's traces.
