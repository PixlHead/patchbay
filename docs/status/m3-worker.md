# M3 session 3: the worker

As of 28 December 2026, on branch `claude/keen-keller-imkf72`, from `master` at `fd5113a`. This is session 3 of the four in [the design of M3](../design/m3-running.md#the-sessions). **All four items on its "Done when" list pass.** Runs now go from start to end by themselves. A worker that dies still leaves its steps `running`: that is session 4.

## What was built

- **`core/worker`:** the loop, the heartbeat, time limits, retries, credentials, the filter for secrets, and the log in batches.
- **`engine worker --lanes <list> [--slots <n>]`,** with a section in the README.
- **In `core/run`:** `Claim`, `WorkerStarted` and `WorkerStopped`, each with its event. `Fail` now works out the delay before the next attempt itself, because only `core/run` has the definition.

## "Done when"

`TestProcesses` in `cmd/engine` starts real processes, built with the tag `testkit`. The tests in `core/worker` cover the same things within one process, with nodes that the test controls.

| Item | Test | Result |
| --- | --- | --- |
| The minimal example | `TestProcesses/the_minimal_example`, with the exact events | Pass |
| Two parallel steps | `TestProcesses/two_steps_at_once`. `TestTwoStepsAtOnce`: each step waits until the other one runs | Pass |
| 300 steps | `TestProcesses/300_steps`, with 3 processes. `TestEachStepRunsOnce` counts how often each node ran | Pass |
| Cancelling | `TestProcesses/cancel`: a sleep of an hour ends within 8 seconds. `TestCancel` | Pass |

## Fixed on the way

| What | Where |
| --- | --- |
| An error's message has a limit now, 16 KiB (number 2 of [the review of 28 December](../reviews/2026-12-28.md)) | `storedError` in `core/run`, so that it also covers the errors of expressions |
| A nil `*sdk.Error` is no longer reported as a panic (finding 3 of [the review of 25 December](../reviews/2026-12-25.md)) | `sdk/error.go` |
| A worker that runs for months would have run out of partitions in the event log | It prepares the next months once a day. The plan has this in M10 |

## How some things were read

The design does not say these. Each can be changed easily.

- **After 20 seconds without a heartbeat** the node is stopped. If it still returned an output, the worker goes on trying to report it. Otherwise it reports nothing, and the step will count as lost.
- **If the database refuses a report five times** though it can be reached, the worker gives up on the step in the same way.
- **Stopping** was listed for session 4, but the loop needs an end, so it is here: no more claims, up to 30 seconds for running steps, `worker.stopped` only if none is left. The tests that kill processes are still to come.
- **The log keeps at most 16 MiB in memory** for each attempt, besides the limits of the design. When the database is slower than that, lines are dropped and the log says how many.
- **A misspelt lane is refused.** Only `default` and `timed` exist.
- **The key file is required,** also when no workflow has a credential. Otherwise a worker without it would fail the steps that another could do.
- **A worker reads the key file only when it starts.** So the README now says to restart the workers before `rotate --key`.

## Checks

On Go 1.27.5 and an installed Postgres 16.16 with its default of 100 connections, in the session's own container.

| Check | Result |
| --- | --- |
| The command of `make test` | Pass, all 18 packages with tests |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/worker` and `core/run` | Pass |
| `TestStormOfOutages`: 60 runs, 3 workers that lose the database again and again, cancels and a reaper. 12 times with the race detector | Pass. Every run ended, and no unsafe step ran twice |
| The tests of `core/worker`, 6 times beside other packages | Pass |
| 45 breaks of the new code, one at a time in a scratch copy | All caught. The first tests missed 7, so tests were added |
| By hand: the normal binary, with a stored credential and `discord.send_message` against a local fake server | Works |
| `go mod tidy -diff` in all seven modules | No difference |
| `make generate-check` | **Not run:** there is no Docker daemon. No SQL and no generated code changed |
| CI | **Not run:** it runs on pull requests and `master` only |

Two faults turned up in the first full runs, both in tests or intervals and not in how steps are handled. The storm cut the line while a worker was still starting. And the worker's last message to the database had the heartbeat's interval as its time limit, which was too short for a busy machine in the tests. Both are fixed.

## Dependencies

The pool of pgx brings two, as the design said. Nothing under `spec/` changed.

| Module | Version | Licence |
| --- | --- | --- |
| `github.com/jackc/puddle/v2` | v2.2.3 | MIT |
| `golang.org/x/sync` | v0.25.0 | BSD-3-Clause |

## Not done

- Session 4: the reaper, `ExpireOverdueSteps`, the pings and `engine serve`. **Until then, a step whose worker died stays `running`,** and so does its run, until someone cancels it. Even then the run waits for the step.
- Number 3 of the review of 28 December, and the open findings of 25 December: 2, and 8 to 17. Signing in as `wf_engine` is still written three times in `cmd/engine`, and the pool is a fourth.

## Open questions

None for session 4. The one about nodes with capabilities in triggered runs is still open, and M5 needs the answer.
