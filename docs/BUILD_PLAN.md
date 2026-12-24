# Workflow engine build plan

As of 23 December 2026.

This plan takes the engine from spec files to a running system in eleven milestones, M0 to M10. Agents build one milestone at a time against the files in `spec/`, and stop for the owner at four design gates: M2, M6, M7 and M8.

## How to use this plan

The readers are coding agents working in the repository and the owner, who reviews their work and makes the decisions. In the repository this plan lives at `docs/BUILD_PLAN.md`.

- **One milestone per branch.** Start a milestone only when the ones it depends on are merged.
- **Done means shown.** Each milestone has a "Done when" list. Every item on it must be shown by a named test or by a command the owner can run.
- **Design gates.** M2, M6, M7 and M8 begin with a short design note in `docs/design/`. Write the note, stop, and build only after the owner approves it.
- **Stop and ask** when the spec is silent or contradicts itself, when a fixed decision looks wrong, or when a file under `spec/` needs to change.
- **Report at the end of every session:** what was built, which checks ran and their results, what was not done, and open questions. Report a failing check as failing.

## Fixed decisions

These 21 decisions are settled. Build to them, cite them by id in reports, and ask the owner before departing from one.

| Id | Area | Decision |
| --- | --- | --- |
| D1 | Platform | The engine is written in Go and is self-hosted. One Postgres database is the only datastore: no Redis, no broker, no second store. |
| D2 | Definitions | The JSON definition is the source of truth. Every editor compiles down to it and the engine reads nothing else. `ui` blocks never change behaviour. |
| D3 | Workflow shape | An acyclic graph. Steps run in order unless `needs` says otherwise. Step types: `node`, `switch`, `foreach`, `loop`, `agent`, `approval`, `wait`. Loops and agents are always bounded. |
| D4 | Expressions | Expr is the only expression language, written inside `${...}`. |
| D5 | Nodes | One Go module per node package, in this repository, registered at compile time. No runtime plugin loading. The core never imports a node's dependencies. |
| D6 | Capabilities | A fixed list of ten labels: `net.outbound`, `fs.read`, `fs.write`, `process.exec`, `remote.exec`, `external.read`, `external.write`, `external.delete`, `message.send`, `spend`. Node manifests declare them; policy acts on them. |
| D7 | Approval gates | Both the flow's author and the engine's policy can require approval. A flow can add a gate and can never remove one. No answer in time counts as a denial. The input shown to the approver is the input that runs. |
| D8 | Approval pings | The engine sends its own Discord pings through an outbox table. They are never routed through a workflow. |
| D9 | Remembered approvals | Once a person approves an agent's use of a tool, later calls of that tool by that agent do not ask again. How long that lasts is an open decision. |
| D10 | Event log | Append-only, enforced by the database. Kept forever, one partition a month; only the database owner can drop a month. The engine writes one event per state change, in the same transaction as the change. |
| D11 | Database roles | The engine connects as `wf_engine`, never as the owner. Migrations run as `wf_owner`. |
| D12 | Queue | The `steps` table is the queue. Workers share it, claim with `FOR UPDATE SKIP LOCKED`, and report results fenced by worker id and attempt number. |
| D13 | Crashes | A worker crash must not stop the system. A lost step goes back to the queue only if its node is `safe` or `keyed`, at most 3 times by default. Otherwise it fails with `worker_lost`. Either way it is logged and pinged. |
| D14 | Unsafe nodes | A step whose node is `unsafe` gets one attempt: no retry after an error and none after a crash. This may be relaxed later. |
| D15 | Agent tools | Opt-in. Each agent step lists its tools, the model sets only the parameters marked `$from_agent`, and every agent has a budget with `max_turns`. |
| D16 | Schedules | One run per schedule slot. Missed slots are caught up: the newest N, 10 by default, set per trigger with `catch_up` as a number, `none` or `unlimited`. All time comparisons use the database clock. |
| D17 | Runs and scopes | `runs` holds only what a person or trigger started. `scopes` holds the lists of steps inside a run. A step is identified by its path. |
| D18 | Versions and layout | Saved definitions are immutable versions. Canvas layout is stored apart, so moving a node never creates a version. |
| D19 | Web app | SvelteKit and Svelte Flow in `web/`, run as its own Node or Bun server. It reaches the engine only through the HTTP API and never touches Postgres. |
| D20 | Users | The first build has one admin user. Roles and more users come later. |
| D21 | Secrets | Secrets never appear in definitions, step inputs, events or logs. Credentials are encrypted with a key kept outside the database and are referred to by name. |

