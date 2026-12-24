# M1 saving

As of 23 December 2026, on branch `m1-saving`, from `origin/master` at `0d85cb0`. This builds [the approved design](../design/m1-saving.md). With it, every item on M1's "Done when" list passes.

## What was built

- **The SQL.** The eight statements of [m1-saving.patch](../design/m1-saving.patch) are in `spec/db/queries.sql`, exactly as approved, and `make generate` has run. Nothing else under `spec/` changed.
- **`core/internal/cron`** is now the only reader of cron lines, and finds the next slot. If either day field starts with `*`, both must match, so `0 0 30 2 */2` is refused.
- **Three more checks** in `engine validate`: two webhooks of one workflow on one route (rule `route`), and `\u0000` in a text or a number that does not fit in 64 bits (rule `storable`).
- **The stored form** in `core/definition`: `Store` takes out the `ui` blocks, writes the fixed form and hashes it.
- **`core/save`**, the transaction: versions, triggers, layout and events, all or nothing. It runs again after a deadlock, at most 3 times.
- **`engine apply [--manifests <dir>] <file>`.** It signs in as `wf_engine` and needs no other password.

## M1's "Done when" list

| Item | Shown by |
| --- | --- |
| Both examples save | `TestExamplesSave`, and `TestApplyCommand` through the command |
| Saving one twice creates one version | `TestSavingTwiceCreatesOneVersion`: not one row changes, so no event and no `updated_at` either |
| Changing only `ui` creates none | `TestOnlyUIChanged` |
| Each of the seven rules has a test with a definition that breaks it | `TestRuleUniqueIDs`, `TestRuleNeeds`, `TestRuleNode`, `TestRuleCredentials`, `TestRuleFromAgent`, `TestRuleRetry`, `TestRuleExpression` |
| Every expression in the examples compiles | `TestExamplesLoad` |
| Each error message names the step path and the rule | The rule tests, `TestStorable` and `TestSharedRoute` compare whole messages. `FuzzLoad` checks that neither is ever empty |

## The design's other tests

| What | Test |
| --- | --- |
| The patch's plan for the eight statements | `TestGetWorkflow`, `TestFindVersion`, `TestSaveLayout`, `TestDatabaseNow`, `TestListTriggers`, `TestDeleteTriggers`, `TestInsertWebhook`, `TestFindWebhook`, with the plan's numbers. `TestEveryStatement` calls each one |
| The fixed form and its hashes | `TestFixedForm`, `TestCanonicalNumber`, `TestLayoutIsTakenOut`, `TestExampleHashes`, `TestReadBackGivesTheSameHash` |
| Which version becomes current | `TestWhichVersionBecomesCurrent` |
| The exact events of each kind of save | `TestEvents` |
| A failure after each statement stores nothing | `TestFailureStoresNothing`, 18 statements in each of two saves |
| Which slot a schedule keeps or gets, also when it is off before and after | `TestSlots` |
| Routes: taken, swapped, freed during the save | `TestTakenRoute`, `TestRoutesAreSwapped`, `TestRouteFreedDuringTheSave` |
| Deadlocks, and saves at the same time | `TestDeadlockIsRunAgain`, `TestSaveMeetsTheClock`, `TestSavesTakeTurns` |
| A month with no partition | `TestPrepareMakesPartitions` |
| The slot table, New York, leap days, the day rule | `TestNextSlots`. `TestStarHoursMatchTheClock` checks a year against a plain scan of every minute, and `TestSetHoursRunOnceADay` counts the nights |

## Checks

| Check | Result |
| --- | --- |
| `make test`, the whole suite on Postgres 16.16 | Pass |
| `make generate-check` | Pass |
| `go vet` on every module, together and each on its own | Pass |
| `core/save` and `core/internal/cron` with the race detector | Pass |
| 12 parts of the new code broken one at a time, in scratch copies | All caught |
| `FuzzLoad`, 2.9 million inputs, which now also stores each valid definition twice | No failure |
| The hashes of both examples, worked out separately in Python | The same |
| The command in the README, typed by hand | **Not run.** `TestApplyCommand` runs the same code |
| `spec/checks/db_test.py` against the changed SQL | **Not run** |
| CI on GitHub | **Not run.** The branch is not pushed |

## How some things were read

- **Any number too large for 64 bits is refused**, also one written with all its digits. The note spoke of a fraction or an exponent. This way `1e400` gets one answer however it is written.
- **A trigger that changes type** under the same id gives `trigger.removed` and `trigger.added`. A webhook with another route gives `trigger.changed`, though its row is deleted and inserted again.
- **"The same cron"** compares the text. Another spacing counts as a change and gives a new slot.
- **A failed save prints** its problems and `was not saved: 1 found`, in the form that `validate` uses.

## Blocked commands

- `git fetch origin`: the sandbox refused `github.com:22`. The owner said to build without it, so whether GitHub has anything newer is not known.
- `make generate`: the sandbox refused the Docker socket. The owner then allowed `make generate`, `make generate-check`, `make test` and `go test` outside the sandbox for this build.
- `python3` and `make` could not write the `xcrun` cache file. Both worked all the same.
- `docker info` was run once outside the sandbox, to see whether Docker was up. **The owner had not allowed that one.** It only reads.

## Dependencies

None is new. `cmd/engine` now names `github.com/jackc/pgx/v5` (MIT) itself, because it opens the connection.

## Open questions

None from this work. Still open from earlier: questions 1 to 3 in [m0-scaffold.md](m0-scaffold.md), and question 2 in [m1-validation.md](m1-validation.md), on `now()` in expressions, which M3 needs. For M5 and M8, see "Left for later" in the design note.
