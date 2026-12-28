# M3 session 2: starting, moving and cancelling runs

As of 25 December 2026, on branch `claude/m3-session-2`, from `origin/master` at `8ac10a7`. This is session 2 of the four in [the design of M3](../design/m3-running.md#the-sessions). **Both items on its "Done when" list pass.** No worker exists yet, so a run that is started waits: that is session 3.

## What was built

- **The limit on expressions,** as the owner approved it: counted work, 50 million units for each step. It is in `core/definition/work.go`, and [the design note](../design/m3-running.md#a-limit-on-expressions) has the reasons, the measurements and the cost.
- **`core/run`** moves runs along, each time in one transaction with its events. Every function begins again by itself after a deadlock, but for `Lost`, which is part of its caller's transaction.

| Function | For |
| --- | --- |
| `Start`, `Cancel` | The two commands. `Start` also makes the first policy |
| `Complete`, `Fail`, `Canceled` | A worker's reports, in session 3. A late one gives `ErrNotYours` |
| `Lost` | What follows from `ReapLostSteps`, in session 4 |

- **`engine run` and `engine cancel`,** with a section in the README.

## "Done when"

| Item | Test, in `core/run` | Result |
| --- | --- | --- |
| The event sequences come out exactly | `TestEventsOfOneStep`, `TestEventsOfAFailure`, `TestEventsOfALostWorker` (two of them) and `TestEventsOfACancel`. The test plays the worker and the reaper. `TestWhatEventsSay` checks the data and who is named | Pass |
| A storm of cancels leaves nothing open | `TestStormOfCancels`: 80 runs, most of them cancelled at a random moment, with 8 workers and a reaper that takes steps from live ones | Pass |

The storm also checks that nothing is queued after a cancel, that each step and run has exactly one end, and that a run which is not over always has a step that is queued or running.

## Two faults that the storm found

Both were in the new code, are fixed, and have a test that shows them every time.

- **Two lost steps of one run.** The first was followed up before the loss of the second was recorded, so a step could get events after its end. `Lost` now takes all rows at once (`TestSeveralLostSteps`).
- **A worker claims a step while its scope fails.** The scope ended with that step still running (`TestAFailureDuringAClaim`).

## Checks

All on the final code, with Go 1.27.5 and Postgres 16, in the session's own container.

| Check | Result |
| --- | --- |
| `go test -count=1 -tags testkit work` | Pass, 21 s |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/run`, `core/definition` and `cmd/engine` | Pass |
| The storm, 10 times in a row | Pass |
| `FuzzValue` for 15 seconds, 46,808 inputs | No failure |
| `go mod tidy -diff` in all seven modules | No difference |
| 69 breaks of the new code, one place at a time in a scratch copy | 69 caught. The first tests missed 12 of them and later ones 2 more, so tests were added |
| `make generate-check` | **Not run:** it needs Docker, which has no daemon here. Neither the SQL nor the generated code changed |
| CI | **Not run:** it runs on pull requests and `master` only |

No dependency is new, and nothing under `spec/` changed.

## How some things were read

The design does not say these. Each can be changed easily.

- **A wrong `output` fails the top scope too,** though all its steps went well. Its error is where `on_failure` reads `run.error` from. `run.failed_step` is null then.
- **A step that was waiting for another attempt counts as failed** when its scope fails, as the note says. So if it comes first in the definition, the run names it and not the step that caused the failure. **Changed on 28 December 2026:** the run names the step that caused it, see [m3-run-fixes.md](m3-run-fixes.md).
- **`step.canceled` has no `attempt`** when the engine closes a step that was not running, because `CancelOpenSteps` does not return it. The worker's own `step.canceled` has it.
- **`scope.opened` lists the ids of its steps** in `steps`.
- **A definition that a later build cannot read** fails the next step with `unknown_node`, or the output with `bad_expression`.
- **A run that is still queued cannot be cancelled.** The command says so. No such run exists before M5.
- **A refused start leaves nothing behind,** not even the first policy.

## Not done

- Sessions 3 and 4. In particular, no ping is written when a run fails or a worker is lost: that belongs to session 4.
- The 13 open findings of [the review](../reviews/2026-12-25.md). None got in the way.

## Open questions

None.
