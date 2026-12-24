# M2: the discord node

As of 24 December 2026, on branch `m2-discord`, from `origin/master` at `7fc96b1`. This builds `discord.send_message` from [the approved design](../design/node-interface.md). M2 is not finished.

**One part differs from the note's code**, because that code can put the webhook URL in an error. See [The change](#the-change). The note still shows the old code.

## What was built

- **`nodes/discord/discord.go`**, the note's code apart from that change. It uses `sdk` and the standard library only.
- **`nodes/discord/manifest.json`**, a copy of `spec/examples/discord.manifest.json`, byte for byte.
- **`nodes/discord/discord_test.go`**, tests with `sdktest` against a fake server on this machine.

The module is not in the list in `cmd/engine`, as asked, so no build has the node yet.

## The change

The note sends the request with `http.DefaultClient`, which follows redirects. Its code was run unchanged against a fake server that answers with a 301:

| The server's `Location` | What the note's code did |
| --- | --- |
| Contains the webhook URL and cannot be parsed | The error quoted the whole webhook URL. Taking the error out of `url.Error` did not help, because Go had put the `Location` in the inner one |
| An ordinary address | Go sent the webhook URL to the new address as the `Referer`, and turned the POST into a GET. The node took the `id` in that answer as the message's and reported success, with nothing posted |

The node now calls `http.DefaultTransport.RoundTrip`, which does not follow redirects and does not put the URL in its errors. A redirect gives `rejected`, "Discord answered 301 Moved Permanently". The code that unwrapped `url.Error` is no longer needed and is gone.

## Tests

In every test, `sdktest` looks for the whole webhook URL in the output, the error and the log, and the test also looks for the token alone.

| Case | Test | Result of the node |
| --- | --- | --- |
| Success | `TestSuccess` | The message id. The method, path, `wait=true`, content type and body are compared exactly |
| 429, 500, 503 | `TestRefused` | `unavailable`, retryable, after one request |
| 404 | `TestRefused` | `rejected`, not retryable |
| Unreadable answer: not JSON, empty, cut off, an id that is a number | `TestUnreadableAnswer` | `bad_reply`, not retryable |
| No connection: nothing listens, or the server hangs up | `TestNoConnection` | `unreachable`, retryable |
| Bad URL: a space in the host, a line break, a bad port | `TestBadURL` | `bad_webhook`, not retryable |
| Bad URL: no scheme, no host | `TestBadURL` | `unreachable`, retryable. See question 1 |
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
| 16 parts of the node broken one at a time, in a scratch copy | All caught |
| The module registered in a scratch copy of `cmd/engine` | The start-up checks pass, and `engine nodes` lists it |
| A real Discord webhook | **Not tried** |
| CI on GitHub | **Not run.** It runs on pull requests and on `master` only |

## Not done

- Registering the module in `cmd/engine`, and the test there that this manifest is the same as the one in `spec/examples`. They were compared by hand with `cmp`.
- `docs/STATUS.md`, left alone as asked.

## Dependencies

None is new.

## Open questions

All four are in the note's code, which was kept.

1. **Should a URL without a scheme or a host be `bad_webhook`?** Go accepts `discord.com/api/…` as a URL, so the node says `unreachable` and retryable, although trying again cannot help. The step still runs only once, because the node is `unsafe`. Proposed: yes, by checking both before sending.
2. **Should a webhook URL with a query work?** The node adds `?wait=true` to the end, so `…?thread_id=5` becomes `…?thread_id=5?wait=true`. The thread id is then wrong and `wait` is not set. Proposed: yes, by adding `wait` to the query properly.
3. **Should an answer without an `id` be `bad_reply`?** The node now succeeds with an empty `message_id` when the answer is `{}`. Proposed: yes.
4. **Should the note's example be corrected?** It still shows the redirect fault, and the next node author may copy it. Proposed: yes, by the owner or in the session that closes M2.
