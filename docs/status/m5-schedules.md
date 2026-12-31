# M5 session 2: schedules

As of 31 December 2026, on branch `claude/intelligent-cori-l93tky`, from `master` at `0c2b20a`, which has pull request 35. This is session 2 of the three in [the design of M5](../design/m5-triggers.md#the-sessions). **Every item on its "Done when" list passes.** Webhooks are not built yet.

## What was built

- **The clock.** `engine serve` starts a run for each slot of a schedule, and catches up what was missed (`core/run/schedule.go`). It shares a loop in `core/upkeep` with the queues, as designed.
- **`PATCHBAY_CATCH_UP`** for schedules without `catch_up`: a number, `none` or `unlimited`. A wrong value stops `engine serve` before it does anything.
- **The list of slots** (`core/internal/cron/list.go`), a whole day at a time.
- **`trigger.type`** is `schedule` in the expressions of such a run. It was always `manual` before.
- **The check on saving.** The input of a schedule must fit the workflow's schema together with the defaults. Triggers that are switched off are checked too.
- **Runs that have failed from the start,** with `bad_input` or `cannot_start` and a ping. The disk-cleanup example gives one for each slot until M7.

Nothing under `spec/` changed, and there is no new dependency.

## "Done when"

| Item | Test | Result |
| --- | --- | --- |
| Two processes, one run per slot | `TestProcesses/a_schedule`, `TestTwoClocksOneSlot`, `TestAClockThatIsLate`, `TestAClockThatIsLateForOneOfManySlots` | Pass |
| 30 missed slots give 10, 1, 0 and 30 runs, and the log names the others | `TestCatchUp` | Pass |
| No `catch_up`: the engine's setting, 10 unless changed | `TestCatchUp`, `TestCatchUpSetting`, `TestProcesses/the_usual_catch-up` | Pass |
| The clocks change, both ways | `TestSlotsWhenTheClocksChange`, and `TestListsAgreeWithNext` for six zones | Pass |
| A run records its slot and its actual start | `TestRunOfASchedule` | Pass |
| Real processes killed during a catch-up | `TestProcesses/a_catch-up`: 300 slots, and both engines killed twice with `kill -9` | Pass |
| The storm with schedules and saves | `TestStormOfLimits`, and the runs below | Pass |

**The storm** is that of session 1 with 60 more runs, for 20 missed slots of each of its 3 workflows, and two clocks for them. In each, every slot had one run, and no deadlock had the workflow's lock in it.

| Longest pause before a statement | Machine | Storms | Deadlocks in each | Took |
| --- | --- | --- | --- | --- |
| 1 ms, some 20 ms | Busy | 3 | 6 to 11 | 28 to 34 s |
| 5 ms, some 0.1 s | Three storms at once | 1 | 8 | 22 s |
| 20 ms, some 0.4 s | Three storms at once | 1 | 11 | 73 s |
| 60 ms, some 1.2 s | Two storms at once | 2 | 7 and 14 | 203 and 216 s |

A first storm with 60 ms **failed**, because the test allows 3 minutes and 11 runs were still open. The two in the table had 12 minutes. They were still moving after 3, and ended well. The test in the repository uses 1 ms and takes about 7 seconds.

**A year of missed minutes** with `catch_up: 10` takes 535 transactions, as in the design, and 2.5 seconds.

## How some things were read

The design does not say these. Each can be changed easily.

- **One look takes 1,000 schedules,** not 100 as for the queues. The longest overdue come first, so those that cannot go on would hide the others sooner here.
- **If this build can read only the triggers of a definition,** the slot gives a failed run with `cannot_start`. If it cannot read them either, the next slot is not known. Then nothing happens, and `engine serve` says why.
- **A run that cannot start ignores the limit on runs.** It is always `failed`, also with `on_limit: skip`.
- **`trigger.slots_skipped`** names the engine as the one who did it.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container.

| Check | Result |
| --- | --- |
| The test command of `make test`, in parts | Pass, all 19 packages with tests |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/run`, `core/worker`, `core/upkeep`, `core/save`, `core/definition` and `core/internal/cron` | No race |
| 39 breaks of the new code, one at a time in scratch copies | All caught. Five were not at first, and the tests are stricter now |
| `go mod tidy -diff` in every module | No difference |
| `make test` and `make generate-check` themselves | **Not run:** there is no Docker daemon. The SQL and the generated code have not changed |
| The two Python scripts in `spec/checks` | **Not run,** as `spec/` has not changed. Their Go versions pass |
| CI | **Not run:** it runs on pull requests and `master` only |

## Not done

- **Everything of session 3:** webhooks, `engine.webhook_secret` and `PATCHBAY_LISTEN`. `FindRun` and `FinishedRuns` are tested, but the engine does not use them yet.
- **100 broken queues could hide the others,** as [session 1](m5-limit.md#not-done) reported. This is unchanged.

## Open questions

None.