## What already exists

The design is written down as files under `spec/`, and no Go code exists yet. These files are the contract the build follows.

| Path | What it is | How it was checked |
| --- | --- | --- |
| `spec/schema/workflow.schema.json` | JSON Schema (draft 2020-12) for workflow definitions, version `v1alpha1` | 20 valid documents accepted and 64 broken ones rejected, with a Python validator |
| `spec/schema/node-manifest.schema.json` | JSON Schema for node manifests | Covered by the same run |
| `spec/examples/minimal.workflow.json` | The smallest valid workflow: one node step | Valid |
| `spec/examples/disk-cleanup.workflow.json` | A workflow that uses every step type, both trigger types and an agent | Valid; its steps and its agent tool match the manifests |
| `spec/examples/ssh.manifest.json`, `discord.manifest.json` | Manifests for `ssh.exec` and `discord.send_message` | Valid |
| `spec/db/000_roles.sql` | Creates the three database roles and the database; run once as a superuser | Applied on PostgreSQL 16 |
| `spec/db/001_init.sql` | 15 tables, the guard triggers, the monthly event log, the grants | Applied as `wf_owner` on PostgreSQL 16 |
| `spec/db/queries.sql` | 57 named statements the engine runs, with calling rules in its header | Every statement run by a test scenario |
| `spec/checks/validate_spec.py` | The schema checks | 106 checks pass |
| `spec/checks/db_test.py` | The database checks, with several connections at once | 202 checks pass |

What has not been checked, so the first milestones must check it:

- Nothing has been compiled or run as Go.
- `queries.sql` is laid out for sqlc but has not been through it.
- The 18 expressions in the disk-cleanup example were checked for the `${...}` form only, never compiled with Expr.
- The SQL ran on PostgreSQL 16 only.
- The rules a JSON Schema cannot express exist as a list in M1 and partly in `validate_spec.py`, not as engine code.
- Remembered approvals (D9) are not in the tables yet.
- The two check scripts were written for the sandbox they ran in. Treat them as the list of behaviours to port, not as scripts to run unchanged.

## Repository layout

One repository holds the engine, the nodes, the web app and the spec. The Go side is a workspace of small modules so that a node's dependencies never reach the core (D5).

```
go.work
spec/            the contract: schemas, examples, SQL, checks; also a tiny Go module that embeds them
core/            the engine library: definitions, validation, orchestrator, queue, clock, approvals, agents, API
sdk/             what a node author imports: the node interface, manifest types, test helpers
nodes/ssh/       one Go module per node package
nodes/discord/
nodes/testkit/   echo, fail, sleep and crash nodes for tests; no network
cmd/engine/      the binary: registers the nodes, reads the config, offers the subcommands
web/             the SvelteKit app (M9)
docs/            this plan, and one design note per design gate in docs/design/
```

- `core` imports `sdk` and `spec`, and nothing under `nodes/`.
- Each node module imports `sdk` only.
- `cmd/engine` imports `core` and the node modules it ships with.
- `web` talks to the engine over HTTP and shares only the files in `spec/`.
- SQL lives in `spec/db/` and nowhere else. Later migrations are added there as `002_...sql`, `003_...sql`.

The project has no name yet. Until the owner picks one, use a placeholder module path and keep it in one place so it can be renamed in a single commit.

## Working rules for agents

These rules apply in every milestone. Most of them protect a guarantee that is easy to break without noticing.

