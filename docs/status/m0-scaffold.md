# M0 scaffold

As of 23 December 2026, on branch `m0-scaffold`. This covers the scaffold part of M0 only, so M0 is not finished.

## What was built

- **Workspace.** `go.work` and seven modules under `github.com/PixlHead/patchbay`: `spec`, `sdk`, `core`, `nodes/ssh`, `nodes/discord`, `nodes/testkit`, `cmd/engine`. `sdk` and the node modules hold only a package comment until M2. `spec` embeds the schemas, the examples and the SQL.
- **Development Postgres.** `make db-up` starts Postgres 16.16 in Docker and waits until it is ready. It listens on this machine only.
- **Migration command.** `engine migrate`, or `make migrate` in development.
  - It applies `000_roles.sql` once as a superuser, then the numbered files as `wf_owner` (D11).
  - It records each file and its checksum in the table `schema_migrations`. A numbered file and its record share one transaction, so a failed file leaves nothing behind.
  - It refuses to go on when an applied file has changed, a file is missing from the build, or a new file is numbered below one that has run.
  - Runs at the same time take turns.
- **Test databases.** `testdb.New(t)` in `core/testdb` gives a test its own migrated database and drops it afterwards.
- **CI.** `.github/workflows/ci.yml` runs `make vet` and `make test` on pull requests and on pushes to `master`.

The README lists the commands and the environment variables. The ones for running side by side are `PATCHBAY_DB_PORT` and `PATCHBAY_TEST_DB_NAME`.

## Checks

All on macOS (arm64) with Go 1.27.5 and Postgres 16.16.

| Check | Result |
| --- | --- |
| `make vet` | Pass |
| `make test` on a new, empty server | Pass |
| `make test` from a clean clone, on another new server | Pass |
| Two sessions at once, each on its own port | Pass |
| Two sessions at once on one server with different test names, race detector on, 5 rounds each | Pass |
| `make migrate` twice | First applies `000_roles.sql` and `001_init.sql`; second says up to date |
| No test database left on the server afterwards | Pass |
| No development password in the server's log | Pass |
| Each module vets and is tidy on its own, without the workspace | Pass |
| `go vet` for Linux | Pass |
| Tests with no server running | Fail with a message, as they should; they do not skip |
| No existing file under `spec/` changed | Pass |
| The CI workflow on GitHub | **Not run.** The branch has not been pushed. Only the file's syntax and its two `make` commands were checked |

## Not done

- The rest of M0: Go code from `queries.sql`, the port of `db_test.py`, the port of `validate_spec.py`, and the schema checks in CI.
- One M0 "Done when" item is partly covered: `TestEngineRoleIsNotTheOwner` shows that `wf_engine` cannot update `events`. Delete and truncate come with the port of `db_test.py`.
- `docs/STATUS.md` was not created. `AGENTS.md` asks for it, but the task named this file instead.

## New dependencies

| Module | Why | Licence |
| --- | --- | --- |
| `github.com/jackc/pgx/v5` 5.13.0 | The Postgres driver, and the one the plan names for sqlc | MIT |
| `github.com/jackc/pgpassfile`, `github.com/jackc/pgservicefile` | Needed by pgx | MIT |
| `golang.org/x/text` | Needed by pgx | BSD-3-Clause |

CI uses `actions/checkout` 7.0.1 and `actions/setup-go` 7.1.0, pinned by commit.

## Good to know

- `000_roles.sql` creates roles, which belong to the whole server, so it cannot run unchanged for a second database there. The command runs the file's own statements and skips a role or database that already exists. It does not check or change an existing role's password or rights.
- It refuses a database that exists and does not belong to `wf_owner`.
- If an approved change to `001_init.sql` lands before release, existing development databases will be refused. `make db-reset` clears them.
- `spec/checks/db_test.py` drops and recreates the roles, which would break other sessions on the same server. The Go port should use `testdb.New(t)` instead.

## Open questions

1. **New files under `spec/`.** The plan makes `spec` a small Go module, so `spec/go.mod` and `spec/spec.go` were added there. Is that fine under the rule that `spec/` needs your approval?
2. **`schema_migrations`.** The plan says SQL lives in `spec/db/` and nowhere else, but this table has to exist before the first numbered file runs, so its definition is in `core/migrate/migrate.go`. Is that acceptable?
3. **Development passwords.** The Makefile and `core/testdb` hold fixed passwords such as `dev-owner` for the local server. They protect nothing, and `engine migrate` has no defaults. Is that acceptable under the rule against secrets in fixtures?
4. **Status files.** Should each session write its own file in `docs/status/`, as here, or should `docs/STATUS.md` exist too? `AGENTS.md` still names only the latter.
