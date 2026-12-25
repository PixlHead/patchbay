# Status

As of 24 December 2026. Each session writes its own report in `docs/status/` and adds a line here.

**Where things stand:** M0 and M1 are merged. The first part of M2, the SDK, is complete on branch `m2-sdk`, which is not merged yet. Until the ssh and discord nodes are built, the normal binary has no nodes and refuses workflows that use one.

| Milestone | Report | What it covers |
| --- | --- | --- |
| M0 | [m0-scaffold.md](status/m0-scaffold.md) | Workspace, development Postgres, migration command, CI |
| M0 | [m0-queries.md](status/m0-queries.md) | Go code generated from `queries.sql` |
| M0 | [m0-db-checks.md](status/m0-db-checks.md) | The database checks in Go |
| M0 | [m0-schema-checks.md](status/m0-schema-checks.md) | The schema checks in Go |
| M0 | [m0-typed-queries.md](status/m0-typed-queries.md) | Real names and types in the generated code |
| M1 | [m1-validation.md](status/m1-validation.md) | Reading and checking definitions, `engine validate` |
| M1 | [m1-checks.md](status/m1-checks.md) | Checks on schedules, waits and JSON Schemas |
| M1 | [m1-saving-design.md](status/m1-saving-design.md) | The design of saving |
| M1 | [m1-saving.md](status/m1-saving.md) | Saving, `engine apply`, and M1's whole "Done when" list |
| M2 | [m2-design.md](status/m2-design.md) | The design of the node interface |
| M2 | [m2-sdk.md](status/m2-sdk.md) | The SDK, the start-up checks, the testkit nodes, `engine nodes`, and the SQL for credentials and step logs |
| Spec | [spec-answers.md](status/spec-answers.md) | The owner's answers to the four questions on `spec/` from the review of 25 December |
| Review | [review-fixes.md](status/review-fixes.md) | Fixes for the five findings most worth fixing |

**Next:** review and merge `m2-sdk`. What is left of M2: the credentials store, `nodes/ssh` and `nodes/discord`, as [the design note](design/node-interface.md) describes them.

**Review:** [2026-12-25.md](reviews/2026-12-25.md) covers `master` at `55707a5`. Finding 19 lists what is out of date on this page.
