# M0 query code

As of 23 December 2026, on branch `m0-queries`. This covers the generated query code only, so M0 is not finished.

## What was built

- **Generated code.** `core/internal/db` holds a Go function for each of the 57 statements in `spec/db/queries.sql`, made by sqlc 1.32.0 for pgx. sqlc accepted the file as it is, so nothing under `spec/` changed.
- **`make generate`** writes the code again after a change to the SQL. sqlc runs from its Docker image, so there is nothing to install.
- **`make generate-check`** fails when the committed code does not match the SQL. CI runs it.
- **`TestEveryStatement`** calls all 57 functions as `wf_engine` on a real Postgres and checks what they send and read. It fails if a statement is added and not called. It does not test the guarantees behind the statements; that is the port of `db_test.py`.

## Checks

| Check | Result |
| --- | --- |
| `make vet` and `make test` | Pass |
| All 57 generated functions run on Postgres 16.16 | Pass |
| `make generate-check` on the committed code | Pass |
| `make generate-check` after changing a statement in a scratch copy | Fails, as it should |
| `AgentUsage` when an agent has used more than 2,147,483,647 tokens | **Fails**, see below |
| The three CI steps on GitHub | **Not run.** The branch has not been pushed |

## Needs approval: a change to `queries.sql`

sqlc accepts the file, but it guesses some types wrongly. The fix is in [m0-queries-proposal.patch](m0-queries-proposal.patch) and has **not** been applied. It has two parts.

1. **Four casts on results.** This fixes a bug. sqlc reads the token sum in `AgentUsage` as a 32-bit number, so the call returns an error once the sum passes 2,147,483,647, and an agent's budget can no longer be checked. The cost in `AgentUsage` and the cancel flags from `Heartbeat` and `IsCancelRequested` come back with no type at all, so the compiler cannot catch a mistake with them.
2. **Casts removed from parameters** that are written straight to a column of the same type. They have no effect in Postgres, but they make sqlc drop the parameter's name. Without them, `FinishRun` takes `Output` and `Error` in place of `Column3` and `Column4`, which are easy to swap by accident.

The change was tried in a scratch copy: `TestEveryStatement` passes there, with a sum over 32 bits added to it. `db_test.py` was not run against it. Some parameters keep a numbered name, because their casts are needed.

It is cheapest to decide before the port of `db_test.py`, which will use these names throughout.

## Not done

- The port of `db_test.py`, the port of `validate_spec.py`, and the schema checks in CI.
- `docs/STATUS.md`, for the reason given in [m0-scaffold.md](m0-scaffold.md). The four questions there are still open.

## New tools

No new Go module. sqlc 1.32.0 (MIT) is used only to generate code.

## Good to know

- A nullable value uses pgx's own types, such as `pgtype.Text`. One left at its zero value is sent as NULL.
- JSON values are `[]byte` holding the JSON text.
- A fenced statement that returns no row gives `pgx.ErrNoRows`. That means the worker lost the step, and is not a failure.
