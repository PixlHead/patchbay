# M4 session 1: the design of containers

As of 29 December 2026, on branch `claude/serene-tesla-6skpcu`, from `master` at `40dc2c5`, which has `core/upkeep` (pull request 26). This is a design only.

**Since then:** the owner has approved the note and the patch, with all seven answers as proposed.

## What was written

- [m4-containers.md](../design/m4-containers.md): `switch`, `foreach`, `loop` and `wait`, what the SQL cannot do yet, what happens on a failure, the locks, the clock, the exact events, and three sessions to build it in.
- [m4-containers.patch](../design/m4-containers.patch): nine new statements and four changed ones for `spec/db/queries.sql`, the checks in `spec/checks/db_test.py` that follow, and a test plan. **It is not applied yet.** Session 1 of the build does that.

No engine code was written, and nothing under `spec/` was changed.

## Gaps found

The ones named in the task are confirmed and covered. These are new:

- **A container would get a time limit of 10 minutes** that nobody asked for. `newStep` gives one to every step.
- **A step inside a container would be retried without a delay,** because `backoff` compares whole paths.
- **A loop whose steps are all skipped** would run in one transaction, with no limit on how long.
- **The output of a `foreach`** can become larger than Postgres can store. The run could then never go on.
- **`StartContainer`** lets a loop leave its delay early, and forgets the number of items after a timer.
- **The search for the step that failed a scope** reads the whole history of the run each time.
- **The schema is silent** on whether `index` and `loop.iteration` start at 0, and on the status of a loop that ran out with `on_exhausted: continue`. The owner has decided both.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, with sqlc 1.32.0 built from source, in scratch copies outside the repository.

| Check | Result |
| --- | --- |
| `git apply --check`, and that the patch gives exactly the SQL that was tested | Pass |
| sqlc on the patched SQL | Accepts it |
| The patch's test plan | Pass |
| `spec/checks/db_test.py` on a second server: today's SQL, and the patched SQL with the patched checks | 207 and 210 checks pass. The new statements are only prepared there, except `OverdueContainers` |
| The tests of `core/internal/db` with the patch | **One fails:** `TestEveryStatement`, because it does not call eight new statements yet. Session 1 adds them. Three test files had to follow the patch |
| The tests of `core/run` with the throwaway engine | **One fails:** `TestStartRefuses`, because `approval` is now the only type in it that is refused |
| The tests of `core/worker`, `core/upkeep`, `core/save`, `core/definition`, `core/catalog` and `sdk` with it | Pass |

### The throwaway engine

`core/run` in a scratch copy, with about 500 lines more, and a clock in `core/upkeep`.

| M4 "Done when" | Result |
| --- | --- |
| Success, failure and limits of each type | Pass, 26 cases |
| 20 items with `concurrency: 2` | Pass, with three processes of `engine serve`. Never more than 2 scopes, by 9,704 looks and by the log |
| `max_iterations` and both values of `on_exhausted` | Pass |
| Three deep, and a failure at the bottom | Pass. Also with `kill -9` in the middle: over 35 seconds after the restart, with one step lost and run again |
| The paths | Pass |

- **The events:** each sequence in the note was compared with a run by a test that reads the note.
- **The storm:** 120 runs of nested containers with 8 workers, two clocks, retries, time limits of 60 ms, cancels, and a reaper that takes steps from live workers. It passed 7 times, twice of them without the reaper, and once more with the race detector. A watcher checked seven rules after the commits, more than 9,000 times.
- **The same without `LockRun`:** failed both times, with steps left open in closed scopes.
- **M3's process tests** pass beside it.

## Not tried

- The second half of the limit on one transaction, the 50 million units of work.
- Losing the connection to the database in the middle of a container.
- The size limit on the output of nested `foreach` steps. One level was tried.
- The tests of the nodes, and those of `cmd/engine` besides `TestProcesses`, with the throwaway engine.
- `make test` and `make generate-check` themselves: there is no Docker daemon. CI runs on pull requests and `master` only.
- Postgres versions other than 16.

The tests and the throwaway engine are not in the repository. The test plan is in the patch, and the sessions write the tests again.

There is no new dependency.

## Decided by the owner

On 30 December 2026, [all seven questions](../design/m4-containers.md#the-owners-decisions) in the note, as proposed. Number 1 is the approval to change `spec/db/queries.sql` and `spec/checks/db_test.py` as in the patch, and nothing else under `spec/`.

## Open questions

None.
