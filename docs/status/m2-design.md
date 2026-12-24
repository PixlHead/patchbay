# M2 design note

As of 23 December 2026, on branch `m2-design`. This is the design gate of M2 only. No code was written, and M2 waits for a review of the note and then the owner's approval.

## What was written

[docs/design/node-interface.md](../design/node-interface.md) covers the Go interface, registration, the embedded manifest, how parameters and credentials reach a node, the credentials store, the error type, and `discord.send_message` as the example. It ends with what was chosen and what was rejected, and a table that maps each constraint under M2 to its place in the note.

[docs/design/m2-node-interface.patch](../design/m2-node-interface.patch) holds every change the note proposes under `spec/`. **It is not applied.**

- `queries.sql`: `InsertCredential`, `GetCredential`, `ListCredentials`, `UpdateCredential`, `DeleteCredential` and `InsertStepLogs`, and three lines in the header on which of them share a transaction.
- `ssh.manifest.json`: the required credential field `known_hosts`, and the required output field `truncated`.

## Checks

| Check | Result |
| --- | --- |
| The example, copied from the note, compiled with a throwaway version of `sdk` outside the repository | Compiles, `gofmt` and `go vet` clean |
| The same example against a fake Discord: success, 429, 404, an unreadable answer, no connection, a bad URL | The output, code and retryable flag are as the note says |
| Go's own HTTP errors contain the webhook URL; the example's errors do not | Confirmed |
| `sdk.Secret` printed in ten ways, also inside an unexported field | The value never appears |
| The gaps in `queries.sql` that the note names | Confirmed by reading the file |
| `git apply --check` with the patch | Applies to this branch |
| sqlc 1.32.0 on the patched SQL, in a scratch copy | Accepts all six statements, and changes no code of the other 57. On the unpatched SQL it gives the committed code |
| `go vet` on the generated code and `cmd/engine`, with the patch | Pass |
| The tests of `speccheck`, `catalog`, `definition` and `sdk/manifest`, with the patch | Pass |
| The new statements on a real Postgres | **Not run.** The sandbox blocks the connection. They have only been parsed and type-checked by sqlc |
| `make test` | Not run. Nothing outside `docs/` was changed |

The throwaway code is not in the repository. The filter, the start-up checks and the credentials store are described only, and were not tried.

## Not done

- Everything under "Build" in M2.
- Nothing under `spec/` was changed.
- `docs/STATUS.md` was not touched, because the task named this file.

## An error along the way

`git branch -m m2-design` renamed the branch and then failed with `could not lock config file .git/config`. That step only moves a branch's own settings, and the old branch had none. Nothing was left undone, and it was not retried.

## Open questions

The owner has answered these provisionally, to be confirmed against the patch:

1. Six new statements in `queries.sql`: yes, in principle.
2. A required field `known_hosts` in the credential type `ssh.key`: yes.
3. Cutting long output of `ssh.exec`, with a flag `truncated`: yes.

## For the build of M2

- `TestEveryStatement` fails once the patch is applied, until it calls the six statements.
- `db_test.py` prepares every statement it finds, so it covers the new ones without a change, but it does not run them.

M2 depends on M1, and saving definitions is not merged yet, so the build of M2 has to wait for that as well as for the approval.

The note also lists three gaps that M3 will meet. The questions in [m0-scaffold.md](m0-scaffold.md) and [m1-validation.md](m1-validation.md) are still open.
