# M0 schema checks, and M0 as a whole

As of 23 December 2026, on branch `m0-schema-checks`. This is the last part of M0.

## What was built

All 106 checks in `spec/checks/validate_spec.py` are now Go subtests with the same names, in `core/internal/speccheck`. They run with `make test`, and so in CI.

- `schema_test.go` checks the two schemas, the examples and their variants.
- `manifest_test.go` checks the examples against the node manifests. It is test code only. The engine's own second-stage validation is part of M1.

## M0's "Done when" list

| Item | Shown by |
| --- | --- |
| From a clean checkout, one command starts Postgres, applies the migrations and runs every test | `make test`, run in a new clone against a new, empty server: pass, in about 10 seconds |
| The Go tests cover the same 202 database checks and pass on the Postgres version the owner picks | The tests in `core/internal/db`, on Postgres 16.16: 202 pass |
| Both example workflows validate, and all 64 broken variants are rejected | `TestExamplesAreValid`, `TestBrokenWorkflowsAreRejected` (55), `TestBrokenManifestsAreRejected` (9) |
| A test connects as `wf_engine` and fails to update, delete or truncate `events` | `TestAppendOnly` |

M0 is done once this branch is merged and its CI run passes.

## Checks

| Check | Result |
| --- | --- |
| The original `validate_spec.py`, in a throwaway Python container | 106 pass |
| The Go port | 106 pass, with the same names |
| The reason each of the 64 variants is rejected, read one by one | Each is rejected for what is wrong with it |
| Twelve deliberate breaks to the schemas and examples, in a scratch copy | All caught |
| `make generate-check`, `make vet`, `make test` | Pass |
| CI on GitHub | **Not run.** The branch has not been pushed |

Nothing under `spec/` was changed.

## New dependency

`github.com/santhosh-tekuri/jsonschema/v6` 6.0.3 (Apache-2.0), a validator for draft 2020-12 and the one the plan suggests. Only tests use it so far. M1 needs it for the engine's first validation stage.

## For M1

One mistake in a step can produce many messages. When a step breaks a rule of its type, the validator also reports the step's correct fields as "false schema", because the schema ends in `unevaluatedProperties: false`. M1 wants messages that name the step and the rule, so it will have to filter these out.

## Open questions

The four in [m0-scaffold.md](m0-scaffold.md) are still open: new files under `spec/`, where `schema_migrations` is defined, the development passwords, and which status files to keep. None blocks M1.
