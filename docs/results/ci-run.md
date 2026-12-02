# CI runs

| Workflow | Commit | Result | Run |
|---|---|---|---|
| `ci.yml` (ubuntu-latest: `make lint`, `go test -short -race ./...`) | 5527629 | success | https://github.com/AbdullahKhalid786/fleetd/actions/runs/46869516889 |
| `ci.yml` | a5dd73b (latest code: metrics, Flash/Console, fleetctl, tracing) | success | https://github.com/AbdullahKhalid786/fleetd/actions/runs/46870192402 |
| `hardware-test.yml` (self-hosted, label `fleetd`) | 5527629, a5dd73b, 1b91d56 | **queued — no runner registered yet** | https://github.com/AbdullahKhalid786/fleetd/actions/runs/46869516697 |

**No green hardware run yet.** The runner needs a GitHub API token to register, and the agent host has
no GitHub login (`gh auth login` was never run here). `gh` and the actions runner are downloaded; the
remaining commands are in docs/build-log.md ("Runner not registered"). The same flow the workflow runs
(`fleetctl reserve -> flash golden -> probe-serial -> release`) was run by hand on this host and passed:
4 MiB flash in 27 s, PONG over the relayed console.
