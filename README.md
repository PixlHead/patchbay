# patchbay

A self-hosted workflow engine in Go and Postgres. The plan is in [docs/BUILD_PLAN.md](docs/BUILD_PLAN.md) and the contract is in [spec/](spec/).

## Development

You need Go 1.27 or newer and Docker with Compose. `go.work` pins the exact Go version, which the `go` command downloads by itself.

| Command | What it does |
| --- | --- |
| `make db-up` | Starts Postgres 16 and waits until it is ready |
| `make migrate` | Starts Postgres and brings the development database up to date |
| `make test` | Starts Postgres and runs every test |
| `make generate` | Writes the Go code in `core/internal/db` from `spec/db/queries.sql` |
| `make vet` | Runs `go vet` on every module, for both builds |
| `make db-down` | Stops Postgres and keeps its data |
| `make db-reset` | Stops Postgres and deletes its data |

### Nodes

```bash
go run ./cmd/engine nodes
```

It lists the nodes in the binary, and what each is able to do. **There are none yet:** `ssh.exec` and `discord.send_message` come later in M2. Until then the engine refuses every workflow that uses them, and that includes both examples.

`-tags testkit` adds four nodes for the engine's own tests: `testkit.echo`, `fail`, `sleep` and `crash`. `make test` uses it. Never deploy that build, because `crash` ends the worker.

A new node starts from the package `sdk`, and `sdk/sdktest` runs it in a test. [The design note](docs/design/node-interface.md) explains both, with an example.

### Checking a workflow

```bash
go run ./cmd/engine validate spec/examples/disk-cleanup.workflow.json
```

It prints one line for each mistake: the step, the rule it breaks, the field and what is wrong. A workflow can only use nodes that are in the binary.

### Saving a workflow

```bash
PATCHBAY_DB_HOST=127.0.0.1 PATCHBAY_DB_PORT=54316 PATCHBAY_DB_NAME=patchbay_dev PATCHBAY_DB_ENGINE_PASSWORD=dev-engine go run ./cmd/engine apply spec/examples/disk-cleanup.workflow.json
```

It checks the file as `validate` does and then stores it. Run `make migrate` first. A definition that differs from all the saved ones makes a new version. One that was saved before makes that version current again. The `ui` blocks are stored apart and never make a version.

### Settings

The Makefile gives each of these a default for development. `engine migrate` and `engine apply` themselves have no defaults. `apply` signs in as `wf_engine` and needs only the host, the port, the name and that role's password.

| Variable | Default | What it is |
| --- | --- | --- |
| `PATCHBAY_DB_HOST` | `127.0.0.1` | Where Postgres is |
| `PATCHBAY_DB_PORT` | `54316` | Its port. Each port is a separate server with its own data |
| `PATCHBAY_DB_NAME` | `patchbay_dev` | The database that `make migrate` works on |
| `PATCHBAY_TEST_DB_NAME` | `patchbay_test` | The start of every test database's name. It must contain `test` |
| `PATCHBAY_DB_ADMIN_USER`, `PATCHBAY_DB_ADMIN_PASSWORD` | `postgres` | The superuser that applies `000_roles.sql`. Leave the user unset if you ran that file by hand |
| `PATCHBAY_DB_OWNER_PASSWORD` | | The password of `wf_owner` |
| `PATCHBAY_DB_ENGINE_PASSWORD` | | The password of `wf_engine`, used when the role is created and by `engine apply` |

### Several sessions side by side

Every test makes its own database, with a random ending on its name, and drops it afterwards, so sessions can share one server. To give a session a server of its own, pick another port:

```bash
PATCHBAY_DB_PORT=54317 PATCHBAY_TEST_DB_NAME=session2_test make test
```

A test gets a migrated database from `testdb.New(t)` in `core/testdb`.
