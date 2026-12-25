# Answers to the review's questions on `spec/`

As of 25 December 2026, on branch `claude/serene-meitner-91cg6n`, from `origin/master` at `436e394`. The review of `master` asked the owner four questions, A to D. The owner approved the proposed answer to each.

| Question | Answer | State |
| --- | --- | --- |
| A. How does a cancelled run end if it was still queued? | `FinishRun` also accepts a queued run, but only to cancel it | **For M5.** Recorded in "Left for later" of [the M3 design](../design/m3-running.md) |
| B. May a late worker undo "sent" on a ping? | No. Both statements that report on a ping check `attempts` | **For session 4 of M3.** Recorded under "Pings" there |
| C. Should the schema check the names of credentials? | Yes, with the pattern of the `credentials` table | **Done here** |
| D. May outdated wording be corrected? | Yes | **Done here** |

## What changed

- **`workflow.schema.json`:** a new `credential_name`, used for the credentials of a step, of an agent's tool and of a webhook. The descriptions of `switch`, `foreach` and `loop` say "in a scope of its own" where they said "as a child run" (D17). `output` no longer mentions a parent workflow.
- **`queries.sql`:** the header says how the Go code is made. No statement changed. The generated file has the same comment.
- **The engine's message** for a wrong name says which names are allowed.
- **The checks:** three wrong names and one name of 63 characters, in `validate_spec.py` and in Go. A Go test compares the pattern with the one in `001_init.sql`.

**A definition with a name such as `Ops SSH` can no longer be saved.** It could never have run, because no such credential can be stored. Versions that are already saved stay as they are.

## Checks

| Check | Result |
| --- | --- |
| The command of `make test`, on an installed Postgres 16.16 | Pass, all 15 packages |
| `go vet`, with and without the tag `testkit` | Pass |
| `validate_spec.py` | All checks passed |
| The generated code, with sqlc 1.32.0 built from source | Matches. `make generate-check` itself was **not run**, because there was no Docker |
| The approved M3 patch | Still applies |
| `spec/checks/db_test.py` | **Not run.** No statement changed |

## Open questions

None from this work.
