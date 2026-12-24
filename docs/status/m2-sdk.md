# M2, the first part: the SDK

As of 24 December 2026, on branch `m2-sdk`, from `origin/master` at `7479abb`. This builds the first part of [the approved design](../design/node-interface.md). M2 is not finished.

**Until ssh and discord are built, the normal binary has no nodes.** `engine validate` and `engine apply` therefore refuse every workflow that uses one, both examples included. Before this branch they read the example manifests from files.

## What was built

- **The SQL.** [m2-node-interface.patch](../design/m2-node-interface.patch) is applied, and `make generate` has run. The Credentials block went in by hand before "Runs". The added and removed lines are exactly those of the patch. The lines that said approval was pending are corrected.
- **`sdk`**, as the note has it, with the standard library only.
- **`sdk/sdktest`**, with one function, `Run`. It calls a node as the engine will, with the manifest's defaults and time limit.
- **`catalog.New`**, with the five start-up checks. It replaces `catalog.Load` and lists every fault with its module and node.
- **`nodes/testkit`** with `echo`, `fail`, `sleep` and `crash`. Only a build with the tag `testkit` has them. `make test` uses the tag, and `make vet` checks both builds.
- **`engine nodes`** lists each node with its capabilities.
- **`--manifests` is gone** from `validate` and `apply`.
- **`core/testnodes`**, stand-ins for the ssh and discord nodes with their real manifests. The tests of `core` need them, because `core` may not import a node module (D5).

## M2's "Done when" list

| Item | State |
| --- | --- |
| `engine nodes` lists every registered node with its capabilities | Done: `TestNodesCommand`, `TestTestkitBuild` |
| Start-up fails with a clear message on an invalid manifest | Done: `TestFaults` compares whole messages. `TestBrokenModule` shows it for `nodes`, `validate` and `apply` |
| A CI check shows `core` depends on no node module | Done: `TestImports`, which `make test` runs. It also checks that node modules import only `sdk`, and that the normal binary has no testkit |
| The ssh and discord nodes pass tests against local fake servers | **Not built** |
| A test shows a credential's value never reaches a step input, an event or a log line | **Not built.** It needs the credentials store and the filter |

## The six statements

All ran on Postgres 16.16 as `wf_engine`. `TestEveryStatement` calls each one, and `core/internal/db/credentials_test.go` checks what they promise:

| Statement | What is shown |
| --- | --- |
| `InsertCredential` | A taken name gives no row and keeps the first value, also when two are added at the same moment |
| `GetCredential` | It still reads while another transaction has the rows locked |
| `ListCredentials` | Encrypting everything again never brings back an old value, whichever side comes first |
| `UpdateCredential` | `rotated_at` changes only with the value. A credential deleted and added again is left alone |
| `DeleteCredential` | It returns what was deleted, and no row the second time |
| `InsertStepLogs` | 5,000 lines keep their order. A batch with an unknown stream, or with arrays of different lengths, is refused whole |

## Checks

| Check | Result |
| --- | --- |
| `make test`, the whole suite | Pass |
| `make generate-check`, `make vet` | Pass |
| `go vet` on every module on its own | Pass |
| `sdk`, `core/catalog`, `nodes/testkit` and `cmd/engine` with the race detector | Pass |
| 21 parts of the new code broken one at a time, in scratch copies | All caught. One was missed at first, that names must match in upper and lower case, and now has a test |
| `FuzzLoad`, 177,000 inputs | No failure |
| `spec/checks/validate_spec.py` on the changed manifest | 106 checks pass |
| The note's `discord.send_message`, copied unchanged, with this `sdk` and a fake server, outside the repository | Works: success, 429, 404, cancelled, no connection |
| `spec/checks/db_test.py` | **Not run** |
| CI on GitHub | **Not run.** It runs on pull requests and on `master` only |

## How some things were read

- **`Node.Run` applies the part of the error table that it can see:** `node_error`, `panic`, `bad_params`, `bad_output`, and `bad_credential` when a credential does not fit the Go type. `timeout` and cancelling are left to the worker.
- **`sdktest` checks the end of the context only when the test ends it.** Cancelling a second call by itself would repeat the node's effect, and would not notice a node that ignores the context but is quick.
- **`sdktest` does not check values against the JSON Schemas,** because `sdk` has no validator. It does refuse missing and unknown parameters.
- **An embedded struct is refused** in the types P, C and O. The note does not mention them.
- **`crash` is `unsafe` and `sleep` is `safe`,** so M3 has one of each to lose a worker with.

## Not done

- The credentials store and its commands, `nodes/ssh` and `nodes/discord`, as asked.
- The test that each module's manifest is the same as the one in `spec/examples`. It comes with those modules.
- The filter that takes secrets out of what is stored, the writer that batches log lines, and replacing text that Postgres refuses. Nothing stores a node's result yet.

## Dependencies

None is new. `cmd/engine` now names `sdk` and `nodes/testkit` itself.

## Open questions

1. **Where should the filter be built?** The note does not say. Proposed: with the credentials store, because the last item on the "Done when" list needs both. The log writer then comes with the worker loop in M3.

For the credentials store: a credential type whose schema lacks `"additionalProperties": false` accepts fields that the manifest does not list, and these need not be strings. The start-up checks do not refuse that. Both example manifests have it.

Still open from earlier: the questions in [m0-scaffold.md](m0-scaffold.md), and question 2 in [m1-validation.md](m1-validation.md), which M3 needs.
