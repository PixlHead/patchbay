# M2: the ssh node

As of 24 December 2026, on branch `m2-ssh`, from `origin/master` at `7fc96b1`. This builds `nodes/ssh` with `exec`, as [the approved design](../design/node-interface.md) has it. M2 is not finished.

**The node is not registered yet**, as asked. `engine nodes` still lists nothing in the normal binary.

## What was built

- **`nodes/ssh/manifest.json`**, a byte-for-byte copy of `spec/examples/ssh.manifest.json`.
- **`ssh.exec`**. It connects, checks the server's key, logs in with the private key and runs one command. `ssh.go` holds the node, `keys.go` reads the credential.
- **Its tests**, which run it through `sdktest` against an SSH server inside the test. All keys are made when the tests run, so there is none in the repository.

| Asked for | How it works | Test |
| --- | --- | --- |
| Refuse a host that is not in `known_hosts` | It fails before it connects | `TestHostKeys` |
| Refuse another key | It fails before the login, and names the fingerprint that the server showed. Revoked keys are refused too | `TestHostKeys` |
| Keep the first 256 KiB of each stream | The rest is read and dropped, so the command can finish. The step's log gets all of it | `TestTruncated`, `TestBinaryOutput` |
| A non-zero exit code is a result | So is an end by a signal: 128 plus its number, as in a shell, with a line in the log | `TestExitCode` |
| Stop when the context ends | The node sends the command `TERM` and closes the connection | `TestContextEnds` |

## Error codes

Workflows can test for these. The design names only `unreachable` as an example, so the others are new here.

| Code | When | Retryable |
| --- | --- | --- |
| `bad_host` | The host is empty or not an address | No |
| `bad_key` | The private key cannot be read, or its passphrase is missing or wrong | No |
| `bad_known_hosts` | `known_hosts` cannot be read, or has only unsupported kinds of key for the host | No |
| `unknown_host` | `known_hosts` has no key for the host and port | No |
| `host_key_mismatch` | The server showed a key that `known_hosts` does not accept | No |
| `unreachable` | No connection | Yes |
| `handshake_failed` | Not an SSH server, or no algorithm in common | No |
| `auth_failed` | The server refused the user or the key | No |
| `rejected` | The server refused the session or the command | No |
| `connection_lost` | The connection ended before the exit code came. The command may have run | Yes |
| `no_temp_file` | See "Good to know" | No |

## Checks

| Check | Result |
| --- | --- |
| `make test`, the whole suite, on Postgres 16.16 | Pass |
| `make vet`, `make generate-check` | Pass |
| `nodes/ssh` on its own, without the workspace: `go vet`, tests, `go mod tidy -diff` | Pass |
| `nodes/ssh` with the race detector, 4 times in a row | Pass |
| 23 parts of the node broken one at a time, in scratch copies | All caught. One pointed at a line that did nothing, which is removed |
| Against a real OpenSSH server in the sandbox, not kept in the repository: three kinds of host key, an RSA login key with a passphrase, exit codes, 5 MB of output, a time limit | Works, except for root as described below |
| CI on GitHub | **Not run.** It runs on pull requests and on `master` only |

Not tested: the one-second limit on sending `TERM` over a connection that is stuck.

## Good to know

- **A command run as root is not stopped on the server.** OpenSSH refuses to pass on signals when the login user is root ("session signalling requires privilege separation"). The step ends on time, but the command runs on. With an ordinary user, `sleep` was gone at once. A command that ignores `TERM` also runs on.
- **After a time limit or a lost connection, the output so far is only in the step's log.** An error has no place for it.
- **`known_hosts` goes through a temporary file**, readable only by the engine's user and deleted before the node connects. The library reads nothing but files, and writing its matching again would be a risk. The file holds public keys only. An engine without a writable temporary folder gets `no_temp_file`.
- **The node asks for the kinds of key that `known_hosts` lists.** Otherwise a server with several keys could show one that is not listed, and be refused although it is the right one.
- **Hashed names, patterns, ports other than 22 and `@cert-authority` lines work.** Lines that cannot be read are skipped, as OpenSSH does.

## Dependencies

| Module | Version | Licence | Why |
| --- | --- | --- | --- |
| `golang.org/x/crypto` | v0.62.0 | BSD-3-Clause | The SSH protocol and `known_hosts`. The standard library has neither |
| `golang.org/x/sys` | v0.51.0, indirect | BSD-3-Clause | `x/crypto` needs it |

**This also changes a version in the engine.** All modules in the workspace share one version of each dependency, and `x/crypto` asks for `golang.org/x/text` v0.45.0. The engine is now built with that, where it had v0.41.0, although `core/go.mod` and `cmd/engine/go.mod` still say v0.41.0. The whole suite passes with it. `go.work.sum` is new for the same reason: a build creates it when it is missing.

## Not done

- Registering the module in `cmd/engine`, and the test there that compares the two copies of the manifest. For now they were compared by hand.
- `docs/STATUS.md` is unchanged, as asked.
- The rest of M2: `nodes/discord`, the credentials store and the filter.

## Open questions

1. **Is it acceptable that a root command runs on after a time limit?** The node cannot change it without a terminal, which would mix stdout and stderr. Proposed: accept it, and say in the install guide to log in as an ordinary user.
2. **Should `cmd/engine/go.mod` and `core/go.mod` name `x/text` v0.45.0 too?** Proposed: yes, in the session that registers the module.
