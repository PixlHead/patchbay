# M6 session 1: the patch, the config file and the policy commands

As of 1 January 2027, on branch `claude/m6-config-and-policy`, from `master` at `bc079e0`, which has pull request 38. This is the first of the three sessions in [the design of M6](../design/engine-config.md#the-sessions). **Every item on its "Done when" list passes.** No step asks for approval yet: that is session 2.

## What was built

- **[The patch](../design/m6-approvals.patch) is applied,** exactly as the owner approved it. `core/sqlc.yaml` reads `002` too, and the Go code is generated again. A run that waited in a queue now gets the policy of its start.
- **The config file, `core/config`.** `PATCHBAY_CONFIG_FILE` names it, and `engine serve` and `engine policy apply` read it. An error lists every mistake with its key, and never the value.
- **The three old variables** stop `engine serve`, which says which key takes the place of each.
- **The policy, `core/policy`,** with `engine policy` and `engine policy apply`. `engine serve` refuses to start if the file has another policy than the database.
- **`defaults.restarts`,** from 0 to 20.
- **The README** has sections on the config file and the policy.

There is no new dependency. Nothing under `spec/` changed but what the patch has.

## "Done when" of this session

| Item | Test | Result |
| --- | --- | --- |
| Every statement passes the patch's plan | [See below](#the-patchs-test-plan) | Pass |
| Both Python scripts pass | `db_test.py`: 241 checks. `validate_spec.py`: 130, which is 20 more than before | Pass |
| Each setting works from the file | `TestProcesses` with real processes: `another_policy`, `a_killed_worker` (the pings), `the_usual_catch-up`, `no_restarts` and `a_webhook`. `web_url` is only read and checked, in `TestReadExample`, because session 3 is the first to use it | Pass |
| A wrong key or a wrong value stops `serve` | `TestReadMistakes` (26 mistakes), `TestWrongConfigFile`, `TestListenOn` | Pass |
| An old variable stops it | `TestServeRefusesTheOldVariables` | Pass |
| A policy that differs stops it | `TestPolicyCommand`, `TestProcesses/another_policy` | Pass |
| `{}` still has no rule | `TestReadAndSame`, `TestReadDefaults`, and `TestFirstPolicy` from M3 | Pass |
| Two `policy apply` at once make two versions or one, and no error | `TestApplyAtOnce`: 50 rounds, and each version has one event | Pass |
| `002` on a database with runs in it, while an engine of M5 works | By hand with the engine of M5, [see below](#checks). `TestApprovalsMigrationWhileWorkersRun` does the same with the workers of this build | Pass |

### The patch's test plan

| Number | Test |
| --- | --- |
| 1, 22 | `TestRunAppliesEachFileOnce`, `TestApprovalsMigrationWhileWorkersRun` |
| 2, 14, 15, 16 | `TestRememberedApprovals` |
| 3, 4, 9 | `TestWhatWasShownStays` |
| 5, 6, 7 | `TestUsers`, `TestFirstUserAtOnce` |
| 8 | `TestConcurrencySlot`, and `TestPolicyOfARunThatWaited` for the engine |
| 10, 11, 17, 18, 19 | `TestApprovals` |
| 12 | `TestApprovals`, `TestAnswersAtOnce` |
| 13 | `TestAnswerAgainstOthers`: 100 pairs of each kind without a deadlock. Without `LockRun` there are some, so the test would see one |
| 20 | `TestCancelPendingApprovals`, `TestCancel` |
| 21 | The two Python scripts |

`TestEveryStatement` also calls all 100 statements. The tests that the patch's header names have changed as it says. `TestUnknownNode` now lets another build start the run, because a queued step can no longer get another node.

## How some things were read

The design does not say these, or not clearly. Each can be changed easily.

- **A rule that nobody enforces yet is said aloud.** `engine policy apply` stores a policy with rules, and both it and `engine serve` say that no step waits because of them. Session 2 removes the line.
- **Two policies are the same if they mean the same,** so `1d` and `24h` do not stop `serve`.
- **While the database has no policy,** `serve` compares the file with `{}`. `policy apply` then makes version 1, and the first run does so otherwise.
- **A stored policy that this build cannot read** counts as another one. So `serve` refuses a file that has a policy, and `policy apply` can replace it.
- **The name of the credential for pings** is still in the message when that credential is missing, as for every other credential. By then it has passed the form of a name, so a webhook's address cannot be in it.
- **An old variable that is set to nothing** counts as not set, as before.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container, with sqlc 1.32.0.

| Check | Result |
| --- | --- |
| The test command of `make test`, before any change and at the end | Pass, all 20 packages with tests and then all 22. The very first try failed because my scratch database had stopped |
| `go vet work`, without and with the tag `testkit` | Pass |
| `spec/` against the patch, file by file | The same |
| `sqlc diff` | The generated code matches |
| The engine of M5 with two `serve` and 20 runs, while `engine migrate` applies `002` | It took 0.03 seconds. All 400 steps succeeded at the first attempt, 16 of the 20 runs started after it, and the new engine went on with the same database |
| The race detector on `core/policy`, `core/config`, `core/upkeep`, and the tests of `core/worker` that changed | No race |
| The tests of locks in `core/internal/db`, six times | Pass |
| 19 breaks of the new code, one at a time in scratch copies | All caught. One was not at first, and has a test now |
| The README's new commands for pings and webhooks | They work |
| `go mod tidy -diff` in every module | No difference |
| `make test`, `make generate` and `make generate-check` themselves | **Not run:** there is no Docker daemon. I ran the commands inside them |
| CI | **Not run yet.** It runs on pull requests and on `master` |

## Not done

- **Sessions 2 and 3.** No gate, no approval step, no `engine approvals`, and no link in a ping.
- **`approval` steps and `require_approval`** are refused, as before.
- **The user `admin`** is not made by any command yet. Only the statement for it is there.

## Open questions

One, and it does not block session 2: **may a policy with rules come into force before session 2?** Now it may, with the line that says so. If this version is going to run anywhere before session 2 is merged, refusing such a policy would be safer.
