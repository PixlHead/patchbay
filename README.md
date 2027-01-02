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

It lists the nodes in the binary, and what each is able to do:

| Node | What it does |
| --- | --- |
| `ssh.exec` | Runs a command on another machine |
| `discord.send_message` | Posts a message to a Discord channel |

`-tags testkit` adds four nodes for the engine's own tests: `testkit.echo`, `fail`, `sleep` and `crash`. `make test` uses it. Never deploy that build, because `crash` ends the worker.

A new node starts from the package `sdk`, and `sdk/sdktest` runs it in a test. [The design note](docs/design/node-interface.md) explains both, and `nodes/discord` is a short example. The engine only has the modules that `cmd/engine/nodes.go` lists.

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

### Running a workflow

| Command | What it does |
| --- | --- |
| `engine run <workflow> --input <json>` | Starts a run of the current version and prints its id. Without `--input` the input is `{}` |
| `engine cancel <run id>` | Cancels the run, also one that waits for its turn. A step that is running stops at its worker's next heartbeat, within 5 seconds |
| `engine serve` | Runs everything until it is stopped: it carries out the steps of all runs, finds those whose worker died or whose time is up, starts the runs of schedules and those that wait for their turn, fails the steps that [nobody has approved](#approvals) in time, sends the engine's own pings, and receives [webhooks](#webhooks) if it has an address for them. `--slots <n>` says how many steps at once, 10 unless given. `--lanes <list>` limits it to `default` or `timed` |
| `engine worker --lanes default,timed` | Only carries out steps. Use it to add workers beside `engine serve` |

They need the settings that `apply` needs, and `serve` and `worker` also need `PATCHBAY_CREDENTIAL_KEY_FILE`. Everything else that `serve` can be told is in [the config file](#the-config-file). Start as many of both as you like, on any machine that reaches the database, but **all from the same build**. **At least one `engine serve` must run:** workers alone do not notice that another one died, and without it no schedule starts a run, no `wait` ends, no request for approval runs out of time and no `loop` goes on after its `delay`.

On the first Ctrl-C or SIGTERM, `serve` and `worker` take no more steps and wait up to 30 seconds for those that are running. A second one ends them at once. `docker stop` waits only 10 seconds unless told otherwise, so raise its limit above 30.

A step whose worker died is found after about 30 seconds. It runs again if its node is marked as safe to repeat, at most 3 times unless [`defaults.restarts`](#the-config-file) says otherwise. Otherwise it fails with `worker_lost`.

The engine sends a ping to Discord when a step lost its worker, when a run failed, and when a step needs [a person's approval](#approvals). Store the webhook as a credential and name it in [the config file](#the-config-file):

```bash
engine credentials add ops_pings --type discord.webhook < webhook.json   # {"url": "https://discord.com/api/webhooks/..."}
echo '{"config_version": "v1alpha1", "notifier": {"credential": "ops_pings"}}' > config.json
PATCHBAY_CONFIG_FILE=config.json engine serve
```

Without a `notifier` the pings wait in the database, and all go out once there is one.

A workflow with a step of the type `agent` can be saved but not started.

The `concurrency` of a workflow limits how many runs of it there are at once. `on_limit` says what happens to a new run when the limit is reached:

| `on_limit` | The new run | `engine run` |
| --- | --- | --- |
| `queue`, unless given | Waits, and starts when another one ends: by priority, then by age | Prints the id, and says on standard error that the run waits |
| `skip` | Is stored as `skipped` | Fails and names the limit |
| `fail` | Is stored as `failed` with the code `concurrency_limit`, and sends a ping. `on_failure` does not run | Fails and names the limit |

The limit of the current version counts, for the runs of all versions. A new run never overtakes one that waits.

### Schedules

```json
"triggers": [{"id": "nightly", "type": "schedule", "cron": "0 2 * * *", "timezone": "Europe/Berlin", "input": {"host": "app-1.internal"}, "catch_up": 1}]
```

Once the workflow is saved, `engine serve` starts a run for each slot. Any number of them can run: each slot has one run. Its steps are in the lane `timed`. Expressions read the slot as `trigger.scheduled_for`, and `trigger.type` is `schedule`.

`catch_up` says what happens to slots that came while no `engine serve` was running:

| `catch_up` | What is run |
| --- | --- |
| A number | That many of the newest slots, the oldest of them first |
| `none` | None. A slot counts as missed when it is more than a minute late |
| `unlimited` | All of them. A year of minutes gives 525,600 runs |
| Not given | What `defaults.catch_up` in [the config file](#the-config-file) says: also a number, `none` or `unlimited`. Without it, 10 |

The other slots are named in the event log, as `trigger.slots_skipped`.

- **When the clocks change,** a nightly job runs once every night, and an hourly one every real hour. [The table](docs/design/m1-saving.md#when-the-clocks-change) has the details.
- **The `input` must fit** the workflow's schema together with the defaults, or the definition is refused.
- **With a `concurrency` of 1 and `on_limit: skip`,** the oldest slot that is caught up runs and the others are skipped. `catch_up: 1` runs the newest one instead.
- **A workflow that cannot run yet,** because it uses `agent`, gives a failed run and a ping for each slot. Set `enabled` to `false` on its trigger until then. This is also true of the disk-cleanup example.

### Webhooks

```json
"triggers": [{"id": "alert", "type": "webhook", "path": "/disk-alert", "auth": {"type": "bearer", "credential": "alert_secret"}, "dedupe_header": "X-Delivery-Id"}]
```

`engine serve` receives them if `webhooks.listen` in [the config file](#the-config-file) has an address. Every path begins with `/webhooks`:

```bash
(umask 077 && jq -n --arg secret "$(openssl rand -hex 32)" '{$secret}' > secret.json) && < secret.json engine credentials add alert_secret --type engine.webhook_secret
```

```bash
echo '{"config_version": "v1alpha1", "webhooks": {"listen": "127.0.0.1:8080"}}' > config.json
PATCHBAY_CONFIG_FILE=config.json engine serve
```

```bash
curl http://127.0.0.1:8080/webhooks/disk-alert -H "Authorization: Bearer $(jq -r .secret secret.json)" -H "X-Delivery-Id: 1" -d '{"host": "app-1.internal"}'
```

**It speaks HTTP only.** Put a proxy with TLS in front before anyone else can reach it. There is no limit on calls per minute either: that is for the proxy, or for the workflow's `concurrency`.

| `auth` | Who may call |
| --- | --- |
| `bearer` | Whoever sends the secret in `Authorization`, after the word `Bearer`. If `header` names another header, the secret stands there alone |
| `hmac_sha256` | Whoever signs the body with the secret: the HMAC-SHA256 in hex in `X-Hub-Signature-256`, or in the header that `header` names. GitHub does it this way. Not for `GET`, which has no body |
| `none` | Anyone who reaches the address |

- **The input** is the body, a JSON object of up to 1 MiB. For a `GET` it is the query, with every value as a text. The trigger's own `input` wins over both.
- **`dedupe_header`** names the header with the sender's delivery id. An id that comes again starts no second run. A call without one is refused.
- **`respond: wait`** answers with the run's output. After 30 seconds it answers as usual, and the run goes on.

| Answer | When |
| --- | --- |
| 202 with `run` and `status` | The run is stored. It can also be `queued`, `skipped` or `failed` because of the limit on runs at once |
| 200 with `run` and `status` | This delivery id has a run already |
| 200 with the output, 500 with `run`, `status` and `error` | `wait`: the run has succeeded, or it has failed or was cancelled |
| 400, 401, 413 | The input or the delivery id is wrong, the token or the signature is, or the body is too large |
| 404 | There is no such webhook, or it is switched off |
| 503 | More than 50 calls at once, or a fault on our side, such as a missing credential. `engine serve` prints which |

Refused calls are in the event log as `webhook.rejected`, with the reason and a count: at most one event a minute from each `engine serve` for each trigger and reason. Nothing from the call itself is kept.

### The input of a run

The input of a run is checked before the run is stored. A number in it can have 400 characters and must fit in 64 bits. The check may do a limited amount of work, which is enough for 1 MiB of ordinary data. An input that needs more is refused with `checking it takes too much work`.

### Containers and expressions

`switch`, `foreach`, `loop` and `wait` can be inside each other at any depth. [The design note](docs/design/m4-containers.md#the-four-types) says how each one works. What is easy to miss:

- `index` and `loop.iteration` start at 0, as do the numbers in paths such as `check_hosts[2]/df`.
- A `foreach` takes one item at a time unless `concurrency` says otherwise. It fails with `too_many_items` if the list is longer than `max_items`, which is 1,000 unless given.
- The outputs of all items of a `foreach` may have 4 MiB together. Over that it fails with `bad_output`.
- A `loop` whose `until` is still false after `max_iterations` fails with `exhausted` and keeps its output. With `on_exhausted: continue` the run goes on all the same.
- A container has no time limit unless it has a `timeout`. When it is reached, steps that are running inside finish first.

The expressions of one step may do a limited amount of work together. A step that needs more fails with `bad_expression`. [The design note](docs/design/m3-running.md#a-limit-on-expressions) shows how much that is.

### Credentials

A workflow names a credential, and its value is stored encrypted. The key is in a file outside the database. Each line of it is a key id, a space and 32 random bytes in base64. Make one like this:

```bash
(umask 077 && echo "k1 $(openssl rand -base64 32)" > credentials.key)
```

The engine refuses the file if other users of the machine can open it. Keep it out of the repository and back it up apart from the database: **without it, the credentials are lost.**

| Command | What it does |
| --- | --- |
| `engine credentials add <name> --type ssh.key` | Stores a new credential |
| `engine credentials rotate <name>` | Replaces its value |
| `engine credentials rotate --key` | Encrypts every credential again with the first key in the file |
| `engine credentials delete <name>` | Deletes it |

They need the settings that `apply` needs, and all but `delete` need `PATCHBAY_CREDENTIAL_KEY_FILE`. `add` and `rotate <name>` read the value from standard input as JSON, so that it is not in the shell history:

```bash
jq -n --rawfile private_key ~/.ssh/ops --rawfile known_hosts hosts '{$private_key, $known_hosts}' | engine credentials add ops_ssh --type ssh.key
```

The credential types come with the nodes: `ssh.key` and `discord.webhook`. The engine has one of its own, `engine.webhook_secret`, for [webhooks](#webhooks). Its field `secret` needs at least 16 characters, without a space or a new line at either end. A value with a field that its type does not list, or with anything but strings, is refused.

To change the key, put a new line above the old one, restart every `serve` and `worker`, run `rotate --key`, and then delete the old line. They read the file only when they start, and fail the steps whose credentials need a key they do not have.

### The config file

`PATCHBAY_CONFIG_FILE` names a JSON file with the settings of an installation. [This example](spec/examples/engine-config.json) has every key, and [the schema](spec/schema/engine-config.schema.json) describes them.

| Key | What it is | If it is left out |
| --- | --- | --- |
| `config_version` | `v1alpha1` | The file is refused |
| `policy` | [What needs a person's approval](#the-policy) | The policy in the database stays as it is, whatever it says |
| `notifier.credential` | The name of the credential of the type `discord.webhook` that the engine's own pings go to | Without `notifier`, no pings are sent. They wait |
| `notifier.web_url` | Where the web interface is, for links in pings about approvals. Nothing uses it yet: the pings name the command instead | |
| `defaults.catch_up` | How many missed slots are run for a schedule without `catch_up`: a number, `none` or `unlimited` | 10 |
| `defaults.restarts` | How often a step goes back to the queue because its worker died, from 0 to 20. With 0 it always fails | 3 |
| `webhooks.listen` | Where [webhooks](#webhooks) are received, such as `127.0.0.1:8080` | Nowhere |

- **No secret belongs in it.** It names a credential, and the passwords and the key file stay in the environment.
- **`engine serve` reads it when it starts,** and refuses a file with a mistake: it lists each key that is wrong or that it does not know. `engine worker` does not need the file.
- **Give every `engine serve` the same `defaults` and `policy`.** The engine can check that for the policy only.
- **It replaces `PATCHBAY_CATCH_UP`, `PATCHBAY_LISTEN` and `PATCHBAY_PING_CREDENTIAL`.** `engine serve` refuses to start while one of them is set, and says which key takes its place.

### Approvals

A step can wait until a person has approved it. Three things make one wait:

| What | Who wants it |
| --- | --- |
| [The policy](#the-policy) has the rule `always` for a capability of the step's node | Whoever runs the engine. No workflow can remove it: `"require_approval": false` changes nothing |
| `"require_approval": true` on a node step | The author of the workflow |
| A step of the type `approval`, with a `message` of up to 16 KiB and `details` | The author too. It runs nothing |

| Command | What it does |
| --- | --- |
| `engine approvals list` | Lists what waits for an answer, the most urgent first |
| `engine approvals show <id>` | Shows one request with the whole input of the step. That input is fixed: what you see is what runs |
| `engine approvals approve <id> --comment <text>` | Lets the step run. An approval step succeeds, with `decision`, `by`, `at` and `comment` as its output. The comment can be left out |
| `engine approvals deny <id> --comment <text>` | Fails the step with `denied`. The comment is then in its error, and so also in the ping about a run that failed |

- **No answer in time counts as a no.** The step fails with `timed_out`. An approval step can set its own `timeout`. Otherwise `approval_timeout` in the policy counts, which is 24 hours unless given.
- **A step that was not approved is not tried again.** `on_error` and `on_failure` apply as usual. Once a step is approved, another attempt does not ask again.
- **The `timeout` of a step that waits** begins when it runs. That of a container around it counts the wait as well, and so does the limit on runs at once.
- **In a `foreach`,** each item asks for itself.
- **The first answer counts.** Every later one is refused, and told how the request ended.
- **Characters that could make a text look like another one** are shown as escapes, such as `\u202e`, which changes the direction of writing.
- **Each answer is stored as one of the user `admin`,** which the engine makes the first time. It cannot know who types the command: anyone with the password of `wf_engine` can answer.

### The policy

```json
"policy": {"require_approval": {"external.delete": "always", "remote.exec": "agents"}, "approval_timeout": "24h"}
```

It has a rule for each capability that needs approval. `engine nodes` shows which node has which.

A node step whose node has such a capability [waits for a person](#approvals) before it runs, wherever it stands.

| Rule | What has to ask |
| --- | --- |
| `always` | Steps, and the tools of agents |
| `agents` | Only the tools of agents. This version cannot run agents yet |
| None | Nothing. `{}` has no rules |

`approval_timeout` is how long a request waits for an answer, 24 hours unless given.

| Command | What it does |
| --- | --- |
| `engine policy` | Shows the policy in force, which is the newest one in the database |
| `engine policy apply` | Puts the one in the config file in force, as a new version. If it means the same as the one in force, nothing happens |

A run keeps the policy that it started with. `engine serve` refuses to start if the file has another policy than the database, so after a change, run `engine policy apply` first. An empty `policy` counts as one without rules. No `policy` at all is not compared.

### Settings

The Makefile gives each of these but the last two a default for development. The engine itself has no defaults. `apply`, `run`, `cancel`, `serve`, `worker`, `policy`, `approvals` and `credentials` sign in as `wf_engine` and need only the host, the port, the name and that role's password.

| Variable | Default | What it is |
| --- | --- | --- |
| `PATCHBAY_DB_HOST` | `127.0.0.1` | Where Postgres is |
| `PATCHBAY_DB_PORT` | `54316` | Its port. Each port is a separate server with its own data |
| `PATCHBAY_DB_NAME` | `patchbay_dev` | The database that `make migrate` works on |
| `PATCHBAY_TEST_DB_NAME` | `patchbay_test` | The start of every test database's name. It must contain `test` |
| `PATCHBAY_DB_ADMIN_USER`, `PATCHBAY_DB_ADMIN_PASSWORD` | `postgres` | The superuser that applies `000_roles.sql`. Leave the user unset if you ran that file by hand |
| `PATCHBAY_DB_OWNER_PASSWORD` | | The password of `wf_owner` |
| `PATCHBAY_DB_ENGINE_PASSWORD` | | The password of `wf_engine`, used when the role is created and by every command that signs in as that role |
| `PATCHBAY_CREDENTIAL_KEY_FILE` | | The file with the keys that encrypt the credentials |
| `PATCHBAY_CONFIG_FILE` | | [The config file](#the-config-file), which `serve` and `policy apply` read. Without it, `serve` starts with the defaults |

### Several sessions side by side

Every test makes its own database, with a random ending on its name, and drops it afterwards, so sessions can share one server. To give a session a server of its own, pick another port:

```bash
PATCHBAY_DB_PORT=54317 PATCHBAY_TEST_DB_NAME=session2_test make test
```

A test gets a migrated database from `testdb.New(t)` in `core/testdb`.
