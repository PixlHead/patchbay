# The node interface

Design note for M2, as of 24 December 2026. The owner has approved it, with the changes under `spec/`. The build is split over several sessions; [the status page](../STATUS.md) says what is done.

A node is a Go function. It receives one typed value holding its parameters, its credentials, an idempotency key and a log, and it returns a typed output or an error. Its manifest sits next to it in the same module. The engine checks at start-up that the two agree, and does everything else: defaults, validation, decryption, time limits, retries, and keeping secrets out of the database.

## The owner's decisions

The owner approved this note, and with it the choices in [Chosen and rejected](#chosen-and-rejected). Three things also needed a change under `spec/`. The exact changes are in [m2-node-interface.patch](m2-node-interface.patch), which the owner approved as written and which is now applied.

| # | Question | Proposed | Answer |
| --- | --- | --- | --- |
| 1 | `queries.sql` has no statement for credentials or step logs. May M2 add some? | Six statements, listed under [The store](#the-store) and [The log](#the-log) | Yes |
| 2 | `ssh.exec` has no way to know a server's host key, so it could not tell the real server from an impostor. Where should the key come from? | A required field `known_hosts` in the credential type `ssh.key`. Workflows do not change, because they only name the credential | Yes |
| 3 | A command can print more than the engine should store. What should `ssh.exec` do then? | Keep the first 256 KiB of each stream and say so in a new output field, `truncated`. Without the field, a workflow could not tell that the output is incomplete | Yes |

Questions 2 and 3 change `spec/examples/ssh.manifest.json`. `truncated` is in every result, so it is a required output field.

The patch was applied together with the generated code from `make generate`, the calls to the new statements in `TestEveryStatement`, and their checks on a real Postgres in `core/internal/db/credentials_test.go`.

## The Go interface

This is all a node author sees of the package `sdk`:

```go
// Module is what a node package hands to the engine.
type Module struct {
	Manifest []byte          // the embedded manifest.json
	Nodes    map[string]Node // by the name each one has in the manifest
}

// New makes a node from a function. P, C and O are the types of its parameters,
// its credentials and its output. One node serves many steps at once, so the
// function must be safe to call concurrently.
func New[P, C, O any](run func(context.Context, Call[P, C]) (O, error)) Node

// Call is what a node receives for one attempt at one step.
type Call[P, C any] struct {
	Params      P      // resolved, defaults filled in, checked against the manifest
	Credentials C      // one field per slot; None for a node without credentials
	Key         string // the idempotency key, the same on every attempt
	Log         *Log   // feeds step_logs
}

type None struct{}
```

- **The context** carries the deadline and the cancellation. A node passes it to everything that can block, and returns soon after it is done.
- **`Key`** is `<run id>/<step path>`, for example `0198c5f2-…/check_hosts[2]/df`. Every node receives it. A node marked `keyed` must send it to the outside system. If that system limits the length, the node sends a hash of it.
- **There is no database handle**, and nothing in `sdk` leads to one. This is not a sandbox: nodes are compiled in and run inside the engine's process, so a node is trusted code and gets reviewed like the rest.

The engine's side of `Node` is not for authors:

```go
// Request is a call before its types are known.
type Request struct {
	Params      []byte            // JSON
	Credentials map[string][]byte // slot -> JSON
	Key         string
	Log         *Log
}

func (Node) Run(context.Context, Request) (output []byte, err error)
func (Node) Check(manifest.Node, map[string]manifest.CredentialType) error
```

`sdk` uses only the standard library, because every node module takes on whatever it depends on.

### The log

```go
type Log struct {
	Stdout, Stderr io.Writer // output of a program the node runs
	Notes          io.Writer // the node's own remarks
}

func (l *Log) Printf(format string, args ...any) // writes one line to Notes
```

The three writers feed the streams `stdout`, `stderr` and `engine` of `step_logs`. The table allows no others, so a node's remarks share `engine` with the engine's own.

A write never fails and never waits for the database. Lines are stored in batches, and the rest is stored before the step's result is reported. This needs one new statement, `InsertStepLogs`, which stores a whole batch at once. The time on a line is when its batch was stored, by the database clock.

## Registration and the manifest

Each module has a `manifest.json` in its own folder, embeds it, and exports one function, `Module()`. `cmd/engine` holds the only list of modules:

```go
nodes, err := catalog.New(ssh.Module(), discord.Module())
```

`catalog.New` replaces reading manifests from files, so `engine validate` loses its `--manifests` option. It runs at the start of every command that uses nodes. If anything below is wrong, the command stops before it connects to the database, and lists every fault with its module and node.

1. The manifest passes the schema and the checks `core/catalog` already makes: unique names, declared credential types, sound inner schemas.
2. The manifest and `Nodes` name the same nodes.
3. The JSON names in the types P, C and O are the ones in the manifest's `params`, `credentials` and `output`. A node that takes any parameters uses a map, which skips this check.
4. Every field of a credential type is a string in the manifest and an `sdk.Secret` in Go.
5. No module is named `engine`. That name is kept for secrets that belong to no node, such as the one behind a webhook trigger in M5.

A fault reads like this:

```
module ssh: exec: the manifest has the parameter "port", but the Go type does not
```

**Two copies of each manifest.** Go cannot embed a file from outside the module, and a node module may import only `sdk`. So `nodes/ssh/manifest.json` is a copy of `spec/examples/ssh.manifest.json`, and a test in `cmd/engine` fails when they differ.

**`testkit` stays out of the normal binary**, because its `crash` node kills the worker. It is included with the build tag `testkit`, which the tests use.

**What the manifest decides.** When a step is created, the engine copies from the manifest:

| On the step | Taken from |
| --- | --- |
| `rerun_safe` | `idempotency`: true for `safe` and `keyed`, false for `unsafe` |
| `max_attempts` | The retry policy, or 1 when `unsafe` (D14) |
| `timeout` | The step, then the workflow's default for node steps, then `default_timeout`, then 10 minutes, so that there is always a deadline |
| `node_version` | The module's `version` |

## How parameters reach a node

1. **When the step is queued or held for approval**, the engine resolves the expressions in `with`, fills in the defaults from the manifest, and checks the result against `params`.
2. It stores this as the step's input, which the database then freezes:

   ```json
   {
     "with": { "host": "app-1.internal", "port": 22, "user": "ops", "command": "df -P /" },
     "credentials": { "key": "ops_ssh" }
   }
   ```

3. **When a worker claims the step**, it hands `with` to the node, decoded into P.

Defaults are filled in before the freeze so that an approver sees `port: 22`, and not a gap that the node fills later (D7). For the same reason a node never has a default that its manifest does not show. Only the defaults of top-level parameters are filled in.

The input includes the credential's name, so the approver also sees which credential will be used, and that is frozen too.

A parameter that was left out and has no default arrives as Go's zero value. A node that must tell the two apart uses a pointer.

## How credentials reach a node

Just before each attempt, the worker reads the credential bound to each slot by name, checks that its type is the one the slot asks for, decrypts it and decodes it into C. It is not cached, so a rotated credential is used from the next attempt on. If it is missing, has the wrong type or cannot be decrypted, the step fails and the node never starts.

### Keeping secrets out

Two layers protect the step's output, its error, its log lines and the events. The output matters because a later step can take it as input.

1. **`sdk.Secret`.** Every credential field has this type. Printing it, logging it or turning it into JSON gives `[secret]`. Only `Reveal()` returns the value, so each use is easy to find in review.
2. **The filter.** Everything a node returns or logs passes through it before it is stored. It replaces every value of that call's credentials with `[secret]`, and also each line of a value that has several, such as a private key.

The filter has limits. It misses a secret that was changed on the way, by base64 for example, and a part of a value, such as only the token in a webhook URL. It also skips values shorter than 8 characters, because replacing those would damage ordinary text. `engine credentials add` warns about these. So a node must not put a secret in its messages in the first place, and the test helper checks each node without the filter.

### The store

- **Encryption** is AES-256-GCM from the standard library, with a random nonce for each value. The credential's name, type and `key_id` are bound to the ciphertext, so a row copied over another one does not decrypt.
- **The keys** are in a file outside the database, named by `PATCHBAY_CREDENTIAL_KEY_FILE`. Each line is a `key_id` and a key. The first line encrypts, and the others only decrypt. The engine refuses a file that other users of the machine can read.
- **The commands** read the secret as JSON from standard input, never from an argument, which would show in the shell history. They check it against the credential type and never print it.

| Command | What it does | New statement |
| --- | --- | --- |
| `engine credentials add <name> --type ssh.key` | Stores a new credential | `InsertCredential` |
| `engine credentials rotate <name>` | Replaces the value | `UpdateCredential` |
| `engine credentials rotate --key` | Encrypts every credential again with the first key in the file. The values stay the same | `ListCredentials`, `UpdateCredential` |
| `engine credentials delete <name>` | Deletes it | `DeleteCredential` |

The worker needs `GetCredential`. Each command writes its event in the same transaction: `credential.added`, `credential.rotated` or `credential.deleted`, with the name, type and `key_id`.

`rotate --key` changes all credentials in one transaction and writes one `credential.reencrypted` event for each. It locks them first. Otherwise a value replaced at the same moment could be overwritten with the old one. `rotated_at` changes only when the value does.

## Errors

```go
type Error struct {
	Code      string // for workflows to test, such as "unreachable"
	Message   string // for people
	Retryable bool   // whether trying again could help
}

func Fail(code, format string, args ...any) error  // not retryable
func Retry(code, format string, args ...any) error // retryable
```

These three fields are what `steps.error` stores. `%w` works in both functions, so tests can still look at the cause.

- **`Retryable` describes the error, not the node.** Whether the step runs again is the engine's decision, from the retry policy and from D14. An `unsafe` node reports the flag honestly and still runs only once.
- **Any other error** is stored with the code `node_error` and is not retried, because nobody said that it is safe to.
- **Codes** are lower case with underscores. A node may not use one of the engine's codes. If it does, or if its code is malformed, the step gets `node_error`.

| The engine's code | When | Retryable |
| --- | --- | --- |
| `timeout` | The time limit was reached | Yes |
| `node_error` | The node returned an error without a code | No |
| `panic` | The node panicked. The engine recovers and logs the stack | No |
| `bad_params` | The resolved parameters do not match the manifest | No |
| `bad_output` | The output is not a JSON object, or is over 4 MiB | No |
| `bad_credential` | Missing, of the wrong type, or cannot be decrypted | No |
| `worker_lost`, `denied`, `timed_out` | Already in `queries.sql` | As set there |

**`timeout` is retryable** because the workflow schema names timeouts as an example of what a retry is for. `ExpireOverdueSteps` records it as not retryable, but it only catches a step that no worker reported on.

**When the context ends**, the engine knows why, so it ignores the node's error and records `timeout` or a cancellation. If the node still returned an output, the output counts. A node that has not returned 10 seconds later is abandoned: Go cannot stop it, so the worker reports the step without it.

**A panic in a goroutine that the node started** cannot be recovered. It ends the whole worker, and every step on that worker is lost. Such goroutines need their own `recover`.

**Text that Postgres refuses.** A command can print bytes that are not UTF-8, or a NUL, which neither `jsonb` nor `text` can hold. The engine replaces them with `�` in outputs, errors and log lines. Otherwise storing the result would fail after the command had already run.

## An example node

This is `discord.send_message` in full, apart from its manifest.

```go
// Package discord provides the discord.send_message node.
package discord

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/PixlHead/patchbay/sdk"
)

//go:embed manifest.json
var manifest []byte

// Module returns the nodes of this package.
func Module() sdk.Module {
	return sdk.Module{
		Manifest: manifest,
		Nodes:    map[string]sdk.Node{"send_message": sdk.New(sendMessage)},
	}
}

type message struct {
	Content  string `json:"content"`
	Username string `json:"username,omitempty"`
}

type credentials struct {
	Webhook struct {
		URL sdk.Secret `json:"url"`
	} `json:"webhook"`
}

type sent struct {
	MessageID string `json:"message_id"`
}

func sendMessage(ctx context.Context, call sdk.Call[message, credentials]) (sent, error) {
	body, err := json.Marshal(call.Params)
	if err != nil {
		return sent{}, err
	}
	// With wait=true, Discord answers with the message it created.
	to := call.Credentials.Webhook.URL.Reveal() + "?wait=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(body))
	if err != nil { // the error quotes the URL, which is the secret
		return sent{}, sdk.Fail("bad_webhook", "the stored webhook URL is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if e, ok := errors.AsType[*url.Error](err); ok {
			err = e.Err // without the URL
		}
		return sent{}, sdk.Retry("unreachable", "could not reach Discord: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return sent{}, sdk.Retry("unavailable", "Discord answered %s", resp.Status)
	case resp.StatusCode != http.StatusOK:
		return sent{}, sdk.Fail("rejected", "Discord answered %s", resp.Status)
	}
	var reply struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return sent{}, sdk.Fail("bad_reply", "could not read Discord's answer: %w", err)
	}
	return sent{MessageID: reply.ID}, nil
}
```

Go's HTTP errors print the full URL, and a Discord webhook URL is the credential. That is why the example removes it twice, and why there is a filter behind it.

The node is `unsafe`, so it does not use `call.Key`. A `keyed` node for a system that supports it would add one line:

```go
req.Header.Set("Idempotency-Key", call.Key)
```

A package `sdk/sdktest` calls a node with a manifest, parameters and credentials, and returns its output, error and log. It fails the test if a credential's value is in any of them, or if the node ignores a cancelled context.

## Chosen and rejected

| Topic | Chosen | Rejected, and why |
| --- | --- | --- |
| Shape of a node | A function with typed parameters, credentials and output | An interface over raw JSON: every node would repeat the decoding, and a mismatch with the manifest would show only when a step runs |
| | One function per node, no state | `Init` and `Close` methods: no planned node needs them |
| Registration | One list in `cmd/engine` | `init()` functions and a global registry: what is registered would depend on imports, and a test could not use a different set |
| Manifest | A JSON file, embedded | Building it in Go: the canvas and the schema checks need the JSON |
| | Go types checked against it at start-up | Generating the Go types or the manifest: a build step for a check that takes little code |
| Defaults | Filled in by the engine before the input is frozen | Filled in by the node: the approver would not see them |
| Output | Must be a JSON object. Its field names are checked at start-up | Failing a step whose output does not match the schema: the effect has already happened, and the step would wrongly say it failed |
| Credentials | A typed field per slot | Looking them up by name in the node: a node could ask for a slot it did not declare |
| | Strings only | Any JSON type: the filter works on text, and no planned credential needs more |
| | The name is part of the step's input | Reading it from the definition when the step runs: the approver would not see it |
| Encryption key | A file | An environment variable holding the key: child processes inherit it, and `docker inspect` shows it |
| | Encrypting in Go | `pgcrypto`: the key would travel to the database |
| Errors | A code, a message and a flag, as the plan says | A field for how long to wait, from rate limits: the retry policy has a backoff. It can be added later without changing any node |
| | Not retryable unless the node says so | Retryable by default: a wrong password would be tried again and again |
| Log | Writers and `Printf` | `slog`: `step_logs` stores plain lines, with no place for levels or fields |
| Attempt number | Not given to the node | Giving it: a node could behave differently on a retry, which `idempotency` promises it does not |

The numbers are starting values: 4 MiB of output, which holds both `ssh.exec` streams even when JSON has to escape every byte, 10 seconds of grace, 10 minutes as the last-resort time limit, 16 KiB per log line and 10,000 log lines per attempt. When lines are cut or dropped, the log says so.

## How this meets the plan

| Constraint under M2 | Where |
| --- | --- |
| Nodes register at compile time | The list in `cmd/engine` |
| Each module embeds its manifest, and the engine validates every manifest at start-up | `catalog.New` |
| A context with its deadline and cancellation | The first argument, always with a deadline |
| Resolved parameters, credentials by slot, an idempotency key, a logger that feeds `step_logs` | The four fields of `Call` |
| An output, or an error with a code and a retryable flag | The function's results, and `sdk.Error` |
| No database access | `Call` has none, and node modules import only `sdk` |
| `idempotency` sets `rerun_safe` | The table under "What the manifest decides" |

## For later milestones

Reading the spec for this note turned up three things that M3 will meet. None blocks M2.

1. **The time limit.** `ClaimStep` returns `timeout_at`, which is in database time. A worker whose clock is wrong would get the wrong deadline from it. Returning the `timeout` as well would let the worker count from the moment of the claim. This changes `queries.sql`.
2. **Bad parameters.** No statement can fail a step that is still `pending`, which is where a step is when its expressions or parameters turn out to be wrong. M3 needs one.
3. **Workers with different nodes.** `ClaimStep` does not look at which nodes a worker has. Every worker therefore has to run the same build of the engine.
