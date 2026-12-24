# M1 validation

As of 23 December 2026, on branch `m1-validation`. This covers reading and checking definitions. Saving them is not built, so M1 is not finished.

## What was built

- **Manifest types** in `sdk/manifest`, and **definition types** in `core/definition`. `definition.Load` fills in the schema's defaults, except `catch_up`, whose default is the engine's own setting (D16).
- **`core/catalog`** reads the manifests. It checks each against the schema, and also that names are unique, that credential types are declared, and that a node's own schemas are sound.
- **Stage one, the JSON Schema.** Each mistake gives one line that names the step. The validator's knock-on errors are left out. A key that appears twice in the JSON is refused, because other readers may take the other value.
- **Stage two, the seven rules** in the plan. Two more checks come from the schema's own descriptions: tool names are unique within an agent, and only `admin` may approve.
- **`engine validate [--manifests <dir>] <file>`**. Without `--manifests` it uses the two example manifests in `spec/`, until M2 brings registered nodes.

## M1's "Done when" list

| Item | State |
| --- | --- |
| Both examples save; saving twice creates one version; changing only `ui` creates none | Not built |
| Each of the seven rules has a test with a definition that breaks it | Pass: `TestRuleUniqueIDs`, `TestRuleNeeds`, `TestRuleNode`, `TestRuleCredentials`, `TestRuleFromAgent`, `TestRuleRetry`, `TestRuleExpression` |
| Every expression in the examples compiles | Pass: `TestExamplesLoad` |
| Each error message names the step path and the rule | Pass: the tests compare whole messages, and `FuzzLoad` checks that neither is ever empty. A mistake outside any step names `workflow` or the trigger |

## Checks

| Check | Result |
| --- | --- |
| `make test`, the whole suite on Postgres 16.16 | Pass |
| `go vet` on every module, together and each on its own | Pass |
| The spec's 55 broken workflows, each message read | All refused for the right reason |
| 22 parts of the validation removed one at a time, in a scratch copy | All caught, after one missing test was added |
| Fuzzing, 4.4 million inputs | No crash |
| `make generate-check` | Not run; no SQL changed. CI runs it |
| CI on GitHub | **Not run.** The branch has not been pushed |

Nothing under `spec/` was changed.

## How two things were read

- **"Earlier" steps** in rule 7 are those that `needs` guarantees have finished, not those higher up in the list. A step that runs in parallel cannot be read, because it may not have finished.
- **`steps` must be followed by a name**, as in `steps.triage`. `steps[input.x]`, `len(steps)` and `$env` are refused, because nothing could check which step they read.

## Gaps the plan does not cover

These pass validation today. Each was tried.

| Definition | What would happen |
| --- | --- |
| A cron line such as `99 99 * * *`, or a time zone that does not exist | No next slot can be computed. Saving will need one, so it will come up there |
| `until: "tomorrow"` on a wait step | The step fails when it runs |
| An `input` or `output_schema` that is not a sound JSON Schema | The run cannot be checked against it |
| `${...}` in a trigger's `input` | It stays as text, because the schema calls these values static |

## New dependency

`github.com/expr-lang/expr` 1.18.2 (MIT), the expression language in D4. `golang.org/x/text`, which was already in use through pgx, is now used directly for the validator's messages.

## Open questions

1. Should the gaps in the table be refused when a definition is checked? Recommended: yes for all but the last.
2. Expr has a `now()` function, which reads the clock of the machine the engine runs on. `queries.sql` says never to compare against a clock other than the database's. Should `now()` be refused, or be answered from the database clock? Recommended: the database clock, in M3.
3. Saving needs statements that `queries.sql` does not have: storing a layout, storing a webhook trigger, removing old triggers, and finding a version by its hash. It also needs names for its events, a rule for saving an older definition again, and the next slot of a schedule.
4. The four questions in [m0-scaffold.md](m0-scaffold.md) are still open.

## Good to know

Go commands can run in a sandbox that has no network, with `GOPROXY=off` and `GOCACHE` set to `.gocache/`, which git ignores. The database tests cannot, because the sandbox blocks the connection to Postgres.
