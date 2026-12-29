# M3 session 4: lost workers, pings and `engine serve`

As of 29 December 2026, on branch `claude/lucid-wozniak-wqfpy5`, from `master` at `7ea4dae`. This is the last of the four sessions in [the design of M3](../design/m3-running.md#the-sessions). **Every item on M3's "Done when" list passes.**

## What was built

- **`Reap` and `Expire` in `core/run`.** They take the steps of dead workers, and those 60 seconds past their time limit, and move the runs along. They replace `Engine.Lost`, and both use the same follow-up.
- **The pings.** A lost step and a failed run each store one, in the transaction of the change.
- **`core/upkeep`:** the two loops. One looks for lost and overdue steps every 5 seconds, the other sends the pings.
- **`engine serve`:** a worker and the upkeep in one process.
- **`discord.Ping` in `nodes/discord`.** It posts as the node does, with mentions switched off.

## The change under `spec/`

`MarkNotificationSent` and `MarkNotificationFailed` also check `attempts`, as approved, with their tests in the same commit (`b5f6abb`). They now return a row, so that a late report can be told apart. The row has the run, and for a failed attempt also the status, because the event needs both.

After the report the owner also approved a check of `status`, see [below](#open-questions). It is a commit of its own, again with its tests.

`spec/checks/db_test.py` calls the two statements, so it changed as well. Nothing else under `spec/` did.

## M3's "Done when" list

`TestProcesses` in `cmd/engine` starts real processes, with every interval as it is in use.

| Item | Test | Result |
| --- | --- | --- |
| The minimal example runs end to end with testkit nodes | `TestProcesses/the_minimal_example` | Pass |
| Two steps that need the same earlier step run at the same time | `TestProcesses/two_steps_at_once`, `TestTwoStepsAtOnce` | Pass |
| 300 queued steps, several workers, each step exactly once | `TestProcesses/300_steps`, `TestEachStepRunsOnce` | Pass |
| A killed worker: a `safe` step runs again and finishes, an `unsafe` one fails with `worker_lost` and a ping row | `TestProcesses/a_killed_worker`, with `kill -9` and a fake Discord that gets the pings. `TestReap` | Pass |
| A late result from that worker is dropped | `TestProcesses/a_late_result`, `TestEventsOfALostWorker` | Pass |
| Cancelling stops a running step at its next heartbeat | `TestProcesses/cancel`, `TestCancel` in `core/worker` | Pass |
| The sequence of event types matches exactly | `TestEventsOfOneStep`, `TestEventsOfAFailure`, `TestEventsOfALostWorker`, `TestEventsOfACancel`, and most cases of `TestProcesses` | Pass |
| Stopping the engine mid-run and starting it again finishes the run | `TestProcesses/stop_and_start` with SIGTERM, `TestProcesses/kill_and_start` with `kill -9` | Pass |

**About the late result:** a process that was killed cannot report anything. So the test pauses the worker (SIGSTOP) until another one has finished its step, and then lets it go on.

## How some things were read

The design does not say these. Each can be changed easily.

- **Any error starts the 30 seconds again** before steps are taken from workers. So do more than 20 seconds between two looks on the database's clock, as after a machine was asleep.
- **After a ping that fails, the others wait 5 seconds.** Otherwise one outage of Discord would use up an attempt of every ping at once.
- **If the credential for the pings cannot be read,** `serve` says so and works on. The pings wait, and no attempt is used up.
- **A step past its time limit has no ping of its own,** as designed. If the run fails because of it, that ping comes.
- **A cancelled run** still gives a ping for a lost worker, but none for its end.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container.

| Check | Result |
| --- | --- |
| The command of `make test`, in two halves side by side | Pass, all 19 packages with tests. `cmd/engine` now takes about 55 seconds, because it waits for real |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/run`, `core/worker` and `core/upkeep` | Pass |
| `TestProcesses` twice at once, beside other tests | Pass |
| `core/upkeep` 18 times with the race detector, three at a time | Pass. An earlier round failed 8 times of 16, see below |
| `spec/checks/db_test.py`, on a second server | Pass, 207 checks |
| The generated code against the SQL, with sqlc 1.32.0 built from source | Matches |
| 40 breaks of the new code, one at a time in a scratch copy | All caught |
| By hand: the normal binary and a fake Discord. A run fails while no credential is set, and the ping goes out after a restart with one | Works |
| `go mod tidy -diff` in every module | No difference |
| `make generate-check` and `make test` themselves | **Not run:** there is no Docker daemon |
| CI | **Not run:** it runs on pull requests and `master` only |
| A real Discord webhook | **Not tried** |

**The failures in the earlier round** were mostly in the tests, which expected things to happen in a fixed order. One pointed at the code: an error in the middle of reaping did not start the 30 seconds again. Both are fixed.

There is no new dependency.

## Not done

- Number 3 of the review of 28 December, and the open findings of 25 December: 2, and 8 to 17.
- What the design leaves [for later](../design/m3-running.md#left-for-later).

## Open questions

None. The owner answered both on 29 December 2026:

1. **The two ping statements may also check `status = 'pending'`.** Built. Without it, a connection that broke at the very moment a report was stored could put `notification.sent` into the log twice.
2. **Runs that a trigger starts may use every node,** also those with capabilities, before there are approvals. That is up to whoever sets up the trigger. It is written down in [the design](../design/m3-running.md#the-first-policy) for M5.
