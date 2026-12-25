# M2, closing

As of 25 December 2026, on branch `claude/serene-meitner-91cg6n`, from `origin/master` at `beff11f`. This registers the ssh and discord nodes, which were the last open part of M2. **Every item on M2's "Done when" list now passes.**

## What was done

- **`cmd/engine`** has both nodes in its one list. The normal binary accepts both examples and stores credentials of the types `ssh.key` and `discord.webhook`.
- **`TestManifestsMatchTheSpec`** is the test that the design asks for: each manifest in `spec/examples` must have a module with the same one, byte for byte. So it also fails when a module is missing from the list.
- **`TestModulesOfThisBuild`** now checks that both nodes are listed, and that both examples pass with the real modules.
- **`golang.org/x/text`** is v0.45.0 in `core/go.mod` and `cmd/engine/go.mod`, the version that the workspace already used.
- **The README and `docs/STATUS.md`** match the code again.
- **The design note** links to `nodes/discord/discord.go` in place of the draft that it showed, which had four faults.

This settles findings 18 to 21 of [the review](../reviews/2026-12-25.md). Nothing under `spec/` changed.

## M2's "Done when" list

| Item | Test | Result |
| --- | --- | --- |
| `engine nodes` lists every registered node with its capabilities | `TestNodesCommand`, `TestModulesOfThisBuild`, `TestTestkitBuild` | Pass |
| Start-up fails with a clear message on an invalid manifest | `TestFaults`, `TestBrokenModule` | Pass |
| A CI check shows `core` depends on no node module | `TestImports` | Pass |
| The ssh and discord nodes pass tests against local fake servers | All tests in `nodes/ssh` and `nodes/discord` | Pass |
| A test shows a credential's value never reaches a step input, an event or a log line | `TestValuesNeverReachTheDatabase` | Pass. The test does the work of a worker itself, because the worker comes in M3 |

## Checks

| Check | Result |
| --- | --- |
| The command of `make test`, on an installed Postgres 16.16 | Pass, all 15 packages |
| `go vet`, with and without the tag `testkit`, and on each module without the workspace | Pass |
| The race detector on `cmd/engine`, `catalog`, `credentials` and the three node modules | Pass |
| Breaks, one at a time: ssh not registered, discord not registered, a manifest that differs, `core` importing a node | All caught |
| The README with the normal binary: `migrate`, `nodes`, `validate`, `apply` for both examples, and `credentials` with `add`, `rotate`, `rotate --key` and `delete` | Works |
| `go mod tidy -diff` in all seven modules | No difference |
| The generated code, with sqlc 1.32.0 built from source | Matches. `make generate-check` itself was **not run**, because there was no Docker |
| A real SSH server or a real Discord webhook | **Not tried** here. The ssh node was tried against OpenSSH when it was built |

## Dependencies

None is new to the repository. `cmd/engine` now contains `golang.org/x/crypto` v0.62.0 and `golang.org/x/sys` v0.51.0 (both BSD-3-Clause), which came with `nodes/ssh`.

## Not done

Findings 2, 3, 8 to 17 and 22 of the review. None of them blocks M3.

## Open questions

None from this work. The questions in [m0-scaffold.md](m0-scaffold.md) are still open, and so is the one in [m3-design.md](m3-design.md), which needs an answer before M5.
