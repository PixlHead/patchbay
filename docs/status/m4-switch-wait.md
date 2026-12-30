# M4 session 2: `switch`, `wait` and the clock

As of 30 December 2026, on branch `claude/zealous-allen-n3en8o`, from `master` at `7d76791`, which has pull request 28. This is session 2 of the three in [the design of M4](../design/m4-containers.md#the-sessions). **All three items on its "Done when" list pass.** Nothing under `spec/` changed, and there is no new dependency.

## What was built

- **`switch` and `wait` in `core/run`,** at any depth and in `on_failure`. `engine run` still refuses the other types, `require_approval` and `concurrency`, and now also finds them inside containers.
- **Going up:** when a scope ends, the same transaction goes on with its container, and then with the scope around that.
- **Closing:** when a container ends early, everything open inside it is closed. The transaction begins again with `LockRun` for this, also in the reaper.
- **Results for closed scopes:** a step that was still running finishes, and what comes after its container waits for it.
- **The error of a container** has the code and message of the step at the bottom, and its path in `step`. `run.failed_step` and the ping name that step too.
- **The clock,** a third loop in `core/upkeep`. It looks every second, and at once again while there is work.
- **Time limits of containers.** One without a `timeout` has none: `defaults.timeout` is for nodes only.
- **`too_many_items` and `exhausted`** are reserved in the `sdk` already, for session 3.

## "Done when"

| Item | Test | Result |
| --- | --- | --- |
| The sequences of the two come out exactly, with a test that plays the worker | `TestEventsOfAWait`, `TestEventsOfASwitch`. The note shows the failure beside a container, the time limit, three deep and the cancel with a `foreach`. The other four `TestEventsOf...` in `container_test.go` have them with a `switch` | Pass |
| Success, failure and limits of both | `TestWhichBranch`, `TestOutputOfASwitch`, `TestUntilWhen`, `TestWrongExpressionsOfContainersAndWaits`, `TestTimeLimitThatFailsTheRun`, `TestResultsForClosedScopes` | Pass |
| A storm of nested ones, with two clocks, leaves nothing open | `TestStormOfContainers`: 160 runs, 8 workers, a reaper that takes steps from live workers, cancels, and time limits of 60 ms | Pass, every time |

**The lock is needed:** without `LockRun` for closing, the storm failed 3 times out of 3.

## How some things were read

The design does not say these. Each can be changed easily.

- **All the cases of a `switch` share one limit on work,** together with its `if`. The design has one limit for each step.
- **`retryable` in the error of a container** is what the step at the bottom said.
- **The clock looks at time limits first,** and then at timers. Otherwise a wait could start a step that is stopped a moment later.
- **After an outage of the database,** `serve` says that it is over once for the lost steps and once for the clock.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container.

| Check | Result |
| --- | --- |
| The test command of `make test`, in two parts side by side | Pass, all 19 packages with tests |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/run`, `core/worker` and `core/upkeep` | Pass |
| 41 breaks of the new code, one at a time in scratch copies | 39 caught. Two of those were not at first, and have a test now. The other two changed nothing that can be seen: one was a check that was not needed and is gone, the other only saves a second try |
| Real processes, in a scratch copy: two `engine serve`, both killed with `kill -9` during a wait | The run finished. The wait was due while nobody was there, and went on 0.1 seconds after the restart |
| `go mod tidy -diff` in every module | No difference |
| `spec/checks/db_test.py` and sqlc | **Not run:** neither the SQL nor the generated code changed |
| `make test` and `make generate-check` themselves | **Not run:** there is no Docker daemon |
| CI | Passed on pull request 29, **failed on `master`** after the merge, see below |

**The failure on `master`:** `TestProcesses/a_late_result` failed because a worker got no connection to Postgres. The whole suite now has up to 97 connections open at once, measured once, and had 75 before this session. The server in CI allowed 100, and 3 of those are kept for superusers. The checks above did not show it, because the server in the session's container allowed 400. `compose.yaml` now allows 300.

**Tests from before that changed:** `TestStartRefuses`, because `wait` is not refused any more. `TestOutage` allows the second message, `TestIntervals` has the new interval, and the storm of cancels shares its code with the new one. A few others only call functions that take other arguments now.

## Not done

- **Session 3:** `foreach` and `loop`, `max_items`, the size of their output, at most 100 scopes in one transaction, and the tests of M4 with real processes. The one above is not in the repository.
- **The README** has only the two sentences that had become wrong. The rest comes with session 3.

## Open questions

None.
