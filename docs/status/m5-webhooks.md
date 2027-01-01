# M5 session 3: webhooks

As of 31 December 2026, on branch `claude/adoring-ride-d6mxu6`, from `master` at `3608f99`, which has pull request 36. This is the last of the three sessions in [the design of M5](../design/m5-triggers.md#the-sessions). **Every item on its "Done when" list passes, and so does [M5's whole list](#m5s-done-when-list).**

## What was built

- **The receiver, `core/webhook`.** It decides who may call, reads the call, starts the run and answers. `core/run/webhook.go` stores the run, on top of `create`, as schedules do.
- **`PATCHBAY_LISTEN`** says where `engine serve` receives webhooks. A wrong address stops it before it does anything. Webhooks have 10 database connections of their own.
- **`engine.webhook_secret`,** a type of credential that every build has.
- **Refused calls** give an event `webhook.rejected` and a line for the operator, at most one a minute for each trigger and reason.
- **Three checks on saving:** `hmac_sha256` with `GET`, a header name that no call can have, and a `dedupe_header` that is the header with the token.
- **The README** has a section on webhooks.

Nothing under `spec/` changed, and there is no new dependency.

## "Done when" of this session

| Item | Test | Result |
| --- | --- | --- |
| The webhook item of M5's list | See [below](#m5s-done-when-list) | Pass |
| A flood of calls while steps run loses no worker | `TestProcesses/a_flood_of_calls`: 200 callers for 20 seconds, a quarter of them with 1 MiB that is slow to check | Pass. The oldest heartbeat was 5.1 seconds old. They come every 5, and 30 is the limit |
| No secret in an event, a run or the output | `TestSecretsStayOut` looks in every table, line and answer. `TestProcesses/a_webhook` does so with real processes | Pass |

## M5's "Done when" list

| Item | Test | Result |
| --- | --- | --- |
| Two processes with a clock start one run per slot | `TestProcesses/a_schedule`, `TestTwoClocksOneSlot` | Pass |
| 30 missed slots give 10, 1, 0 and 30 runs, and the log names the others | `TestCatchUp` | Pass |
| No `catch_up`: the engine's setting, 10 unless changed | `TestCatchUpSetting`, `TestCatchUpFrom`, `TestProcesses/the_usual_catch-up` | Pass |
| The clocks change, both ways | `TestSlotsWhenTheClocksChange`, `TestListsAgreeWithNext` | Pass |
| A webhook with a bad signature is rejected and logged | `TestABadSignatureIsLogged`, `TestWhoMayCall`, `TestProcesses/a_webhook` | Pass |
| A repeated delivery id starts one run | `TestARepeatedDelivery`, and `TestProcesses/a_webhook` with two engines | Pass |
| Limit 1: a second start is queued, skipped or failed | `TestRunAndCancelCommands`, `TestEventsOfARunThatWaits`, `TestEventsOfARunThatIsSkippedOrFailed`, and `TestAnswersAtTheLimit` for webhooks | Pass |
| A run records its slot and its actual start | `TestRunOfASchedule`, `TestProcesses/a_schedule` | Pass |

## Different from the design

**Inputs are checked by a few calls at a time,** half as many as there are processors. The design allows 50 calls at once and counts 50 MiB for them. But while it is checked, 1 MiB of JSON can take 50 MiB. With 50 callers at an open webhook, the engine grew to **2.8 GB**. Now it stays at 0.33 GB and is faster: 169 such calls in 12 seconds and not 108. A call whose turn does not come within the 10 seconds for the database gets 503.

## How some things were read

The design does not say these, or not clearly. Each can be changed easily.

- **`wait` and a run that the limit failed:** 500 with `concurrency_limit`, like any failed run. A skipped one gives 202.
- **`wait` and a repeated delivery id:** 200 with the run and its status, at once. It does not give the output.
- **A cancelled run** has `null` as its `error`.
- **`header: Authorization` written out** means the same as leaving it out, so the word `Bearer` is needed.
- **A header that comes twice** counts as missing, and a name that comes twice in a query is refused, as in a body.
- **A caller who sends the secret in the body or the query** gets `[secret]` in its place in the run's input. One who sends it as the delivery id is refused.
- **A caller who hangs up** after sending everything starts the run all the same.
- **A secret with a space or a new line at either end** is refused by `engine credentials add`. A new line from a file would make every signature look wrong.
- **A body that does not arrive in time** gets 400.
- **"One event a minute" holds for each `engine serve`.** When it stops, it also writes the counts that are left.
- **Too many calls at once, or no database,** gives a line for the operator but no event. The design has no reason for them, and the trigger may not be known.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container.

| Check | Result |
| --- | --- |
| The test command of `make test`, in parts | Pass, all 20 packages with tests |
| `go vet work`, without and with the tag `testkit` | Pass |
| The race detector on `core/webhook`, `core/run`, `core/credentials` and `core/catalog` | No race |
| 48 breaks of the new code, one at a time in scratch copies | All caught. Three were not at first, and the tests are stricter now. A fourth showed a line that did nothing, and it is gone |
| The commands in the README's new section, as written | They work |
| `go mod tidy -diff` in every module | No difference |
| `make test` and `make generate-check` themselves | **Not run:** there is no Docker daemon. The SQL and the generated code have not changed |
| The two Python scripts in `spec/checks` | **Not run,** as `spec/` has not changed. Their Go versions pass |
| CI | Pass, on [pull request 37](https://github.com/PixlHead/patchbay/pull/37) and on `master` at `0e9bda4`. It had not run yet when this report was written |

## Not done

- **Open connections are not limited,** only calls. A stranger can hold many connections for up to 5 seconds each without sending anything. The proxy in front should limit them.
- **100 broken queues could hide the others,** as [session 1](m5-limit.md#not-done) reported. This is unchanged.
- **M6** is not started.

## Open questions

None.
