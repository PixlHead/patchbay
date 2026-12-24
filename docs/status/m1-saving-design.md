# M1 saving, the design

As of 23 December 2026, on branch `m1-saving-design`. This is a design only.

**Since then:** the owner has approved the whole note and the patch, and answered questions 1 and 2 below. Saving is built; see [m1-saving.md](m1-saving.md).

## What was written

- [m1-saving.md](../design/m1-saving.md): how a save works, which version becomes current, the event types, and how the next schedule slot is computed.
- [m1-saving.patch](../design/m1-saving.patch): eight statements for `spec/db/queries.sql`, with a test plan for each. It was not applied on this branch.

No engine code was written, and nothing under `spec/` was changed.

## Checks

| Check | Result |
| --- | --- |
| The patch applies to `spec/db/queries.sql` | Pass (`git apply --check`) |
| The new statements through sqlc 1.32.0, on a scratch copy with the patch applied | Pass |
| The test plan in the patch (29 tests), as `wf_engine` on Postgres 16.16 | Pass |
| The existing tests of `core/internal/db`, on the same copy | One fails, as expected: `TestEveryStatement` names the eight statements it does not call yet. The rest pass |
| The slot times in the note, from a throwaway Go program | Computed, and they match the rule |
| How Go writes large numbers in its canonical form | Tried. It rounds, so the note adds a rule |
| `engine validate` on a file with four of the problems in "What must be refused first" | It called the file valid, so the gaps are real |
| `make test`, `make vet`, `make generate-check` in this branch | Not run; no code or SQL changed |

The throwaway program and the tests of the new statements are not in the repository. They were written into it with the build.

## Blocked commands

`docker ps` was blocked by the sandbox: `permission denied while trying to connect to the docker API`. It was run to see whether the development Postgres was up. The owner then allowed Docker outside the sandbox for testing the SQL. The sandbox also blocks the port of the development Postgres (`nc -z 127.0.0.1 54316` fails while the server is up), so the tests ran in a container on its network. The server was already running and was left running.

Three smaller blocks, all in the sandbox:

- `go vet ./core/internal/db`, in the scratch copy: no access to the Go build cache. It was run again with `GOCACHE` in the temporary folder, without asking first.
- `mktemp -d`: `Operation not permitted`. A folder in the scratchpad was used instead.
- `git init` in the home folder, by mistake, because the `mktemp` before it had failed. Nothing was created.

## Decided by the owner

On 23 December 2026, and recorded in the note:

- Saving an older definition again brings its old version back: approved.
- Clock changes: approved. A set-hour job runs exactly once, an hourly job every real hour.
- Layout saves write no event.
- The extra checks in `engine validate`: approved. `m1-checks` already has those on cron lines and time zones, so three are new.

## Open questions

1. **Answered: approved as written, casts included.** The eight statements wait for a review. `m0-typed-queries` merges first. `origin/master`, as last fetched, already has it (9fd5e8b), and the patch still applies there. That work removed casts such as `$2::jsonb`, so that the Go fields get real names. The review should decide whether the casts in `SaveLayout` and `DeleteTriggers` go too. The patch was tested only on the older file.
2. **Answered: both must match, so it is refused.** The note and `m1-checks` read one kind of cron line differently: a day of the week that starts with `*` but is not a plain `*`, together with a day of the month. For `0 0 30 2 */2`, the note says both must match, so it never comes. `checkCron` says either is enough, and accepts it. One rule is needed before the slot function is written. This is from reading the code, not from running it.
3. The four questions in [m0-scaffold.md](m0-scaffold.md) and question 2 in [m1-validation.md](m1-validation.md), on `now()` in expressions, are still open.

## Good to know

- In a deadlock between a save and the clock, Postgres may stop either one, so M5's clock must retry too.
- `TestEveryStatement` fails until each new statement is called in it.
- `docs/STATUS.md` still does not exist. The task named this file instead.
- No new dependency is proposed.
