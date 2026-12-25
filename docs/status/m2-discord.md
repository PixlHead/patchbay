# M2: the discord node

As of 24 December 2026, on branch `m2-discord`, from `origin/master` at `7fc96b1`, with `master` at `80d63c5` merged in on 25 December. This builds `discord.send_message` from [the approved design](../design/node-interface.md). M2 is not finished.

**The code differs from the note's in four places.** One was needed to keep the webhook URL out of errors. The owner asked for the other three after the first report. See [The changes](#the-changes). The note still shows the old code.

## What was built

- **`nodes/discord/discord.go`**, the note's code apart from those changes. It uses `sdk` and the standard library only.
- **`nodes/discord/manifest.json`**, a copy of `spec/examples/discord.manifest.json`, byte for byte.
- **`nodes/discord/discord_test.go`**, tests with `sdktest` against a fake server on this machine.

The module is not in the list in `cmd/engine`, as asked, so no build has the node yet.

## The changes

### Redirects are refused

The note sends the request with `http.DefaultClient`, which follows redirects. Its code was run unchanged against a fake server that answers with a 301:

| The server's `Location` | What the note's code did |
| --- | --- |
| Contains the webhook URL and cannot be parsed | The error quoted the whole webhook URL. Taking the error out of `url.Error` did not help, because Go had put the `Location` in the inner one |
| An ordinary address | Go sent the webhook URL to the new address as the `Referer`, and turned the POST into a GET. The node took the `id` in that answer as the message's and reported success, with nothing posted |

The node now calls `http.DefaultTransport.RoundTrip`, which does not follow redirects and does not put the URL in its errors. A redirect gives `rejected`, "Discord answered 301 Moved Permanently". The code that unwrapped `url.Error` is no longer needed and is gone.

### The three faults the owner asked to fix

| Webhook URL or answer | The note's code | Now |
| --- | --- | --- |
| A URL without a scheme or a host, such as `discord.com/api/…` | `unreachable`, retryable | `bad_webhook`, not retryable, and nothing is sent. The same goes for any scheme but `http` and `https`, and for a query that cannot be read |
| A URL with a query, such as `…?thread_id=5` | Became `…?thread_id=5?wait=true`, so the thread was wrong and `wait` was not set | `…?thread_id=5&wait=true`. A `wait` that is already there is replaced |
| An answer without an `id`, or with an empty one | Success, with an empty `message_id` | `bad_reply`, not retryable, because the message may have been posted |

### A fix outside this module

`TestCredentialsCommand` in `cmd/engine`, which came with the credentials store, failed at random, on `master` too: 8 of 48 runs. Its case "no JSON" used a random text and wanted the error at byte 0, but a text that starts with a digit starts a valid number. The input now starts with an `x`, and 102 of 102 runs pass. The owner asked for this fix on this branch.

## Tests

In every test, `sdktest` looks for the whole webhook URL in the output, the error and the log, and the test also looks for the token alone.

| Case | Test | Result of the node |
| --- | --- | --- |
| Success | `TestSuccess` | The message id. The method, path, `wait=true`, content type and body are compared exactly |
| 429, 500, 503 | `TestRefused` | `unavailable`, retryable, after one request |
| 404 | `TestRefused` | `rejected`, not retryable |
| Unreadable answer: not JSON, empty, cut off, an id that is a number, no id, an empty id, `null` | `TestUnreadableAnswer` | `bad_reply`, not retryable |
| No connection: nothing listens, or the server hangs up | `TestNoConnection` | `unreachable`, retryable |
| Bad URL: a space in the host, a line break, a bad port, a bad query, no scheme, another scheme, no host, only a port | `TestBadURL` | `bad_webhook`, not retryable |
| A webhook URL with a query of its own | `TestQuery` | The query is kept, and `wait` is always `true` |
| Cancelled before and during the answer | `TestCancelled` | Returns at once, and the error wraps `context.Canceled` |
| Redirect | `TestRedirect` | `rejected`, not retryable, after one request |

## Checks

| Check | Result |
| --- | --- |
| The whole suite, `go test -count=1 -tags testkit work`, on Postgres 16.16 | Pass |
| `make test` itself | **Not run.** There was no Docker, so the same Go command ran against an installed Postgres |
| `make generate-check` | **Not run**, for the same reason. No SQL or generated code changed |
| `go vet` on the workspace, with and without the tag `testkit` | Pass |
| `nodes/discord` on its own, without the workspace | Pass |
| `nodes/discord` with the race detector, 20 times | Pass |
| The node broken in 24 ways, one at a time, outside the repository | All caught |
| The module registered in a scratch copy of `cmd/engine` | The start-up checks pass, and `engine nodes` lists it. Run before the three fixes, which change neither the manifest nor the types |
| A real Discord webhook | **Not tried** |
| CI on GitHub | **Failed** at `42636a3`, on `TestCredentialsCommand`. See [A fix outside this module](#a-fix-outside-this-module) |

## Not done

- Registering the module in `cmd/engine`, and the test there that this manifest is the same as the one in `spec/examples`. They were compared by hand with `cmp`.
- `docs/STATUS.md`, left alone as asked.

## Dependencies

None is new.

## Open questions

1. **Should the note's example be corrected?** It still shows the old code, and the next node author may copy the redirect fault. Proposed: yes, by the owner or in the session that closes M2.
