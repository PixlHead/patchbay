# M4 session 3: `foreach` and `loop`

As of 30 December 2026, on branch `claude/charming-bell-2nzj5a`, from `master` at `5cfae2d`, which has pull requests 29 and 30. This is the last session of [the design of M4](../design/m4-containers.md#the-sessions). **Every item on M4's "Done when" list passes.** Nothing under `spec/` changed, and there is no new dependency.

## M4's "Done when" list

| Item | Test | Result |
| --- | --- | --- |
| Each container has tests for its success, failure and limit cases | See [the table below](#tests-for-each-type) | Pass |
| A `foreach` over 20 items with concurrency 2 never has more than 2 scopes running | `TestProcesses/20_items` with two real workers, by the events and by the times of the steps. Also `TestConcurrency` | Pass |
| A loop stops at `max_iterations` and follows `on_exhausted` | `TestEventsOfALoopThatRunsOut`, `TestLoop` | Pass |
| Containers three deep finish correctly, and a failure at the bottom reaches the run | `TestProcesses/three_deep`: two `engine serve` are killed with `kill -9` while steps at the bottom run. Also `TestThreeDeep`, `TestEventsOfAFailureThreeDeepInAForeach` | Pass |
| Step paths match `001_init.sql` | `TestThreeDeep`, and every sequence of events | Pass |

The session's own list has three more items:

| Item | Test | Result |
| --- | --- | --- |
| The rest of the sequences in the design | The `TestEventsOf...` in `core/run/repeat_test.go`. All came out as the design has them | Pass |
| The storm with all four types | `TestStormOfAllTypes`: 100 runs up to four deep, 8 workers, 2 clocks, a reaper that takes steps from live workers, cancels and time limits | Pass, all 11 times since the fix below |
| Waits with real processes | `TestProcesses/waits`: a wait and the delay of a loop end while no process is there | Pass |

### Tests for each type

| | Success | Failure | Limit |
| --- | --- | --- | --- |
| `switch` | `TestWhichBranch`, `TestOutputOfASwitch` | `TestWrongExpressionsOfContainersAndWaits` | `TestTimeLimitThatFailsTheRun` |
| `foreach` | `TestItems`, `TestNoItems`, `TestOutputOfAForeach` | `TestEventsOfAFailedItem`, `TestEventsOfAFailedItemThatIsAllowed`, `TestWrongItems` | `TestWrongItems` for `max_items`, `TestConcurrency`, `TestLargeOutputOfAForeach`, `TestEventsOfATimeLimitOfAForeach` |
| `loop` | `TestLoop`, `TestEventsOfALoop` | `TestLoopThatFails` | `TestEventsOfALoopThatRunsOut`, `TestTimeLimitOfALoop` |
| `wait` | `TestUntilWhen` | `TestWrongExpressionsOfContainersAndWaits` | It has no time limit |

## The limit on work in one transaction

The design stops opening scopes after 50 million units of work, and had not tried that. **It was not enough,** for two reasons:

| | As designed | Now |
| --- | --- | --- |
| 20 items open together, each with an expensive expression. The limit is checked when a scope opens, and by then all are open | 7.6 seconds in one transaction | 2.2 |
| A loop of 100 iterations with nothing to do, whose `until` reads an output of 4 MiB. Reading it did not count as work | 46 seconds | 0.9 |

A worker gives up on a transaction after 60 seconds. A run that needs longer could never go on, and could hold up the reaper for all other runs.

- **Reading stored values counts as work** for the transaction. The limit of a step stays as it was.
- **A transaction that goes over 200 million units begins again** and opens only 2 scopes. With 2, a `foreach` still gets to its `concurrency`, one more with each result.

**The price:** a `foreach` with a high `concurrency`, whose items all read an output of several MiB, starts slowly. With 100 items and 4 MiB of small objects, each result took about 2 seconds.

A loop of 2,000 iterations with nothing to do took 20 further transactions, the longest 0.3 seconds.

## Two errors in what was there

- **Two workers could keep the reaper from a run.** Both report on steps that it has just taken, and Postgres ends their transactions as a deadlock. They began again at once, and one of them always held the run. This lasted until their ten retries were used up, 11 seconds. Now there is a short random pause first. **That was not enough,** and was fixed properly after the merge: see "After M4" in [STATUS.md](../STATUS.md). `TestAReaperBetweenTwoReports` failed 3 times out of 3 without the pause. The new storm found this, but M3 and session 2 had it too.
- **A failure beside a loop that goes into its delay at that moment** would have failed its transaction. Now it takes the run for itself before it looks at a container. No run could get there before, because loops did not run. `TestAFailureWhileALoopGoesOn` has it.

## How some things were read

The design does not say these. Each can be changed easily.

- **A `switch` can go over the 100 scopes,** by one for each, because it cannot wait with its branch.
- **The 100 scopes and the work are for the whole transaction,** also when the reaper moves several runs along in one.
- **`on_exhausted: continue` is only about the loop itself.** If a loop inside it runs out and may not, the outer one fails.
- **A `foreach` whose output would be nested deeper than the engine can read** (10,000 levels) fails with `bad_output`.
- **The 4 MiB of a `foreach`** are counted as Postgres writes JSON, with a space after each comma and colon.

## Checks

On Go 1.27.5 and an installed Postgres 16, in the session's own container.

| Check | Result |
| --- | --- |
| The test command of `make test` | Pass, all 19 packages with tests, in 62 seconds |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/run`, `core/worker` and `core/upkeep` | Pass |
| 46 breaks of the new code, one at a time in scratch copies | 45 caught. Five of those were not at first, and have a test now. The last one only costs a second try |
| `go mod tidy -diff` in every module | No difference |
| Connections open at once during the whole suite | 100, of the 300 that `compose.yaml` allows |
| `spec/checks/db_test.py` and sqlc | **Not run:** neither the SQL nor the generated code changed |
| `make test` and `make generate-check` themselves | **Not run:** there is no Docker daemon |
| CI | **Not run yet:** it runs on pull requests and on `master` |

**Tests from before that changed:** `TestStartRefuses` and `TestRunAndCancelCommands`, because the two types are not refused any more. The tests in `reads_test.go` let the engine open the containers instead of doing it by hand. `TestClosingWaitsForOthers` has two more cases. The checks of the storms are shared, and two of them now find their events by the run, which made them much faster.

## Not done

- **The disk-cleanup example still cannot run.** It needs `agent`, `approval`, `require_approval` and `concurrency`, which come with M5 to M7.

## Open questions

None.
