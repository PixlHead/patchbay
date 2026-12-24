# M0 database checks

As of 23 December 2026, on branch `m0-db-checks`. This covers the port of `spec/checks/db_test.py` only, so M0 is not finished.

## What was built

All 202 checks in `db_test.py` are now Go subtests with the same names, in `core/internal/db`. They call the generated functions as `wf_engine`, and run with `make test` and in CI.

| File | What it covers |
| --- | --- |
| `checks_queue_test.go` | Claiming, fencing, the reaper, retries, time limits, wake-ups, speed with 300,000 old steps |
| `checks_flow_test.go` | Constraints, approvals, advancing a scope, fan-in, timers, schedules, concurrency, cancelling, agents, pings |
| `checks_log_test.go` | The append-only log, its monthly partitions, pruning |
| `scenario_test.go` | What they share |

Each scenario has a database of its own, so they run in parallel. The speed test runs alone, because it measures time.

## Checks

| Check | Result |
| --- | --- |
| The original `db_test.py`, in a throwaway Postgres 16.16 container | 202 pass. This includes the approved change to `AgentUsage` |
| The Go port on Postgres 16.16 | 202 pass |
| Names in the port against names in the original | The same, apart from one that has measured times in it |
| `make generate-check`, `make vet`, `make test` | Pass |
| Two sessions at once on one server, race detector on, 3 rounds each | Pass. In an earlier run of the same kind they used at most 30 of 100 connections |
| Ten deliberate breaks to the SQL, in a scratch copy | All caught by the checks that should catch them |
| CI on GitHub | **Not run.** The branch has not been pushed |

This also completes the M0 "Done when" item on `events`: `TestAppendOnly` shows that `wf_engine` cannot update, delete or truncate it.

## Where the port differs from the original

Three checks are stricter, because the original could pass without testing its claim:

- **"nor given retries afterwards"** ran before any unsafe step existed. The port has one to refuse.
- **"approval with neither policy nor flow as its reason refused"** used a step that already had a request, which is refused for another reason. The port uses a new step.
- **"a disabled workflow's schedules do not fire"** now first checks that the schedule was due.

"engine role cannot read or change a partition directly" now also tries to read; the original only tried to change.

## Not done

- The port of `validate_spec.py`, and the schema checks in CI.
- Nothing under `spec/` was changed. `db_test.py` is still there.
- `docs/STATUS.md`. The four questions in [m0-scaffold.md](m0-scaffold.md) are still open.

No new dependencies.

## Good to know

- Write new database tests with `scenario(t, func(e *env) { ... })`. `must` stops the scenario on an error, `maybe` turns "no row" into nil, and `e.check` records a named check.
- Stopping the test program by force leaves its databases on the server. `make db-reset` clears them, along with the development database.