**The contract**

- Treat `spec/` as the contract. Never edit a spec file to make code pass.
- A needed spec change goes to the owner with the reason. It lands in the same commit as the updated checks.
- Build only what the milestone names. Items under "Out of scope" stay out.

**The database**

- Test database behaviour against a real Postgres, never a mock. Locking, ordering and constraints are the product.
- Use the statements in `queries.sql`. If one must change, for sqlc or for a bug, keep its behaviour and keep its test.
- Follow the calling rules at the top of `queries.sql`: a fenced statement that returns no row means the worker lost the step; take locks from the inside out; retry a deadlock; use READ COMMITTED.
- Every state change appends an event in the same transaction. A change with no event is a bug.
- Engine code connects as `wf_engine`. Only the migration command uses `wf_owner`.
- Run destructive SQL only against the test database.

**Safety**

- Never write a secret into a definition, a step input, an event, a log line or a test fixture.
- Never let a definition loosen a gate that policy requires (D7).
- Never let a model set a parameter that is not marked `$from_agent` (D15).

**Code and tests**

- Prefer the standard library. Name every new dependency in the report, with the reason and its licence.
- Take the current stable release of each tool, and pin it.
- Map each "Done when" item to a named test, and run the whole suite before reporting.
- Keep commits small, with a message that says what changed and why.

## Milestones

The engine core is one chain, M0 to M7. The HTTP API (M8) can start once M3 is merged, the web app (M9) once the API design is approved, and extra node modules any time after M2. M10 closes the first build.

```
M0 -> M1 -> M2* -> M3 -> M4 -> M5 -> M6* -> M7* -> M10
             |      |                               ^
             |      +-> M8* -> M9 ------------------+
             +-> more node modules (any time after M2, one module each)

* starts with a design note the owner approves
```

The top row is the order of the engine work. A branch downward marks the earliest point at which a side track can start.

### M0: Repository and tooling

Depends on nothing. The goal is a repository where one command proves the database behaves as specified.

**Build**

