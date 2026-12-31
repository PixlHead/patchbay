# M5 session 1: the limit on runs

As of 31 December 2026, on branch `claude/practical-hypatia-qsdf55`, from `master` at `87e00f0`, which has pull request 34. This is session 1 of the three in [the design of M5](../design/m5-triggers.md#the-sessions). **Every item on its "Done when" list passes.** Schedules and webhooks are not built yet.

## What was built

- **The SQL.** [m5-triggers.patch](../design/m5-triggers.patch) is applied exactly as approved, and the Go code is generated from it. Nothing else under `spec/` changed.
- **The limit, in `core/run`:**
  - A new run that finds the limit reached is stored as `queued`, `skipped` or `failed`. `concurrency` is no longer refused.
  - Whoever ends a run starts the next one, in a transaction of its own (`limit.go`).
  - `Cancel` also ends a run that waits.
- **The clock, in `core/upkeep`:** a fourth loop looks every second for queues that have room.
- **The check of the input:** it comes before the transaction, so nobody waits for it. It counts its work and stops at the limit that expressions have (`core/definition/checking.go`). This fixes finding 3 of [the review](../reviews/2026-12-28.md).
- **`engine run`** says on standard error that a run waits. It fails if the limit skipped or failed the run.

## "Done when"

| Item | Test | Result |
| --- | --- | --- |
| Every statement passes its plan | `triggers_test.go` in `core/internal/db`, with `TestSchedules`, `TestConcurrencySlot` and `TestListTriggers` | Pass |
| Limit 1 with all three values | `TestRunAndCancelCommands` in `cmd/engine`, `TestWhoStartsTheNextRun` and `TestEventsOfARunThatIsSkippedOrFailed` in `core/run`. With real processes that are killed: `TestProcesses/a_queue` | Pass |
| The sequences of the design | `TestEventsOfARunThatWaits`, `TestEventsOfARunThatIsSkippedOrFailed` | Pass |
| The storm, with pauses and on a busy machine: no deadlock with the workflow's lock | `TestStormOfLimits`, and the runs below | Pass |
| The inputs of finding 3 stop in under a second | `TestInputsThatTakeLongToCheck` | Pass. The slowest took 0.46 seconds. The test itself allows 5, because it can run beside others |

**The storm:** 90 runs of 3 workflows whose limits change between 1 and 2, with 8 workers, 2 reapers, 2 clocks for timers and 2 for queues, cancels and saves. 12 loops kept the 4 processors of the busy machine occupied.

| Longest pause before a statement | Machine | Storms | Deadlocks in each | With the workflow's lock |
| --- | --- | --- | --- | --- |
| 5 ms, some 0.1 s | Three storms at once | 2 | Up to 4 | 0 |
| 20 ms, some 0.4 s | Three storms at once | 1 | 4 | 0 |
| 60 ms, some 1.2 s | Three storms at once | 1 | 4 | 0 |
| 1 ms, some 20 ms | Busy | 4 | Up to 6 | 0 |
| 5 ms, some 0.1 s | Busy | 2 | Up to 4 | 0 |

All of them ended well: nothing open, and never more than 2 runs of a workflow at once. The deadlocks that are left are the known ones of the reaper. The column shows the storms whose count I kept, which is not all of them. The test fails if one has the workflow's lock in it.

## Found on the way

- **A hole in the count, found by breaking the code on purpose.** A `$dynamicRef` can lead to a part of a schema that nothing else refers to, and that part was not counted. An input could still have kept the check busy for weeks. It is closed, and has a case in `TestInputsThatTakeLongToCheck`. The design does not mention it.
- **`TestRunOfTwoSteps` in `core/worker` could fail on a busy machine,** also before this session: 1 time in 25, and 3 in 25 with the new code. The run is over a moment before its worker is done, and a stop in that moment says so. The test accepts that line now.

## How some things were read

The design does not say these. Each can be changed easily.

- **A queued run whose version this build cannot run** starts and fails at once with `cannot_start` and a ping. This needs two different builds.
- **If the current version cannot be read,** the limit is not known. Nothing starts, and `engine serve` says why.
- **An input reports at most 1,000 problems,** and one message of the schema check has at most 2,000 bytes. Both also hold for `engine validate`.
- **A zero with an exponent over 400,** such as `0e-1000`, is refused, because Postgres refuses it too when it is far larger.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container.

| Check | Result |
| --- | --- |
| The test command of `make test`, in three parts at once | Pass, all 19 packages with tests |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/run`, `core/worker`, `core/upkeep`, `core/save` and `core/definition` | No race. With other suites beside it, one case of `TestInputsThatTakeLongToCheck` took 7 seconds and missed its limit of 5. Alone it passes |
| `spec/checks/db_test.py`, on a second server | Pass, 222 checks |
| `spec/checks/validate_spec.py` | Pass |
| `spec/` against `87e00f0` with only the patch applied | The same |
| The generated code against the SQL, with sqlc 1.32.0 built from source | Matches |
| 39 breaks of the new code, one at a time in scratch copies | All caught. Five were not at first, and the tests are stricter now |
| The counted check against the plain one, on 48 of the validator's own extra tests, before the hole was closed | The same answers. `TestCountingChangesNoCheck` covers the final code |
| `go mod tidy -diff` in every module | No difference |
| `make test` and `make generate-check` themselves | **Not run:** there is no Docker daemon |
| CI | **Not run:** it runs on pull requests and `master` only |

There is no new dependency.

## Not done

- **Everything of sessions 2 and 3.** `FindRun`, `FinishedRuns` and `LockSchedule` are tested, but the engine does not use them yet.
- **100 broken queues could hide the others.** The clock takes 100 workflows at a time, in the order of their names. If the first 100 all have a run waiting and cannot start it, those after them are only served when one of their own runs ends. It needs 100 workflows with an unreadable version, so I left the SQL as approved.

## Open questions

None.
