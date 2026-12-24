# M2, the credentials store

As of 24 December 2026, on branch `m2-credentials`, from `origin/master` at `7fc96b1`. This builds "How credentials reach a node" of [the approved design](../design/node-interface.md). M2 is not finished: `nodes/ssh` and `nodes/discord` are not built.

**No credential can be added with the normal binary yet.** The credential types come with the nodes, and it has none. The tests use the real ssh and discord manifests.

## What was built

- **`core/credentials`**
  - **The key file**, with AES-256-GCM. The name, the type and the `key_id` are bound to each ciphertext.
  - **`Add`, `Rotate`, `Reencrypt` and `Delete`**, each with its event in the same transaction.
  - **`Read`**, which returns the credentials for a step's slots together with the filter for that call.
  - **The filter**, for outputs, errors and log lines.
- **`engine credentials`** with `add`, `rotate`, `rotate --key` and `delete`. A value comes from standard input only.
- **The check on a value:** a field that the type does not list is refused, and so is anything but a string, also where the type's schema would allow it.
- **`core/catalog`** now also finds a credential type by name, such as `ssh.key`.
- The README has a section on credentials. `.gitignore` has `credentials.key`, the file name in its example.

## M2's "Done when" list

| Item | State |
| --- | --- |
| A test shows a credential's value never reaches a step input, an event or a log line | Done, as far as M2 goes: `TestValuesNeverReachTheDatabase` |
| The ssh and discord nodes pass tests against local fake servers | **Not built** |
| The other three | Done before, see [m2-sdk.md](m2-sdk.md) |

The test runs a node that puts its credential into its output, its error, a panic and all three log streams. It then searches every column of every table for the values, also in hex and base64. Without the filter, the same test finds them in outputs, errors, events and log lines, so the search does work.

**The worker does not exist yet.** The test itself does what a worker will do, with the real statements. M3 has to send everything through the filter too, and should run this test against the real worker.

## What the tests show

| What | Test |
| --- | --- |
| Each change writes exactly its event: name, type and `key_id`, nothing else | `TestLifeOfACredential` |
| When the event fails, the change is undone, for all four commands | `TestNoChangeWithoutItsEvent` |
| `rotate --key` changes all credentials or none | `TestReencryptAllOrNone` |
| A value replaced during `rotate --key` is not lost | `TestRotateDuringReencrypt` |
| `bad_credential`: missing, wrong type, copied or changed row, lost or replaced key, and a value that no longer fits its type | `TestReadErrors`, `TestStoredValueNoLongerFits` |
| Unlisted fields and values that are not strings are refused | `TestCheck`, `TestRefused` |
| No message shows a value, a key or a wrong argument | `TestCheck`, `TestKeyFile`, `TestCredentialsCommand`, `TestCredentialsUsage` |
| The filter, and what it misses | `TestFilterText`, `TestFilterOutput`, `TestFilterError` |

## Checks

| Check | Result |
| --- | --- |
| The whole suite, on Postgres 16.16 | Pass |
| `core/credentials`, `core/catalog` and `cmd/engine` with the race detector | Pass |
| `go vet` for both builds, and on `core`, `cmd/engine` and `sdk` each on its own | Pass |
| 24 parts of the new code broken one at a time, in scratch copies | All caught. One was missed at first, that the `key_id` is bound to the ciphertext, and now has a test |
| The key file command in the README, then `rotate --key` and `delete` with the normal binary | Work |
| The `jq` line in the README | The JSON is right. The normal binary then refuses it, because it has no type `ssh.key` |
| `make test` and `make generate-check` | **Not run.** Docker is not running here. The tests ran with the command from `make test`, on a local Postgres of the same version. No SQL and no generated code changed |
| CI on GitHub | **Not run.** It runs on pull requests and on `master` only |

## How some things were read

- **A key** is 32 bytes in base64. The note does not give a form.
- **"A file that other users can read"** means any permission for the group or for others. Unless told otherwise, Docker mounts secrets with mode 0444 and Kubernetes with 0644, and those are refused.
- **`Read` checks the value against its type again.** If a new version of a module adds a required field or drops one, the step fails with `bad_credential` until the value is replaced.
- **A lost database is not `bad_credential`.** `Read` returns it as an ordinary error, because the step is not to blame.
- **`rotate <name>` does not decrypt the old value,** so it also works when the old key is lost.
- **A number in an output that contains a credential's value** is replaced too, and becomes a text.
- **An error code that contains a value** becomes `node_error`.
- **`add` and `rotate` warn about a short value** without counting the space around it. A file read by `jq` ends with a line break, which a node may cut off.

## Not done

- `nodes/ssh` and `nodes/discord`.
- The log writer, which waits for M3 as asked.
- Replacing text that Postgres refuses with `�`. It was not part of this task, and M3 needs it.
- `docs/STATUS.md` was left alone, as asked.

## Dependencies

None is new.

## For M3

- **Filter first,** then cut long lines and replace what Postgres refuses. A value that was changed or cut before is not found. Log lines must be whole when they reach the filter.
- **A running worker does not know a new key.** If it reads the key file only at start-up, every step with a credential fails after `rotate --key` until the worker restarts. Either the worker reads the file again when it meets an unknown `key_id`, or every worker gets the new key before `rotate --key` runs.

## Open questions

1. **Is refusing key files that the group can read right for containers?** The note asks for it, and it was built that way. The other choice is to allow the group to read, which Kubernetes needs when the engine does not run as root.
