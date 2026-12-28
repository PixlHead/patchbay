# Status

As of 28 December 2026. Each session writes its own report in `docs/status/` and adds a line here.

**Where things stand:** M0, M1 and M2 are done. The engine has the nodes `ssh.exec` and `discord.send_message`. It can check and save workflows and store credentials. It can start a run (`engine run`) and cancel one (`engine cancel`), but nothing carries out the steps yet, so a run waits. That is the rest of M3, of which sessions 1 and 2 of 4 are done.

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
| M2 | [m2-credentials.md](status/m2-credentials.md) | The credentials store, the key file, the filter and `engine credentials` |
| M2 | [m2-ssh.md](status/m2-ssh.md) | The node `ssh.exec` |
| M2 | [m2-discord.md](status/m2-discord.md) | The node `discord.send_message` |
| M2 | [m2-close.md](status/m2-close.md) | Registering both nodes, and M2's whole "Done when" list |
| M3 | [m3-design.md](status/m3-design.md) | The design of running a workflow |
| M3 | [m3-expressions.md](status/m3-expressions.md) | Session 1: the SQL for running a workflow, and resolving expressions |
| M3 | [m3-run.md](status/m3-run.md) | Session 2: the limit on expressions, `core/run`, `engine run` and `engine cancel` |
| M3 | [m3-run-fixes.md](status/m3-run-fixes.md) | Fixes for the four findings of the review of session 2 |
| Spec | [spec-answers.md](status/spec-answers.md) | The owner's answers to the four questions on `spec/` from the review of 25 December |
| Review | [review-fixes.md](status/review-fixes.md) | Fixes for the five findings most worth fixing |

**Next:** session 3 of M3, as [the design note](design/m3-running.md#the-sessions) lists it: `core/worker` and `engine worker`. It brings the pool of pgx and its dependencies.

**Review:** [2026-12-25.md](reviews/2026-12-25.md) covers `master` at `55707a5`. Findings 1, 4 to 7, 17 (in part) and 18 to 22 are fixed. The rest are open, and none of them blocks M3.

**Review of session 2 of M3:** [2026-12-27-m3-session-2.md](reviews/2026-12-27-m3-session-2.md). Four findings, all fixed. The owner has also decided that a failed run names the step that caused the failure, and that is built.

**Review and stress test of everything so far:** [2026-12-28.md](reviews/2026-12-28.md). Three new errors, and all need unusual input. Number 1 (one run can stop the reaper) is fixed. Number 2 (no limit on error messages) belongs in session 3. Number 3 (the limit on work does not cover the input schema) is open and matters more from M5 on.
