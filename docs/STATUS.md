# Status

As of 23 December 2026. Each session writes its own report in `docs/status/` and adds a line here.

**Where things stand:** M0 is merged. M1 is complete on branch `m1-saving`, which is not merged yet. M2 waits at its design gate.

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

**Next:** review and merge `m1-saving`. Then M2 can be built, once the owner approves [its design note](design/node-interface.md) and patch.
