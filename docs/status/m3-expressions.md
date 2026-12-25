# M3 session 1: the SQL and expressions

As of 25 December 2026, on branch `claude/m3-session-1`, from `origin/master` at `db2ef05`. This is session 1 of the four in [the design of M3](../design/m3-running.md#the-sessions). **Both items on its "Done when" list pass.** Nothing calls the new code yet: sessions 2 to 4 do.

## What was built

- **The SQL.** [m3-running.patch](../design/m3-running.patch) is applied to `spec/db/queries.sql` exactly as approved, and the Go code is generated from it. Nothing else under `spec/` changed.
- **`Resolver`** in `core/definition/resolve.go` evaluates the expressions of a run. It takes what `ReadRun` or `LockRun` and the steps of the scope return.
  - `Condition` is for `if`, and `Value` for any JSON value, such as `output`.
  - `Params` is for a step's `with`: it evaluates, fills in the manifest's defaults and checks the result against `params`.
- **`now()`** is the time of the database transaction, in UTC. The checks on saving and the run compile an expression with the same function.
- **`engine validate` refuses a function without its brackets**, at any depth: `${now}` and `${len}`, but also `${[now]}` and `${map(input.x, now)}`, which gave nulls.
- **`bad_expression` and `unknown_node`** are reserved in the `sdk`, and are in the table of codes in the M2 note.

**One fault fixed on the way.** `${trigger.id == 'nightly'}` passed validation, but would have failed in every run that a person starts, because the id is null there. The same went for `run.failed_step` outside `on_failure`. Both now compare as expected. In return, validation no longer notices a sum such as `${trigger.id + 1}`.

## "Done when"

| Item | Test | Result |
| --- | --- | --- |
| Every statement passes its plan | `core/internal/db/running_test.go`, with the plan's numbers. `GetWorkflow` is in `TestGetWorkflow`, and `RequestCancel` in `TestCancel`. `TestEveryStatement` calls each statement | Pass |
| `now()` equals the database's time with the machine in another time zone | `TestNowIsTheTimeOfTheDatabase`, in processes of their own in Kathmandu, St John's and UTC. Postgres compares the stored step input with its own `now()` | Pass |

## Other tests

| What | Test |
| --- | --- |
| The table of values | `TestValues`, `TestValueOfAnyShape` |
| Conditions, and what a run, a trigger and a step read as | `TestCondition` |
| Defaults, the check against `params`, and the three error codes | `TestParams` |
| Functions without brackets | `TestFunctionsNeedBrackets` |
| A result or an error is always something Postgres can hold | `FuzzValue` |

## Checks

| Check | Result |
| --- | --- |
| The command of `make test`, on an installed Postgres 16.16 | Pass, all 15 packages with tests |
| `go vet work`, with and without the tag `testkit` | Pass |
| The race detector on `definition`, `catalog`, `sdk` and `internal/db` | Pass |
| 44 breaks, one at a time: 20 in the SQL and 24 in the Go code | All caught |
| `FuzzValue`, 612,000 inputs | No failure |
| `go mod tidy -diff` in all seven modules | No difference |
| The generated code, with sqlc 1.32.0 built from source | Matches |
| `make db-up`, `make generate` and `make generate-check` as written | **Not run.** There was no Docker daemon |
| `spec/checks/db_test.py` on the changed SQL | **Not run** in this session |
| CI | **Not finished** when this was written. It runs on [pull request 21](https://github.com/PixlHead/patchbay/pull/21) |

No dependency is new.

## How some things were read

The design does not say these. The owner has confirmed the first. The others can be changed easily.

- **A condition that gives null fails the step** with `bad_expression`. Expr would take null for false, and a misspelt field would then skip a step without a word.
- **A whole number that would lose digits** can be passed on as it is. Counting with it is an error, not a rounded result.
- **Refused as `bad_expression`,** because JSON or Postgres cannot hold them: a division by zero, a text with `\u0000` or broken UTF-8, and an object whose names are not texts, as `groupBy` can give.

## Not done

- Sessions 2 to 4. The 13 open findings of [the review](../reviews/2026-12-25.md) are untouched, and none got in the way.
- An author can still ask for the machine's time zone, with `now().Local()` or `timezone("Local")`.

## Decided by the owner

On 25 December 2026, both questions of this session:

1. **An expression gets a time limit.** Expr has none. `${let a = 1..900; count(a, count(a, count(a, false) > 0) > 0)}` ran for 11 seconds, and from session 2 on that time is spent inside a transaction that holds locks on the run and its scope. Session 2 starts by proposing how to add the limit, and the owner decides on that proposal. Nothing of it is built here.
2. **A condition that gives null fails the step** with `bad_expression`, as the code does now.

## Open questions

None.
