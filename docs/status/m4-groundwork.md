# M4 session 1: the SQL and the groundwork

As of 30 December 2026, on branch `claude/inspiring-goodall-i4x3s7`, from `master` at `88adeb6`, which has pull request 27. This is session 1 of the three in [the design of M4](../design/m4-containers.md#the-sessions). **All three items on its "Done when" list pass.** No new step type runs yet: `switch` and `wait` come with session 2.

## What was built

- **The SQL.** [m4-containers.patch](../design/m4-containers.patch) is applied exactly as approved, and the Go code is generated from it. Nothing else under `spec/` changed.
- **In `core/definition`:**
  - `StepAt` and `StepsOf` find a step or the steps of a scope by the path a run stores, such as `check_hosts[2]/df`.
  - `StepsRead` lists the steps that expressions name.
  - Expressions can read the `vars` of the scopes around them. Saving and running take the types of these from one place.
- **In `core/run`:**
  - A step's output is read only when an expression that is evaluated names the step. The nearest scope that has a step of that name counts.
  - A transaction works through a list of scopes. `advance` no longer calls itself.
  - The step that failed a scope comes from `FailuresInScope`, and not from the history of the whole run.
  - The delay before a retry is found by the step's path, at any depth.

## "Done when"

| Item | Test | Result |
| --- | --- | --- |
| Every statement passes its plan | `containers_test.go` in `core/internal/db` has a test for each of the nine new statements and for `StartContainer`. `DueTimers` is in `TestTimers`, `ExpireOverdueSteps` in `TestOverdueContainers` and `TestOverdue` | Pass |
| M3's sequences and tests are unchanged | No existing test in `core/run`, `core/worker`, `core/upkeep` or `cmd/engine` was edited | Pass |
| A step's output is not read when nobody names it | `TestOutputsAreReadOnlyWhenNamed` counts the bytes that the database sends, with an output of 1 MiB | Pass |

Containers cannot be started yet. So `TestExpressionsInsideContainers` opens their scopes by hand: a `loop` in a `switch` in a `foreach`, and a `foreach` in `on_failure`.

## How some things were read

The design does not say these. Each can be changed easily.

- **The `vars` of a loop** are `{"loop": {"iteration": 2}}`, so the names in `vars` are those that expressions use. A `foreach` has `{"<as>": ..., "index": 2}`, which `ForeachOutput` relies on.
- **`EnclosingScopes` runs only when a step is started or the run's output is resolved,** and not on every result as the header of `queries.sql` could be read.
- **The `with` of a step is read after its `if`.** A step that is skipped never loads the outputs in its `with`.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container.

| Check | Result |
| --- | --- |
| The test command of `make test` | Pass, all 19 packages with tests |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/run`, `core/worker`, `core/upkeep` and `core/internal/db` | Pass |
| `spec/checks/db_test.py`, on a second server | Pass: 207 checks before the patch, 210 after |
| `spec/` against `88adeb6` with only the patch applied | The same |
| The generated code against the SQL, with sqlc 1.32.0 built from source | Matches |
| 33 breaks of the new code and SQL, one at a time in scratch copies | All caught. Three were not at first, and their tests are stricter now |
| `go mod tidy -diff` in every module | No difference |
| `make test` and `make generate-check` themselves | **Not run:** there is no Docker daemon |
| CI | **Not run:** it runs on pull requests and `master` only |

201 steps side by side, one after the other through one worker, measured once each:

| Each output | Before | Now |
| --- | --- | --- |
| 10 bytes | 0.8 s | 0.6 s |
| 100 KiB | 10.6 s | 0.95 s |

There is no new dependency.

## Not done

- **Everything of sessions 2 and 3.** Of the nine new statements, `core/run` uses only `EnclosingScopes`, `ReadResults` and `FailuresInScope` so far.
- **`newStep` still gives a container a time limit of 10 minutes.** The design has this in session 2, and until then no container can start.
- **An overdue container** is no longer failed by `ExpireOverdueSteps`, and the clock that does it comes with session 2. No container can start until then either.

## Open questions

None.