- The Go workspace and modules from the layout above, with CI that runs vet, the tests and the schema checks.
- A development Postgres, `000_roles.sql` applied once, and a migration command that applies the numbered files as `wf_owner` and records which have run.
- Go code generated from `queries.sql` with [sqlc using pgx](https://docs.sqlc.dev/en/latest/guides/using-go-and-pgx.html). Fix what the generator rejects without changing what a statement does.
- Go integration tests that port every scenario in `db_test.py`.
- Go tests that port every case in `validate_spec.py`, using a validator that supports draft 2020-12, such as [santhosh-tekuri/jsonschema](https://github.com/santhosh-tekuri/jsonschema).

**Done when**

- From a clean checkout, one command starts Postgres, applies the migrations and runs every test.
- The Go tests cover the same 202 database checks and pass on the Postgres version the owner picks.
- Both example workflows validate, and all 64 broken variants are rejected.
- A test connects as `wf_engine` and fails to update, delete or truncate `events`.

### M1: Definitions

Depends on M0. The goal is an engine that loads a definition, rejects a wrong one with a useful message, and stores a right one.

**Build**

- Go types for definitions and manifests.
- Validation in two stages: the JSON Schema first, then the seven rules below that a schema cannot express.
- Saving: strip the `ui` blocks, hash the rest, create a version only when the hash is new, store the layout apart, rebuild the trigger rows.
- The commands `engine validate <file>` and `engine apply <file>`. Until M2, manifests are read from files.

**The second-stage rules**

1. Step ids are unique within a scope, case ids within a switch, and trigger ids within a workflow.
2. Every name in `needs` is a step in the same scope, and the graph has no cycle.
3. Every `node` exists in a loaded manifest. Literal values in `with` match the manifest's `params`; values that come from expressions are checked when they resolve.
4. Every credential slot the node declares is bound, and no other slot is.
5. `$from_agent` appears only in an agent tool's `with`. Each required parameter of a tool is either fixed or handed to the model, and the tool's node is marked `agent_tool`.
6. `retry` is refused on a step whose node is `unsafe`, and a default retry is not applied to it (D14).
7. Every expression compiles with Expr and uses only names in reach: `input`, `run`, `trigger`, earlier `steps.<id>`, the foreach variable and index, and `loop.iteration`.

**Done when**

- Both examples save. Saving one twice creates one version, and changing only `ui` creates none.
- Each of the seven rules has a test with a definition that breaks it.
- Every expression in the examples compiles. If one does not, report it and leave the example as it is.
- Each error message names the step path and the rule.

### M2: Node SDK and first nodes

Depends on M1. This is a design gate: write `docs/design/node-interface.md` and wait for the owner's approval before building.

**The design must keep to these constraints**

- Nodes register at compile time. Each module embeds its manifest, and the engine validates every manifest at start-up.
- A node receives a context with its deadline and cancellation, its resolved parameters, its credentials by slot, an idempotency key (run id plus step path) and a logger that feeds `step_logs`.
- A node returns an output, or an error with a code and a retryable flag. It has no database access.
- The manifest's `idempotency` value sets `rerun_safe` on the step.

**Build**

- The `sdk` module.
- The credentials store: encryption with a key from outside the database, a `key_id` for rotation, and commands to add, rotate and delete a credential. No command prints a secret.
- `nodes/ssh` with `exec` and `nodes/discord` with `send_message`, matching the example manifests.
- `nodes/testkit` with echo, fail, sleep and crash nodes.

**Done when**

- `engine nodes` lists every registered node with its capabilities.
- Start-up fails with a clear message on an invalid manifest.
- A CI check shows `core` depends on no node module.
- The ssh and discord nodes pass tests against local fake servers.
- A test shows a credential's value never reaches a step input, an event or a log line.

### M3: Run a workflow

Depends on M1 and M2. The goal is the first end-to-end run: a workflow of node steps starts, runs on workers, survives a crash and leaves a complete log.

**Build**

- Starting a run from the command line with `engine run <workflow> --input <json>`. It creates the run, its top scope and its steps.
- Advancing a scope: order, `needs`, `if`, `on_error`, skipping, and resolving expressions when a step is queued.
- The worker loop: claim by lane, heartbeat, complete, fail and cancel. Workers wake on `LISTEN/NOTIFY` and poll as the fallback.
- Retries with backoff, time limits, and the reaper for lost steps (D13, D14).
- One event per state change, step logs, the run's output, and the `on_failure` scope.
- The outbox sender, with Discord pings for a lost worker and a failed run (D8).
- Two ways to run: `engine serve` runs everything in one process, and `engine worker --lanes <list>` adds workers.

**Done when**

- The minimal example runs end to end with testkit nodes.
- Two steps that need the same earlier step run at the same time.
- With several workers and 300 queued steps, every step runs exactly once.
- Killing a worker mid-step re-queues a step of a `safe` node, which then finishes, and fails a step of an `unsafe` node with `worker_lost` and a ping row.
- A late result from the killed worker is dropped.
- Cancelling a run stops a running step at its next heartbeat.
- For a fixed workflow, the sequence of event types in the log matches the expected sequence exactly.
- Stopping the engine mid-run and starting it again finishes the run.

### M4: Containers

Depends on M3. The goal is every step type except `agent` and `approval`.

**Build**

- `switch` with cases and a default.
- `foreach` with `concurrency`, `max_items` and `on_item_error`.
- `loop` with `until`, `max_iterations`, `delay` and `on_exhausted`.
- `wait` with `for` and `until`.
- Scopes, paths and fan-in as the tables define them (D17).

**Done when**

- Each container has tests for its success, failure and limit cases.
- A foreach over 20 items with concurrency 2 never has more than 2 scopes running.
- A loop stops at `max_iterations` and follows `on_exhausted`.
- Containers nested three deep finish correctly, and a failure at the bottom reaches the run.
- Step paths match the forms in `001_init.sql`, such as `check_hosts[2]/df`.

### M5: Triggers

Depends on M3. The goal is runs that start by themselves, on time and once.

**Build**

- Schedules: cron in the trigger's time zone, the next slot stored as an instant, the dedupe key per slot, and the `timed` lane.
- Catch-up after downtime as `catch_up` says, with skipped slots written to the event log (D16).
- Webhooks: routing by method and path; `hmac_sha256`, `bearer` and `none` auth; the dedupe header; the `ack` and `wait` responses.
- The workflow `concurrency` limit with `queue`, `skip` and `fail`.

**Done when**

- Two engine processes running the clock start one run per slot.
- After 30 missed slots, a `catch_up` of 10, 1, `none` and `unlimited` starts 10, 1, 0 and 30 runs, and the log names the skipped slots.
- A trigger with no `catch_up` uses the engine's setting, which is 10 unless changed.
- A daylight-saving change in one time zone produces the right slots in both directions.
- A webhook with a bad signature is rejected and logged, and a repeated delivery id starts one run.
- With a limit of 1, a second start is queued, skipped or failed as the definition says.
- A run records both the slot it belongs to and when it actually started.

### M6: Approvals and policy

Depends on M4. This is a design gate: write `docs/design/engine-config.md`, covering the policy rules by capability, the notifier settings, and the defaults for restarts and catch-up. It also needs the owner's answer on how long a remembered approval lasts.

**Build**

- The `approval` step, `require_approval` on steps and tools, and policy checks on capabilities for node steps and tool calls (D7).
- Asking: the step waits, and the approval row, the ping row and the event are written in one transaction. The step's input is fixed from that moment.
- Deciding from the command line for now, with `engine approvals list`, `approve` and `deny`. The API takes over in M8.
- Expiry, which counts as a denial.
- Remembered approvals (D9) as migration `002` in `spec/db/`, with a way for the approver to say "this once" instead.
- A link to the approval in the Discord ping.

**Done when**

- A definition cannot remove or weaken a gate that policy requires.
- After approval the worker receives exactly the input that was shown, and an attempt to change it in between fails.
- An approval that expires fails its step with `timed_out`.
- A second call of an approved tool by the same agent does not ask again, and a call of a different tool does.
- A ping that fails to send is retried, and a sent ping is not sent again in normal running.
- A disabled user cannot decide, and each decision records who made it.

### M7: Agents

Depends on M6. This is a design gate: write `docs/design/model-providers.md`, covering the provider interface and the provider profiles in the config. The owner names the first provider.

**Build**

- The provider interface, the first provider, and a scripted fake provider for tests.
- The agent as steps: each model call is a `model_turn` step and each tool call a `tool_call` step in the agent's scope, so a crash resumes mid-conversation.
- The tool description given to the model: the manifest's `params` minus every parameter the flow fixed (D15).
- Budgets checked before each turn: `max_turns`, `max_tool_calls`, `max_tokens` and `max_cost_usd`, then `on_exhausted`.
- Validation of the agent's final answer against `output_schema`.
- Gates on tool calls through policy, `require_approval` and remembered approvals.

**Done when**

- The disk-cleanup example runs end to end with the fake provider and fake servers.
- The model cannot set a fixed parameter, and cannot call a tool that is not on the list.
- An agent stops at each budget limit and follows `on_exhausted`.
- Killing the worker during a model turn resumes the agent without repeating a finished tool call.
- The conversation can be rebuilt from the agent's steps in order.
- Token counts and cost are recorded for every model turn.

### M8: HTTP API and login

Depends on M3, and grows as M4 to M7 land. This is a design gate: write `docs/design/api.md` and an OpenAPI file at `spec/api/openapi.yaml`.

**The design must keep to these constraints**

- The API is the web app's only way in (D19), and it must work when the web app runs on another host.
- One admin user for now (D20), with room for roles later.
- Recommended, for the owner to confirm in the design note: the engine checks the login itself, so that who approved stays trustworthy.

**Build**

- Login and sessions for the admin.
- Endpoints for definitions (validate, save, list, versions, layout), node manifests, runs (start, list, the tree of scopes and steps, cancel), events (history and a live stream), approvals (list, decide), credentials (write-only), workers and health.
- A TypeScript client for `web/`, generated from the OpenAPI file.

**Done when**

- Every endpoint rejects a call without a valid login, except health and webhooks.
- Contract tests check every response against the OpenAPI file.
- An approval decided through the API records the user who decided.
- The live stream delivers one run's events in order.
- No endpoint returns a credential's value.

### M9: Web app

Depends on the approved M8 design. The goal is the canvas and the views a person runs the engine from.

**Build**

- A [SvelteKit 3](https://svelte.dev/blog/sveltekit-3-is-here) app in `web/` using [Svelte Flow](https://svelteflow.dev/whats-new), able to run under Node or Bun.
- The canvas: load any valid definition, edit it, and save it back as JSON through the API. A definition with no layout gets an automatic one.
- Containers drawn as nodes that hold their steps.
- Parameter forms generated from each node manifest's `params` schema.
- The run view: the tree of scopes and steps, live status, step logs and the event history.
- The approvals inbox, showing exactly what will run.

**Done when**

- Loading each example and saving it unchanged creates no new version.
- Moving a node creates no new version.
- An invalid definition cannot be saved, and the engine's error is shown on the step it names.
- Approving from the inbox resumes the waiting run.
- The web app works when it runs on a different host from the engine.

### M10: Hardening and packaging

Depends on M7 and M9. The goal is a system that someone else could install and leave running.

**Build**

- Retention: pruning old runs, off unless configured. The engine never prunes the event log (D10).
- Upkeep: event-log partitions created at start-up and once a day.
- Graceful shutdown: a stopping worker finishes its steps or hands them back.
- Health checks and basic metrics.
- An install guide for the engine on a server with the web app elsewhere, and notes on backup and restore.
- A review of the finished system against D1 to D21.

**Done when**

- A 24-hour run, with a schedule every minute and workers killed at random, ends with no stuck run and no unsafe step run twice.
- A restore from backup has been tried and written down.
- A fresh machine set up from the install guide runs the disk-cleanup example.
- The review lists each fixed decision with the test that shows it.

## Open decisions

Eight decisions belong to the owner. None blocks M0 except the Postgres version, and each is needed by the milestone shown.

| Decision | Needed by | Recommended |
| --- | --- | --- |
| Which Postgres version to deploy | M0 | 16, the only version the SQL has run on, until the checks pass on a newer one |
| The project's name and Go module path | M0, as a placeholder until then | None; the owner's choice |
| The node interface | M2 | The agent's design note, kept to the constraints in M2 |
| How long a remembered approval lasts: the rest of that run, or until taken back | M6 | The rest of that run |
| Whether a remembered approval also covers a gated step repeated inside a `foreach` | M6 | No; agents' tools only, as D9 says |
| The engine's config format: policy, notifier, defaults | M6 | One file, proposed in the design note |
| The first model provider | M7 | None; the owner's choice, built behind the provider interface |
| The login design, and whether the engine checks the login | M8 | The engine checks it |

## Out of scope for the first build

These six things were set aside on purpose. Do not build them, and do not shape the code around guesses about them.

- Sub-workflows, and workflows used as agent tools.
- Agent memory that lasts between runs.
- More than one user, and roles.
- MCP tools for agents.
- Loading nodes at run time.
- Any datastore besides the one Postgres database.

## First task

The first agent does M0 and nothing else. Put this plan at `docs/BUILD_PLAN.md`, put the spec files under `spec/`, and give the agent this:

> Read `docs/BUILD_PLAN.md` and every file under `spec/`. Do milestone M0 only. Ask before you choose the Postgres version or change any file under `spec/`. When every "Done when" item for M0 passes, stop and report: what you built, each check and its result, anything you could not do, and your open questions.
