# M3 design

As of 24 December 2026, on branch `m3-design`, from `origin/master` at `7fc96b1`. This is a design only.

**Since then:** the owner has approved the note and the patch, with all seven answers as proposed.

## What was written

- [m3-running.md](../design/m3-running.md): what the SQL cannot do yet, how a scope advances, `now()`, the worker loop, restarts, the event types, and four sessions to build it in.
- [m3-running.patch](../design/m3-running.patch): eight new statements and five changed ones for `spec/db/queries.sql`, with a test plan. **It is not applied yet.** Session 1 of M3 does that, once M2 is merged.

No engine code was written, and nothing under `spec/` was changed. `docs/STATUS.md` was left alone, as asked.

## Gaps found

The four known gaps are confirmed and covered. These are new:

- **A step can start after its run was cancelled,** if another step fails at that moment. Reproduced.
- **A cancelled run may never end,** if its last two workers stop at the same moment. Reproduced.
- Nothing can stop a queued step when its scope has failed.
- `on_failure` cannot find the top scope, whose steps and error it may read.
- `CancelOpenScopes`, `ReapLostSteps` and `ExpireOverdueSteps` return too little to write their events.
- `GetWorkflow` does not say whether the workflow is switched off.

## Checks

All on Postgres 16.16 as `wf_engine`, in scratch copies outside the repository.

| Check | Result |
| --- | --- |
| `git apply --check`, and that the patch gives exactly the SQL that was tested | Pass |
| sqlc 1.32.0 on the patched SQL | Accepts it |
| The patch's test plan | Pass |
| The existing tests of `core/internal/db`, `core/save`, `core/migrate` and `core/internal/speccheck`, with the patch | Pass, after changing two test files as the patch says |
| `spec/checks/db_test.py` on the patched SQL, which was "not run" since M0's changes | 202 pass. It runs none of the new statements, only prepares them |
| `make test`'s command on this branch before any change | Pass |
| `make vet`, `make generate-check` and `make test` at the end | Not run. Only files under `docs/` were added |

### The throwaway engine

About 400 lines that use only the generated statements and the testkit nodes, to see whether the statements are enough.

| M3 "Done when" | Result |
| --- | --- |
| The minimal example, with `testkit.echo` | Pass |
| Two steps that need the same step overlap | Pass, 5 of 5 |
| 300 steps on 12 slots, each exactly once | Pass, in about 1 second |
| A worker process killed: a `safe` step runs again, an `unsafe` one fails with `worker_lost` and a ping row | Pass, with `kill -9` and with the crash node |
| A late result is dropped | Pass |
| Cancelling stops a running step at its next heartbeat | Pass |
| The exact sequence of events | Pass, for the five in the note |
| Everything stopped in the middle of a run, then started again | Pass |

I also cancelled 60 runs at random moments, four times over: nothing was left open. A reaper that took steps from live workers never led to two results for one step.

**Deadlocks:** 78 in 60 runs with that reaper, half of them cancelled, and all recovered. None in 25 runs without cancelling. The note says why they remain possible.

## Not tried

These are described in the note only:

- Credentials and the filter, which M2 has not built yet.
- Sending a ping to Discord. Only the rows were written.
- Losing the connection to the database, and the 20 and 30 second rules that follow from it.
- The 30 second wait on stopping, and `ExpireOverdueSteps` in a whole run.
- Manifest defaults, and the check of input against its schema.
- Postgres versions other than 16.

## How it was run

- There is no Docker in this session, so Postgres 16.16 came from the machine's own packages, on the project's port. sqlc came from its GitHub release.
- The tests and the throwaway engine are not in the repository. The test plan is in the patch, and session 1 writes the tests again.

## New dependency proposed

`github.com/jackc/puddle/v2` (MIT) and `golang.org/x/sync` (BSD-3-Clause), both needed by the connection pool in pgx. Nothing was added yet.

## Decided by the owner

On 24 December 2026, all seven questions in the note, as proposed. Two have consequences to remember:

- **Before M6 there are no approvals.** A workflow with `ssh.exec` runs without asking anyone.
- **M3 refuses to start a workflow that uses `concurrency`, `require_approval` or any step type but `node`.** So the disk-cleanup example can be saved but not run until M7.

## Open questions

1. **Before M5 starts:** may runs started by a schedule or a webhook use nodes such as `ssh.exec` before M6 brings approvals? Nobody would be watching. See "The first policy" in the note.

Question 2 in [m1-validation.md](m1-validation.md), on `now()`, is answered by the owner: the database clock. The questions in [m0-scaffold.md](m0-scaffold.md) are still open.
