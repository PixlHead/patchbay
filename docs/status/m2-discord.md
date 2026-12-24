# M2, the discord node

As of 24 December 2026, on branch `claude/vibrant-thompson-6bii6j`, from `origin/master` at `7fc96b1`. This builds `discord.send_message` from [the approved design](../design/node-interface.md). M2 is not finished.

**The code differs from the note's in four places.** The note's version was run unchanged first. It reported success for a message that was never sent, and it put the webhook URL in an error. The owner should confirm the changes below.

**There are two versions of this node.** Another session built it at the same time and pushed to `m2-discord` first (`47ed6d4`). This version is on its own branch, and `m2-discord` was not touched. The owner has to pick one.

| | `m2-discord` | This branch |
| --- | --- | --- |
| Redirects | Refused | Refused |
| The server repeats the webhook URL in its status text, in a malformed header or in place of HTTP | The URL is in the error. `TestServerRepeatsTheURL` fails on that code | The URL is not in the error |
| A URL without a scheme or a host | `unreachable`, retryable | `bad_webhook` |
| An answer without an `id` | Success with an empty `message_id` | `bad_reply` |
| Error messages | Give the status text and why an answer could not be read | Give only the status number, and one fixed text for an unreadable answer |

## What was built

- `nodes/discord/manifest.json`, an unchanged copy of `spec/examples/discord.manifest.json`.
- `nodes/discord/discord.go`, the node. `doc.go`, which only held a placeholder, is gone.
- `nodes/discord/discord_test.go`, tests with `sdk/sdktest` against local fake servers.

The module is not registered in `cmd/engine`, as asked, so the normal binary still has no nodes.

## Where the code differs from the note

| The note's code | What went wrong | Now |
| --- | --- | --- |
| Follows redirects | After a 301, 302 or 303, Go sends a `GET`. On a webhook that returns the webhook's own `id`, so the node reported success and no message was sent. The new address also got the whole URL as the `Referer` | A redirect is `rejected` |
| Quotes Go's error and the server's status text, without the outer `url.Error` | Go's errors can quote what the server sent, and the server knows the URL. A malformed header that repeated the URL put it in the step's error | Only errors from the network, the certificate check and the context are quoted. A status is given as its number. `bad_reply` has a fixed text |
| Refuses only a URL that Go cannot parse | A URL without `https://` gave `unreachable`, marked retryable | A URL without a host, or that is not `http` or `https`, is `bad_webhook` |
| Accepts an answer without an `id` | Success with an empty `message_id` | `bad_reply` |

The note itself was not changed, so its example still shows the old code.

## The cases that were asked for

| Case | Result of the node | Test |
| --- | --- | --- |
| Success | `message_id` | `TestSuccess` |
| 429, 5xx | `unavailable`, retryable | `TestStatus` |
| 404 | `rejected` | `TestStatus` |
| An unreadable answer | `bad_reply` | `TestUnreadableAnswer` |
| No connection | `unreachable`, retryable | `TestNoConnection` |
| A bad URL | `bad_webhook` | `TestBadURL` |
| A cancelled call | Returns at once with the context's error | `TestCancelled`, `TestTimeLimit` |
| The URL never in an error or a log line | See below | Every test, and `TestServerRepeatsTheURL` |

`sdktest` looks for the whole URL in the output, the error and the log. The tests here also look for the token alone, and in every cause of the error. The node writes no log lines.

## Checks

| Check | Result |
| --- | --- |
| `go test -tags testkit work`, the whole suite | Pass, on a local Postgres 16.16 |
| `go vet work`, with and without the tag `testkit` | Pass |
| `nodes/discord` on its own, without the workspace: vet, tests, `go mod tidy -diff` | Pass |
| `nodes/discord` 20 times with the race detector | Pass |
| 20 parts of the node broken one at a time, in a scratch copy | All caught |
| The manifest compared with the one in `spec/examples` | The same |
| `engine nodes` with the module registered, in a scratch copy | Passes the start-up checks and lists `discord.send_message  net.outbound, message.send` |
| `make test` itself, `make generate-check` | **Not run.** Docker was not available. No SQL changed |
| A real Discord webhook | **Not run** |
| CI on GitHub | **Not run.** It runs on pull requests and on `master` only |

## Not done

- Registering the module in `cmd/engine`, and the test there that fails when the two manifests differ. Until then nothing guards the copy.
- `docs/STATUS.md`, which is left for the session that closes M2.

## Dependencies

Only `sdk` and the standard library.

## Open questions

1. **Which of the two versions should stay?**
2. **Are the four changes right?** If so, the example in the note should be updated too.
3. **May a stored webhook URL have a query of its own?** Discord uses `?thread_id=…` to post into a thread. The node adds `?wait=true` to the end, as in the note, so such a URL becomes `?thread_id=7?wait=true`, which is wrong. Discord does not put a query in the URLs it hands out, so this is left as it was.
