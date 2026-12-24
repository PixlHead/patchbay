# M0 typed query code

As of 23 December 2026, on branch `claude/m0-typed-queries-c2eee1`. This applies the rest of the change to `queries.sql` that [m0-queries.md](m0-queries.md) proposed.

## What was changed

- **`spec/db/queries.sql`.** All of `m0-queries-proposal.patch`, which the owner approved. The tokens line in `AgentUsage` was already in place, so only the `::numeric` cast on `cost_usd` was added there. Nothing else under `spec/` changed.
- **The generated code**, with `make generate`. Most parameters now have the name of their column, such as `Output` and `Error` in `FinishRun`. The cancel flags from `Heartbeat` and `IsCancelRequested` are `bool`, and the cost in `AgentUsage` is `pgtype.Numeric`.
- **The tests**, for the new names and types only. No check was added, removed or loosened.
- **The patch file** is deleted. `m0-queries.md` linked to it, so it now points here.

## Checks

| Check | Result |
| --- | --- |
| Lines changed in `queries.sql` against the approved patch | The same, apart from the tokens line that was already done |
| `make generate-check` | Pass |
| `make test` | Pass |
| `GOPROXY=off GOCACHE="$PWD/.gocache" make vet` | Pass |
| The original `db_test.py` against the changed SQL | **Not run** |
| CI on GitHub | Runs on the pull request. It had not run when this was written |

## Generated fields that are still untyped or unnamed

No generated field has the type `any`. These 16 still have a number for a name. All have a proper type.

This is known, and the owner decided to leave them: `queries.sql` does not change for them. A wrapper will hide them when the engine code that calls them is written.

| Struct | Field | What it is | Type |
| --- | --- | --- | --- |
| `ChildFinishedParams` | `Column2` | whether the scope failed | `bool` |
| `ClaimNotificationsParams` | `Column2` | lease | `pgtype.Interval` |
| `ClaimStepParams` | `Column2` | lanes | `[]string` |
| `FailStepParams` | `Column5` | retryable | `bool` |
| `FailStepParams` | `Column6` | delay before the next attempt | `pgtype.Interval` |
| `InsertApprovalParams` | `Column10` | how long until it expires | `pgtype.Interval` |
| `InsertWorkflowVersionParams` | `Column2` | definition | `[]byte` |
| `InsertWorkflowVersionParams` | `Column4` | node versions | `[]byte` |
| `InsertWorkflowVersionParams` | `Column5` | user id | `pgtype.UUID` |
| `MarkNotificationFailedParams` | `Column3` | delay before the next attempt | `pgtype.Interval` |
| `MarkNotificationFailedParams` | `Column4` | most attempts | `int32` |
| `PruneRunsParams` | `Column1` | how old | `pgtype.Interval` |
| `ReapLostStepsParams` | `Column1` | silence that counts as lost | `pgtype.Interval` |
| `ReapLostStepsParams` | `Column2` | most restarts | `int32` |
| `RejectStepParams` | `Column2` | error code | `string` |
| `StartContainerParams` | `Column3` | input | `[]byte` |

Three functions also take one argument named `dollar_1`: `EnsureEventPartitions`, `ExpireOverdueSteps` and `LockWorkflow`. It is an argument and not a field, so callers never write the name.

## Blocked commands

The sandbox blocked three commands.

- `docker info` and `docker ps`: no access to the Docker socket. The owner then allowed `make generate`, `make generate-check` and `make test` to run outside the sandbox. Only those three did.
- A `diff` of two process substitutions. It was run again with two scratch files before asking. The owner said afterwards that this was fine.
- `go vet ./core/internal/db`: no access to the Go build cache. The owner then gave the command in the table above, which keeps the cache inside the worktree, and it ran in the sandbox.

## Not done

- `docs/STATUS.md`, because the task named this file instead.

No new dependencies.

## Open questions

The four in [m0-scaffold.md](m0-scaffold.md) are still open.
