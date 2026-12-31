# M5 session 1: the design of triggers

As of 30 December 2026, on branch `claude/affectionate-albattani-62ncdk`, from `master` at `fd17b4c`. This is a design only.

**Since then:** the owner has approved the note and the patch, with all 17 answers as proposed.

## What was written

- [m5-triggers.md](../design/m5-triggers.md): schedules, webhooks and the limit on runs at once, what the SQL cannot do yet, the locks, the events, and three sessions to build it in. [One table](../design/m5-triggers.md#the-owners-decisions) has all 17 questions for the owner.
- [m5-triggers.patch](../design/m5-triggers.patch): four new statements and five changed ones for `spec/db/queries.sql`, four descriptions in `spec/schema/workflow.schema.json`, the checks in `spec/checks/db_test.py` that follow, and a test plan. **It is not applied.** Session 1 of the build does that.

No engine code was written, and nothing under `spec/` was changed.

## Gaps found

The ones named in the task are confirmed and covered. These are new:

- **Finding 3 of the last review needs no unusual schema.** The number `1e-1000000` costs 23 ms to check against `"type": "integer"`, and a body of 1 MiB has room for 87,000 of them.
- **Starting the next run in the transaction that ends one** makes two reapers deadlock. The note proposes a transaction of its own, which differs from the task as it was given.
- **A raised limit** frees places without a run that ends, so ending runs cannot be the only thing that starts queued ones.
- **`FinishRun` cannot end a queued run,** and `CountRunningRuns` does not see those that wait, so new runs would overtake them.
- **`catch_up: none`, read strictly,** would never run anything, because the clock always comes a little late.
- **`cron.Next` is too slow** to list a long outage: 2 minutes for a year of minutes.
- **`hmac_sha256` with `GET`** protects nothing, because there is no body to sign.
- **`checkStorable`** copies the path at each level: 0.4 seconds for a list nested 9,000 deep.

## Checks

On Go 1.27 and an installed Postgres 16.16, with sqlc 1.32.0, in scratch copies outside the repository.

| Check | Result |
| --- | --- |
| CI on `master` at `fd17b4c` | Pass |
| The test command of `make test`, before any change | Pass, all 19 packages with tests, in 93 seconds |
| `git apply --check`, and that the patch gives exactly the files that were tested | Pass |
| sqlc on the patched SQL | Accepts it |
| `spec/checks/db_test.py`: today's SQL, and the patched one | 210 and 222 checks pass. 63 of the 92 statements run in it, the others are only prepared |
| `spec/checks/validate_spec.py` on the patched spec | Pass |
| The tests of `core/internal/db` and `core/internal/speccheck` with the patch | Pass, after three test files followed the patch |

### With the throwaway engine

| Tests of | Result |
| --- | --- |
| `core/run` | **Two fail,** as expected: `TestStartRefuses`, because `concurrency` is not refused any more, and `TestWhatEventsSay`, because `run.created` has a status |
| `core/definition` | **One fails:** `TestStorable/in_a_trigger`. The new check on saving reports a problem a second time. The build must avoid that |
| `core/worker`, `core/upkeep`, `core/save`, `core/credentials`, `core/catalog` | Pass |

| M5 "Done when" | Result |
| --- | --- |
| Two clocks start one run per slot | Pass, with four clocks and 200 slots, and with two processes that were killed with `kill -9` |
| 30 missed slots | Pass: 10, 1, 0 and 30 runs. The log names the 20, 29, 30 and 0 skipped ones |
| No `catch_up` | Pass: `PATCHBAY_CATCH_UP` decides |
| Clock changes | Pass, for Berlin in 2026, both ways |
| Bad signature, repeated delivery id | Pass. 1,000 calls with each id twice gave 500 runs |
| Limit 1 with `queue`, `skip` and `fail` | Pass |
| The slot, and when the run started | Pass |

**Locks:** 28 storms with the design as proposed, all passed, with pauses between the statements of up to 1.2 seconds and on a machine kept busy. [The details](../design/m5-triggers.md#what-i-tried) have the deadlocks too: up to 15 in one storm, all of the kind known since M3.

## Not tried

- The limits of webhooks on slow senders, 50 calls at once and 100 waiting calls. The limit on size was tried.
- An outage of the database during a catch-up or a webhook.
- `StartNext` with a time limit of its own. It should have one, such as 10 seconds, so that a slow start does not keep a worker from its next step.
- A clock change that happens while the engine runs. The trials used dates in the past.
- The race detector, the tests of the nodes, and those of `cmd/engine` from before M5, with the throwaway engine.
- `make test` and `make generate-check` themselves: there is no Docker daemon. CI runs on pull requests and `master` only.
- Postgres versions other than 16.

The tests and the throwaway engine are not in the repository. The test plan is in the patch, and the sessions write the tests again.

There is no new dependency.

## Decided by the owner

On 31 December 2026, [all 17 questions](../design/m5-triggers.md#the-owners-decisions) in the note, as proposed. Number 1 is the approval to change `spec/db/queries.sql`, `spec/checks/db_test.py` and four descriptions in `spec/schema/workflow.schema.json` as in the patch, and nothing else under `spec/`.

## Open questions

None.
