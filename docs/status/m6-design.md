# M6 session 1: the design of approvals, policy and the config file

As of 1 January 2027, on branch `claude/gracious-bell-rzp0s3`, from `master` at `0e9bda4`. This is a design only.

**Since then:** the owner has approved the note and the patch, with an addition to number 10.

## What was written

- [engine-config.md](../design/engine-config.md): the config file, the policy, asking, deciding, remembered approvals, the ping, the locks with what I measured, the events, and three sessions to build it in. [One table](../design/engine-config.md#the-owners-decisions) has all 19 questions for the owner, with the answers.
- [m6-approvals.patch](../design/m6-approvals.patch): migration `002`, nine new statements, eight changed ones and one that goes, the schema of the config file with an example, both check scripts, two descriptions in the workflow schema, and a test plan. **It is not applied.**
- [m5-webhooks.md](m5-webhooks.md) says now that CI has passed.

No engine code was written, and nothing under `spec/` was changed.

## Gaps found

The ones named in the task are covered. These are new:

- **Answering deadlocks with cancelling.** The order in `queries.sql` takes the approval first. 96 to 100 of 100 pairs deadlocked.
- **What an approver was shown could still be changed.** Only the input was fixed. The node, the message and the deadline were not, a step could go back to `pending` and get another input, and a denial could become an approval. No statement does any of this, but D7 should not rest on that.
- **A user who is disabled while their answer waits for a lock** still decided.
- **No statement makes a user,** and a decision must name one.
- **An approval step would end without the output** that the schema promises.
- **The workflow schema contradicts D9** on tools with `require_approval`: "every call" against "later calls do not ask".
- **An agent in a `foreach`** is a new step for each item. If that were the key, a remembered approval would end with the item.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, with sqlc 1.32.0, in scratch copies outside the repository.

| Check | Result |
| --- | --- |
| CI on pull request 37, and on `master` at `0e9bda4` | Pass |
| The test command of `make test`, before any change | Pass, all 20 packages with tests. The first try failed because my scratch database had stopped |
| `git apply --check`, and that the patch gives exactly the files that were tested | Pass |
| sqlc on the patched SQL | Accepts it |
| `spec/checks/db_test.py`: today's SQL, and the patched one | 222 and 241 checks pass. 74 of the 100 statements run in it, the others are only prepared |
| `spec/checks/validate_spec.py` on the patched spec | Pass, with 20 more cases |
| The test command of `make test`, with the patch and the throwaway engine | Pass, all 20 packages, **after I changed tests in six of them to follow.** Those that follow from the patch are listed in it. The others expected that approvals are refused |
| The race detector on my trials and two storms in `core/run` | No race |
| `002` on a database with 400 steps, while an engine of M5 works on them | Pass. All ran once |

| M6 "Done when", with the throwaway engine | Result |
| --- | --- |
| A definition cannot weaken a gate | Pass, for `require_approval: false` and for steps in a `foreach`, a `loop` and a `switch` |
| The worker receives what was shown, and a change in between fails | Pass, equal to the byte |
| Expiry gives `timed_out` | Pass, also when the deadline passed while nothing ran |
| A second call does not ask, another tool does | Pass, with the test playing the agent |
| A failed ping is retried, a sent one is not sent again | The tests of M3 pass. **Not tried** with a ping about an approval |
| A disabled user cannot decide, and each decision has its name | Pass |

**Locks:** 16 storms with the design as proposed, all passed. [The details](../design/engine-config.md#what-i-tried) have the deadlocks too.

## Not tried

- The config file: reading it, the errors, `engine policy`, and `serve` refusing to start. Only its schema was checked.
- `engine approvals list` and `show`, and showing control characters as escapes. `approve` and `deny` were tried in a simple form.
- The text of the ping and its link.
- A setting for restarts.
- Two `engine policy apply` at the same moment.
- A real agent. That is M7.
- An outage of the database while someone decides.
- `make test` and `make generate-check` themselves: there is no Docker daemon. CI runs on pull requests and `master` only.
- Postgres versions other than 16.

The tests and the throwaway engine are not in the repository. The test plan is in the patch, and the sessions write the tests again.

There is no new dependency.

## Decided by the owner

On 1 January 2027, [all 19 questions](../design/engine-config.md#the-owners-decisions) in the note, as proposed. Number 1 is the approval to change `spec/` as in the patch, and nothing else there. For number 10 the owner added: the approver is `admin` for now, and once there are users, a decision names the user who made it. So the note has no `--user` option any more.

## Open questions

None.
