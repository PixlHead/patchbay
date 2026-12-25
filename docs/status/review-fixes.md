# Fixes for the review's top five

As of 25 December 2026, on branch `claude/serene-meitner-91cg6n`, from `origin/master` at `d68c3d8`. These are the five findings that [the review](../reviews/2026-12-25.md) calls most worth fixing. The owner asked for them.

## What was done

| Finding | Change |
| --- | --- |
| 1. Ctrl-C does not stop `engine credentials` while it waits for a value | One line in `cmd/engine/main.go`. The first signal still ends the context, and **the second one now ends the program.** `TestSecondSignalStopsTheEngine` builds the engine and sends it real signals |
| 4. Guards in the SQL | More checks in `TestCancel`, `TestOverdue`, `TestApprovals` and `TestConcurrencySlot`. "A second cancel request returns no row" now asks while the run is still running |
| 5. Steps inside other steps | `TestDefaultsReachEveryStep` and `TestStepInsideAnother` are new, and `TestModules` has more cases |
| 6. `https` in the discord node | `TestNoConnection` tries both schemes |
| 7. The ssh handshake | The fake server waits for the node's first byte before it cancels |

Only `main.go` changed outside the tests. Nothing under `spec/` changed.

## Checks

| Check | Result |
| --- | --- |
| The command of `make test`, on an installed Postgres 16.16 | Pass, all 15 packages |
| `go vet`, with and without the tag `testkit` | Pass |
| Nine conditions removed from the SQL, one at a time | All caught |
| Thirteen breaks for findings 1, 5 and 6, one at a time | All caught |
| The ssh node without the line that closes the connection | Caught 8 of 8 times, where it was 2 of 8 before |
| The race detector on the five packages with changes | Pass |
| `make generate-check` | **Not run.** There was no Docker, and no SQL changed |

## Not done

- The other 17 findings.
- The first Ctrl-C still seems to do nothing while the command waits for a value. Stopping at once needs a read that can be interrupted.

## Open questions

None.
