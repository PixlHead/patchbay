# Fixes for the review of M3 session 2

As of 27 December 2026, on branch `claude/m3-session-2-fixes`, from `master` at `21fd9c1` plus the commit with [the review](../reviews/2026-12-27-m3-session-2.md). **All four findings are fixed.** Session 3 has not been started.

## What was done

| Finding | Change |
| --- | --- |
| 1. Work that is not counted | A text used as a name has a price, in `core/definition/work.go`. All seven expressions of the review are refused, within 0.12 seconds |
| 2. Outputs that Postgres refuses | `Complete` in `core/run/report.go` fails the step with `bad_output`, not retryable. The table in [the design of the nodes](../design/node-interface.md#errors) says so |
| 3. Two reapers | `TestTwoReapersInACancelledRun` |
| 4. One limit for `if` and `with` | A case in `TestWhatFailsAPendingStep` |

## More faults of the same kind

Looking for other places turned up five. All are fixed and tested.

| Where | What happened before |
| --- | --- |
| `merge`, with an object that has long names | 15,000 rounds took 2.7 seconds and counted 3% |
| Long names written into the definition itself | Not counted. The effect is small: 0.2 seconds for 15,000 rounds with a name of 400,000 characters |
| Numbers with very many digits, which Postgres can hold and Expr cannot count with | They counted as nothing. `map(1..8000, x)` with one of 131,000 digits passed, and gives a step input of 1 GB |
| An output with thousands of numbers such as `1e131071` | 81 KB. Postgres stores it, but cannot give it back with all digits, so the step stayed `running` |
| An output with bytes that are not UTF-8 | The `sdk` lets them through in a `json.RawMessage`, and Postgres refuses them. They are now replaced with `�`, as the design already said |

## Which step a failed run names

The owner decided on 28 December 2026: the step that caused the failure. Before, it was the first failed step in the definition, which could be one that was only waiting for another attempt.

- **How it is found:** by the first `step.failed` in the log, read with `RunHistory` once, when the scope ends. The rows of the steps cannot tell the two apart. Nothing under `spec/` had to change.
- **Several steps lost with one worker** fail at the same moment. The run then names the first by path.
- **If that month of the log was dropped,** the run names the first failed step in the definition, as before.
- `run.failed_step` and `run.error` in `on_failure`, the error of the run and the event `run.failed` all follow this. So will the pings of session 4.

## Why finding 2 is solved in `core/run`

- **The `sdk` knows nothing of the database,** and the filter for secrets still changes the output after it. `Complete` is the last place before the database.
- **Postgres decides what it can hold.** The engine does not repeat its rules. It takes the errors of classes 22 and 54, and only from the statement that stores the output. An error from anything that follows, or from the connection, is returned as before, and the step is left as it is.
- **Before that, the engine checks what only it can know:** whether it could read the output back. That covers the nesting and the number of digits.
- **`Complete` returns no error in this case,** because the result of the step is stored. The worker of session 3 needs nothing special.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container.

| Check | Result |
| --- | --- |
| The command of `make test` | Pass, all 16 packages with tests |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/run` and `core/definition` | Pass. `TestTooMuchWork` takes about a minute with it, as it did before |
| The test of the two reapers, 30 times | Pass |
| `TestStormOfCancels`, about 100 times | **Failed once.** See below |
| `FuzzValue` for 15 seconds | No failure |
| `go mod tidy -diff` in all seven modules | No difference |
| 35 breaks of the changed code, one at a time | All caught. The first tests missed three, so cases were added |
| `make generate-check` | **Not run:** there is no Docker daemon. No SQL and no generated code changed |
| CI | **Not run:** it runs on pull requests and `master` only |

No dependency is new, and nothing under `spec/` changed.

## The storm that failed once

One run of `TestStormOfCancels`, with the fuzzer using the processors beside it, ended with "0 steps lost". That is the test's check that the storm was hard enough. Every check on the runs themselves passed.

It did not happen again in 86 more runs, some of them under load. How many steps are lost is up to chance: 72 runs of the old code gave 2 to 39, and 72 of the new code 2 to 36. So it is most likely chance and not these changes, but the old code was never seen to reach 0. The test was not changed. If it fails like this in CI, it needs a reaper that is sure to find something.

## Good to know

- **A few more expressions are refused that would have finished.** `keys`, `values` and `toPairs` now also pay for the length of the names, though they do not read them. It matters only with names of many thousands of characters.
- **An output of ordinary numbers can still be slow.** 250,000 times `1e308` is allowed, and reading it takes 1.7 seconds. The design already leaves large outputs to M4.

## Not done

- The 13 open findings of [the review of 25 December](../reviews/2026-12-25.md).

## Open questions

None.
