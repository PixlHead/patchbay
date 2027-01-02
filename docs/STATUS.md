# Status

As of 2 January 2027. Each session writes its own report in `docs/status/` and adds a line here.

**Where things stand:** M0 to M5 are done. Workflows of node steps run from start to end and survive a crash: `engine serve` carries out the steps, picks up those of a worker that died and sends pings to Discord. `engine worker` adds workers, `engine run` starts a run and `engine cancel` stops it. Every item on M3's "Done when" list has [a named test](status/m3-serve.md#m3s-done-when-list). `switch`, `foreach`, `loop` and `wait` run at any depth, and `engine serve` has a clock for them. M4's list has [its named tests](status/m4-foreach-loop.md#m4s-done-when-list) too. Runs also start by themselves, from schedules and webhooks, and a workflow can limit how many of its runs there are at once. M5's list has [its named tests](status/m5-webhooks.md#m5s-done-when-list) as well. Of M6, sessions 1 and 2 are done: the config file, the policy, and **steps that wait until a person has approved them**. What is left of M6 is the function for the tool calls of agents, remembered approvals, and the text and link of the ping.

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
| M3 | [m3-worker.md](status/m3-worker.md) | Session 3: `core/worker` and `engine worker` |
| M3 | [m3-serve.md](status/m3-serve.md) | Session 4: lost steps, time limits, the pings, `engine serve`, and M3's whole "Done when" list |
| M4 | [m4-design.md](status/m4-design.md) | The design of containers, and a patch for the SQL. Both approved |
| M4 | [m4-groundwork.md](status/m4-groundwork.md) | Session 1: the SQL for containers, finding a step by its path, and reading outputs only when they are named |
| M4 | [m4-switch-wait.md](status/m4-switch-wait.md) | Session 2: `switch`, `wait`, closing what is open inside a container, and the clock |
| M4 | [m4-foreach-loop.md](status/m4-foreach-loop.md) | Session 3: `foreach`, `loop`, the limits on one transaction, and M4's whole "Done when" list |
| M5 | [m5-design.md](status/m5-design.md) | The design of triggers, and a patch for the SQL. Both approved |
| M5 | [m5-limit.md](status/m5-limit.md) | Session 1: the SQL for triggers, the limit on runs at once with its queue, and the limit on checking an input |
| M5 | [m5-schedules.md](status/m5-schedules.md) | Session 2: schedules, catching up missed slots, and the check of a schedule's input on saving |
| M5 | [m5-webhooks.md](status/m5-webhooks.md) | Session 3: webhooks, and M5's whole "Done when" list |
| M6 | [m6-design.md](status/m6-design.md) | The design of approvals, policy and the config file, and a patch for `spec/`. Both approved |
| M6 | [m6-config.md](status/m6-config.md) | Session 1: the SQL for approvals, the config file, `engine policy`, and the setting for restarts |
| M6 | [m6-approvals.md](status/m6-approvals.md) | Session 2: gates on node steps, the approval step, answers and expiry, and `engine approvals` |
| Spec | [spec-answers.md](status/spec-answers.md) | The owner's answers to the four questions on `spec/` from the review of 25 December |
| Review | [review-fixes.md](status/review-fixes.md) | Fixes for the five findings most worth fixing |

**After M4,** CI passed on the pull requests and failed on `master`, twice:

- **`TestStormOfOutages`, at `879e4ab`: the test.** It cut the connections of the workers until every run had ended, and on a busy machine nothing gets through between two cuts. Now the outages stop after 5 seconds at the latest, and every run must end after that.
- **`TestAReaperBetweenTwoReports`, at `5605d04`: the engine.** Two workers that report on steps the reaper has just taken could keep it from the run until their retries were used up. The random pause from session 3 of M4 helped only if both workers paused at the same moment. With a second between them, the reaper waited 23 seconds, 4 times out of 4. Now a report that was stopped to end a deadlock asks for the run alone the next time. It waits in line and holds nothing, so each worker loses once at most. The test now has that second between them.
- **`TestStormOfAllTypes`: a time limit that was too short.** It had 50 seconds, and did not end in time when three suites ran at once. It has 3 minutes now.

**Next:** [session 3 of M6](design/engine-config.md#the-sessions), once session 2 is merged: the function for tool calls, remembered approvals and `--once`, the text and the link of the ping, and M6's whole "Done when" list. M8, the HTTP API, could also begin, with a design note of its own.

**Changed for operators in session 2 of M6:** the rules of the policy are enforced now. Runs that started before the upgrade keep the policy they started with, and it has an effect from then on. Stop every older `engine serve` and `engine worker` first, because all must be from the same build.

**Changed for operators in session 1 of M6:** `PATCHBAY_CATCH_UP`, `PATCHBAY_LISTEN` and `PATCHBAY_PING_CREDENTIAL` are gone. `engine serve` refuses to start while one is set. [The config file](../README.md#the-config-file) takes their place.

**Decided for M6:** a remembered approval lasts for the rest of that run, and it covers agents' tools only, not a gated step repeated in a `foreach`. The approver is `admin` until there are users. From then on, a decision names the user who made it. [All 19 answers](design/engine-config.md#the-owners-decisions) are in the note.

**Decided for M5:** runs that a trigger starts may use every node, also those with capabilities. See [the first policy](design/m3-running.md#the-first-policy).

**Review:** [2026-12-25.md](reviews/2026-12-25.md) covers `master` at `55707a5`. Findings 1, 3 to 7, 17 (in part) and 18 to 22 are fixed. The rest are open, and none of them blocks M3.

**Review of session 2 of M3:** [2026-12-27-m3-session-2.md](reviews/2026-12-27-m3-session-2.md). Four findings, all fixed. The owner has also decided that a failed run names the step that caused the failure, and that is built.

**Review and stress test of everything so far:** [2026-12-28.md](reviews/2026-12-28.md). Three new errors, and all need unusual input. Number 1 (one run can stop the reaper) is fixed. Number 2 (no limit on error messages) is fixed in session 3. Number 3 (the limit on work does not cover the input schema) was worse than reported, because ordinary schemas were enough. It is fixed in session 1 of M5.
