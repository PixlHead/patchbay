# Running a workflow

Design note for M3, as of 24 December 2026. The owner has approved it, with the SQL in [m3-running.patch](m3-running.patch), which is now applied. The build takes four sessions; [the status page](../STATUS.md) says what is done.

## In short

- A run moves only inside database transactions. Each one stores a result, its events and everything that follows from it, or nothing. So a restart needs no repair step.
- One function moves a scope along. Starting a run, a result, a lost worker and a time limit all end in it.
- `now()` in an expression is the time of the database transaction that evaluates it.
- The SQL needs eight new statements and five small changes. No table changes.
- I tried the SQL with a throwaway engine on Postgres 16.16. Every "Done when" item worked, also with a worker process killed by `kill -9`. Two races turned up that today's rules for cancelling allow; the patch closes both.

## The owner's decisions

On 24 December 2026 the owner approved all seven as proposed.

| # | Question | Approved |
| --- | --- | --- |
| 1 | May `queries.sql` change as in the patch? | Yes: 8 new statements, 5 that return more. See [the SQL](#what-the-sql-cannot-do-yet) |
| 2 | Every run must name a policy, and M6 designs policies. What until then? | The engine creates version 1 with the document `{}`, meaning "no rule". See [the first policy](#the-first-policy) |
| 3 | What if a definition uses something M3 does not have yet? | `engine run` refuses to start it, and names each step and field. See [starting a run](#starting-a-run) |
| 4 | A step fails while others run beside it. What happens to those? | Running steps finish. Queued steps do not start. See [when a step fails](#when-a-step-fails) |
| 5 | The plan has cancelling but names no way to ask for it. | A small command, `engine cancel <run id>`, until the API has one |
| 6 | What does stopping the engine do to running steps? | It waits up to 30 seconds for them. The rest counts as lost. See [stopping](#stopping-and-starting-again) |
| 7 | Where does the engine get the Discord address for its own pings, before M6 designs the config? | A stored credential of type `discord.webhook`, named by `PATCHBAY_PING_CREDENTIAL`. See [pings](#pings) |

## What the SQL cannot do yet

Each "Done when" item, held against `spec/db/queries.sql`:

| Done when | What is missing |
| --- | --- |
| The minimal example runs end to end | The run and its version cannot be read back: **`ReadRun`**, **`GetVersion`**. No policy can be made or read: **`InsertPolicyVersion`**, **`CurrentPolicy`**. A step whose expressions turn out wrong cannot be failed: **`FailPendingStep`**. `GetWorkflow` does not say whether the workflow is switched off |
| Two steps run at the same time | Nothing |
| 300 steps, each exactly once | Nothing |
| A killed worker | `ReapLostSteps` does not return the attempt, which the event and the step's log need |
| A late result is dropped | Nothing |
| Cancelling stops a running step | Two races, below: **`LockRun`**. `CancelOpenScopes` does not say what it closed, so its events cannot be written |
| The exact sequence of events | The two gaps above |
| Stopping and starting again | Nothing |

The "Build" list adds three more:

| Build | What is missing |
| --- | --- |
| Time limits | `ClaimStep` returns the deadline in database time only. A worker whose clock is wrong would stop at the wrong moment, so it now returns `timeout` too. `ExpireOverdueSteps` does not return the attempt |
| `on_error` | Nothing can stop a queued step when its scope has failed: **`StopQueuedSteps`** |
| The `on_failure` scope | It reads the steps and the error of the top scope, which it cannot find: **`FindScope`** |

### The two races

Both are in the way cancelling works today, and I reproduced both.

1. **A step starts after the cancel.** A step fails, and its transaction opens `on_failure`. At the same time someone cancels the run. The cancel cannot see the new steps, because they are not committed yet. They then run in a cancelled run.
2. **The run never ends.** Two workers stop the last two steps of a cancelled run at the same moment. Each still counts the other's step as running, so neither finishes the run.

**The fix is a lock on the run, taken first.** Moving a run along takes it shared with `ReadRun`, so parallel branches still do not wait for each other. Cancelling takes it alone with `LockRun`. If `ReadRun` says that a cancel was requested, the transaction rolls back and begins again with `LockRun`.

One deadlock remains possible. The reaper has to lock steps before it knows their runs, so it can collide with others in a run that is being cancelled. Postgres stops one side, and that transaction runs again, as the rules in `queries.sql` already ask.

## The first policy

Before it starts a run, the engine calls `InsertPolicyVersion` with version 1 and `{}`. If the version exists already, nothing happens. Otherwise it writes `policy.changed` in the same transaction. If two engines do this at once, one waits and then reads the other's.

`{}` has no rule, so **no node needs approval before M6, not even `ssh.exec`.** M6 must keep reading `{}` this way, or add a version 2, because versions never change and old runs point to this one.

**Runs that a trigger starts follow the same rule.** From M5 on, schedules and webhooks start runs too, and M5 comes before M6. The owner decided on 29 December 2026 that these runs may use every node, also those with capabilities such as `ssh.exec`: whoever puts one behind a trigger is responsible for it. So M5 refuses nothing because of a capability. `require_approval` is still refused until M6, in every run, because its author asked for a person.

## Starting a run

`engine run <workflow> --input <json>` creates the run and prints its id. It does not wait for the run to end: `engine serve` or a worker does the work.

1. Take `LockWorkflow` and read the current version. Refuse if the workflow does not exist or is switched off.
2. Refuse what M3 cannot do: any step type but `node`, `require_approval: true`, and `concurrency`. Ignoring `require_approval` would run a step that its author wanted a person to see first (D7). Ignoring `concurrency` would let runs overlap.
3. Fill in the defaults of top-level input fields, then check the input against the definition's `input`.
4. In the same transaction: create the run, open the top scope with all its steps as `pending`, and move the scope along.

## How a scope advances

One function does this, always inside the transaction that made it necessary. It decides from what is stored, so calling it twice does no harm.

1. `ReadRun`, or `LockRun` when cancelling. If the run is cancelled, see [cancelling](#cancelling).
2. Store what happened: `CompleteStep`, `FailStep` or `CancelStep`. **No row means the step belongs to someone else by now: roll back and drop the result.**
3. `LockScope`. If the scope is no longer running, commit and stop.
4. `ListStepsInScope`, then go through the definition's steps in order. For each `pending` step whose `needs` have all ended:
   - `if` gives false: `SkipStep`.
   - Otherwise resolve `with`, fill in the manifest's defaults, check the result against `params`, and `QueueStep`.
   - Something in this goes wrong: `FailPendingStep`.
5. Repeat step 4 until nothing changes, because a skipped step can make the next one ready.
6. If every step has ended, finish the scope, then the run.

**"Ended"** means succeeded, skipped, or failed with `on_error: continue`. A skipped step's output reads as null.

**Every report goes through all of this, also one that puts the step back in the queue,** because the scope may have failed in the meantime.

**Only the database can make this function fail.** A wrong expression, a node that is no longer in the build or a definition that newer rules would refuse becomes a failed step. Otherwise one bad run could stop the reaper for all runs. For the same reason a stored definition is read without validating it again.

### When a step fails

This is about a step with `on_error: fail`, which is the default.

- Pending steps are skipped, and queued ones stop (`StopQueuedSteps`). A queued step that never ran is skipped. One that was waiting for another attempt has failed, with the error it has.
- **Running steps finish,** and their output is kept. Stopping an `unsafe` node halfway would leave nobody sure of what it did.
- When none is left, the top scope fails. Its error holds the code, the message and the path of the step. If several steps failed, it is the one that caused the failure: the first whose `step.failed` is in the log. A step that was stopped while it waited for another attempt comes after it. The owner decided this on 28 December 2026. Before, it was the one that comes first in the definition.
- If there is an `on_failure` block, it opens as the scope `@on_failure`, in the same transaction. When it has ended, the run fails with the original error, even if a step of `on_failure` failed too.

### The end of a run

`output` is resolved when the top scope succeeds. If that goes wrong, the run fails, and `on_failure` runs. A cancelled run does not run `on_failure`.

## Expressions

### `now()` is the database's clock

Expr's own `now()` reads the clock of the machine, and gives its answer in that machine's time zone. Both were confirmed.

- **Where the time comes from.** `ReadRun` and `LockRun` return `db_now`, which is Postgres's `now()`. They are the first statement of every transaction that evaluates anything, so this costs no extra query.
- **How it gets in.** The engine gives Expr its own function `now`, which replaces the built-in one. The checks on saving use the same function, so a definition cannot be accepted by one and refused by the other. `now()` and `now(timezone("Europe/Berlin"))` both keep working.
- **It is in UTC,** wherever the engine runs. The driver returns times in the machine's zone, so the engine converts them.

What this means for an author:

- Every `now()` in one transaction gives the same time. In the first steps of a run it equals `run.started_at`.
- **It is the time the step was queued, not the time it runs.** The step's input is fixed at that moment. A retry, or a second worker after a crash, gets the same value.

### Values

| Result | Alone, as in `"${x}"` | Inside a text |
| --- | --- | --- |
| Text | As it is | As it is |
| Number, true or false, null, list, object | Keeps its type | As JSON |
| Time | A text in RFC 3339 | The same |
| Length of time, such as `now() - run.started_at` | Refused: `bad_expression` | Refused |

A length of time would otherwise become a count of nanoseconds without a word. The message will suggest `.Seconds()`.

`trigger.type` is `manual` for a run that a person started, and `trigger.id` is null.

`${now}` without brackets passes `engine validate` today, as does `${len}`, and gives a function instead of a value. Session 1 makes the check refuse both.

### Two new error codes

`bad_expression` and `unknown_node`, neither retryable. The `sdk` must reserve them, so that no node can use them.

### A limit on expressions

**Approved by the owner on 25 December 2026, as proposed, and built in session 2** in `core/definition/work.go`. It needed no change under `spec/`, no new dependency and no new error code.

**The decision:** count the work an expression does, and stop it at a fixed count. The expression that session 1 reported stops after about 0.3 seconds, and it stops at the same count every time. The measurements below were made with a throwaway version before the decision.

It is a limit on work and not on time. On a slower machine the same count takes longer.

#### The problem is wider than nested loops

With Expr 1.18.2, on 4 processors:

| Expression | Without a limit |
| --- | --- |
| The reported one, three loops over 900 numbers | 10 seconds, and 555 MiB of memory |
| `uniq(list)`, with 20,000 small objects | Still running after 15 seconds |
| `text matches "((a?){30}){30}b"`, with 4 MiB of text | Still running after 15 seconds |
| `reduce(1..22, [#acc, #acc], 1)` | 1 second. Each step more doubles the time and the size of the result, so `1..40` would use up the memory |

A step's output may be 4 MiB, so lists and texts of this size can occur. The second and third have no loop that the author could see. In the last one the time goes into writing the result as JSON, after Expr is done.

**What it does to the locks:** on Postgres, an `engine cancel` had to wait 11 seconds for the reported expression. With the count it waited 0.6 seconds. The transaction is not harmed in either case, and can still record the failed step.

#### The options

| Option | Does it stop? | Same result on a retry or another machine? | What I measured |
| --- | --- | --- | --- |
| **Count the work (chosen)** | Yes | Yes | The count was identical in four processes with 1, 2 and 4 processors |
| Give up waiting after a time | No. Expr has no way to stop it from outside | No | The caller went on after 0.1 seconds. The expression used a processor for 9 seconds more |
| Look at the clock inside each loop | Only between two rounds of a loop | No | `uniq` over 6,000 objects ran 6 seconds past a limit of 0.1. An expression near the limit passed 5 times of 10 on an idle machine, and never on a busy one |
| A child process that can be killed | Yes | No | About 12 ms to start the engine for each evaluation, and all data has to be copied to it |

Also rejected:

- **Expr's own memory limit.** It is on already, and none of the four expressions above reaches it.
- **Forbidding loops inside loops.** It would refuse useful expressions, and would not catch `uniq` or `matches`.
- **Evaluating before the transaction.** No locks would be held, but the values could be out of date and `now()` would no longer be the transaction's time.

#### How it works

- After Expr has checked and optimized an expression, the engine adds small counting calls to it, and Expr runs them with the rest. A call that goes over the limit returns an error, and Expr stops.
- Each round of a loop costs by the size of its body. Functions and operators that go through a list or a text cost by its size. The result costs by its size too.
- `uniq`, and `matches` with a pattern that is not fixed, are replaced by versions that count as they go.
- **The limit is 50 million units for each step,** shared by its `if` and all of its `with`. The run's `output` has the same limit of its own. It is a constant and not a setting, so that all workers agree.
- A step over the limit fails with `bad_expression`, **not retryable**, because a retry would give the same answer. The message says that the expression takes too much work. `on_error` and `on_failure` work as for any failed step.

What 50 million units allow:

| | Time | Share of the limit |
| --- | --- | --- |
| `steps.a.output.code == 3` | Under 0.1 ms | Almost none |
| `filter` and `map` over 20,000 objects | 6 ms | 3% |
| Matching two lists of 500 objects | 30 ms | 12% |
| Searching a 4 MiB log for `ERROR\|FATAL` | 0.1 s | 51% |
| Splitting that log into 70,000 lines, with a pattern on each | 0.04 s | 90 to 97% |
| The slowest I could make out of 39 bad ones | 0.7 s | 85% |

#### What it costs

- About 500 lines of code, with a price for each function of Expr. A test fails if Expr gets a function that has no price.
- It uses more of Expr's packages than today (`checker`, `optimizer`, `compiler`, `conf`, `builtin`). They are public, but an update of Expr may need changes here.
- Small expressions took about the same time as before: 19 µs with and without for `input.host`, and 35 instead of 30 µs for a condition. A tight loop is up to four times slower.
- **Some expressions are refused that would have finished.** Prices are estimates, and patterns are priced for their worst case. The two rows on a 4 MiB log show how close that can come.
- `engine validate` cannot warn about it, because the count depends on the data.
- **The limit is for one step.** A transaction that queues many steps can take the sum of theirs.
- Expr gives the names of an object in random order. An expression that stops early in such a list can differ in its count, as it can in its result today.

Three things were added, two while building it and the last after [the review of session 2](../reviews/2026-12-27-m3-session-2.md):

- **Joining texts with `+` has a price too.** Expr charges only for what is added, but copies the whole text each time.
- **A value may be nested 5,000 levels deep at most.** An expression can build far more with little work, and Postgres refuses to store 20,000. That would have failed the whole transaction and not the step. The definition can have more lists around that value. If a step's input or the run's output is more than 10,000 deep in all, which JSON does not allow, it fails with `bad_expression` too.
- **A text used as a name has a price too,** 1 unit for each 16 bytes: in `x[name]`, `get`, `name in x`, `{(name): 1}`, `fromPairs` and `merge`, and as the result of the body of `groupBy` and `sortBy`. Looking a name up reads all of it. A number with so many digits that Expr cannot count with it is priced as a text as well.

## The worker loop

One process has one loop, some slots (10 unless set) and one id, new at each start: host name, process id and a random part.

1. **Claim** while a slot is free: `ClaimStep` and its event, in a transaction of their own.
2. **Wait** when there is nothing to claim, until `step_queued` arrives or 2 seconds pass. The worker starts listening before its first claim, so nothing slips in between. A retry sends no notification when its delay ends, so it can start up to 2 seconds late.
3. **Run** the node as [the M2 note](node-interface.md) describes: read the credentials, count the time limit from the claim on the worker's own clock, and store log lines in batches.
4. **Heartbeat** every 5 seconds for each step, on its own timer. If a cancel was requested, or there is no row, stop the node.
5. **Report** as above, after the last log lines are stored. If the database cannot be reached, keep trying, with the heartbeat still going. An output that cannot be stored is no such case: `Complete` fails the step with `bad_output` itself and returns no error. If the database is there and refuses a report five times, the worker gives up and the step counts as lost.

**Connections.** One to listen, and a pool of 10 for everything else, however many slots there are. No connection is held while a node runs. My throwaway engine used three per slot and soon hit the server's limit of 100.

**Retries.** `Fail` in `core/run` computes the delay from the definition, because the worker does not have it: `initial_delay` times `factor` for each earlier failure, at most `max_delay`. With `jitter` it is cut to a random share between 50 and 100 percent. Attempts lost to a dead worker do not count.

**A worker that cannot reach the database** stops its nodes 20 seconds after the last heartbeat that got through. Nodes get 10 seconds to stop, so they are gone when the step counts as lost, after 30. A node that ignores this can still run on. Only its result is sure to be dropped. If the node returned an output all the same, the worker goes on trying to report it. Otherwise it reports nothing and lets the step count as lost, so that D13 decides what happens next.

**Upkeep.** Every worker calls `EnsureEventPartitions` when it starts and once a day. Otherwise one that runs for more than three months could store nothing any more. The plan has this in M10.

**An error's message** is cut after 16 KiB, in `core/run` and after the filter for secrets. Without a limit, Postgres could refuse it and the step would never end.

### Lost workers and time limits

`engine serve` does both every 5 seconds. Several can run at once.

| | Lost worker | Time limit |
| --- | --- | --- |
| Statement | `ReapLostSteps` | `ExpireOverdueSteps` |
| When | No heartbeat for 30 seconds | 60 seconds past the limit, which means that the worker did not report it |
| Then | `safe` or `keyed`: back to the queue, at most 3 times. Otherwise the step fails with `worker_lost` | The step fails with `timeout` |
| Ping | One for each step | None of its own |

The 60 seconds are longer than the 30 on purpose, so that a dead worker is recorded as one.

**After the database was away,** every heartbeat is old, though the workers are fine. So the reaper starts only when it has been connected for 30 seconds without a break. Any error counts as a break. So do more than 20 seconds between two looks on the database's own clock, which is what a machine that was asleep looks like. The time limits wait in the same way, and come after the lost workers in each look.

### Cancelling

`engine cancel` closes everything that has not started, in one transaction. If nothing is running, the run ends there. Otherwise each worker stops its node at the next heartbeat, and the last one ends the run.

If the node still returns an output, the output counts and the step has succeeded. The run is cancelled all the same. An error in a cancelled run is never retried.

### Pings

The outbox row is written with the change it announces, so neither exists without the other. `engine serve` sends the rows itself, because `core` may not import `nodes/discord` (D5).

- A ping names the workflow, the run, the step and the error code. It also has the first 300 characters of the message, with mentions such as `@everyone` switched off.
- A failed send is tried again after 10 seconds, then twice as long each time, at most 1 hour, 10 times in all. The other pings then wait for the next look, 5 seconds later, because Discord limits how many it takes.
- A run's ping is sent when the run ends, so after `on_failure`, and after steps that were still running when it failed. With a slow step that can be long after the failure.
- **A late report is ignored.** `MarkNotificationSent` and `MarkNotificationFailed` also check `attempts`, as a step's statements do, and return no row when another process has taken the ping since. Then no event is written. They check `status` too, so that a report that is stored twice, because the answer to the first got lost, writes one event. The owner approved the first on 25 December 2026 and the second on 29 December. It is not in the patch: session 4 changed both statements and their tests.
- Without `PATCHBAY_PING_CREDENTIAL`, `serve` says so at the start and sends nothing. The rows wait, and go out once it is set. The same goes for a credential that cannot be read, and no attempt is used up meanwhile.

## The commands

| Command | Does |
| --- | --- |
| `engine run <workflow> --input <json>` | Starts a run and prints its id |
| `engine cancel <run id>` | Cancels it |
| `engine serve [--lanes <list>] [--slots <n>]` | A worker, the reaper, the time limits and the pings |
| `engine worker --lanes <list> [--slots <n>]` | A worker only |

`serve` takes the lanes `default` and `timed` unless told otherwise. Workers alone do not notice lost steps, so at least one `serve` must run.

## Stopping and starting again

After every commit, a run that is not over has a step that is queued or running. I looked 8,315 times while runs were starting, failing, losing workers and being cancelled, and found no exception. That is all a restart needs:

| Left behind | What picks it up |
| --- | --- |
| A queued step | The next worker that claims |
| A running step | The reaper, 30 seconds after `serve` is back |
| A result that was not stored | Lost with its worker, so the same as a running step |
| A ping that was not sent | The next `serve`. If it stopped between sending and noting it, the ping is sent twice |

**On the first Ctrl-C or SIGTERM** the engine claims nothing more and waits up to 30 seconds for its running steps. After that, or on a second signal, it exits, and the steps left count as lost. Without the wait, every restart would fail the `unsafe` steps that were running. Handing a step back stays in M10.

`docker stop` kills a container after 10 seconds unless told otherwise, so its limit must be raised above 30. An `unsafe` step that needs longer than the wait still fails.

All workers must be the same build. A step claimed by a worker without its node fails with `unknown_node`.

## Events

One event for each change, in the same transaction. These are all the types M3 writes:

| Type | When | `data` |
| --- | --- | --- |
| `run.created` | The run is stored as running | `workflow_id`, `version` |
| `run.cancel_requested` | Someone asked for it | |
| `run.succeeded`, `run.failed`, `run.canceled` | The run ends | If failed: `failed_step`, `code` |
| `scope.opened` | A scope and its pending steps are stored | `path`, `steps` |
| `scope.succeeded`, `scope.failed`, `scope.canceled` | The scope ends | `path` |
| `step.queued` | From pending to the queue | `path` |
| `step.claimed` | A worker takes it | `path`, `attempt` |
| `step.requeued` | From running back to the queue | `path`, `attempt`, `code`, `delay_ms` |
| `step.succeeded`, `step.canceled` | The step ends | `path`, `attempt` |
| `step.failed` | The step ends | `path`, `attempt`, `code` |
| `step.skipped` | It never ran | `path`, `reason`: `condition` or `scope_failed` |
| `worker.lost` | Before the `step.requeued` or `step.failed` that follows from it, one for each step | `path`, `attempt`, `worker` |
| `worker.started`, `worker.stopped` | A worker begins, or stops cleanly | `hostname`, `pid`, `lanes`, `version` |
| `policy.changed` | A policy version is stored | `version`, `previous_version` |
| `notification.sent`, `notification.failed` | A ping went out, or was given up | `notification_id`, `kind`, `run_id` |

- **Who did it:** the worker for what it claims and reports. `operator` with the database role for `engine run` and `engine cancel`, as in `engine apply`. `engine` for everything that follows.
- **No event holds an error's message, an input or an output.** The log cannot be changed, so a secret that slipped past the filter could never be removed. The message is on the step.
- The last three rows have no `run_id`, so they never appear in a run's history. A ping goes out at no fixed moment and would make the sequence unpredictable.
- Heartbeats, `last_seen_at` and a ping's failed attempts are not changes of state and write nothing.

These sequences came out of the throwaway engine, and become the test for "matches the expected sequence exactly":

| Workflow | Events |
| --- | --- |
| One step | `run.created`, `scope.opened`, `step.queued`, `step.claimed`, `step.succeeded`, `scope.succeeded`, `run.succeeded` |
| `a` fails, `b` follows it, and there is an `on_failure` with `tell` | `run.created`, `scope.opened`, then for `a` `step.queued`, `step.claimed`, `step.failed`, then `step.skipped` for `b`, `scope.failed`, `scope.opened`, then for `tell` `step.queued`, `step.claimed`, `step.succeeded`, then `scope.succeeded`, `run.failed` |
| A `safe` step loses its worker once | `run.created`, `scope.opened`, `step.queued`, `step.claimed`, `worker.lost`, `step.requeued`, `step.claimed`, `step.succeeded`, `scope.succeeded`, `run.succeeded` |
| An `unsafe` one does | `run.created`, `scope.opened`, `step.queued`, `step.claimed`, `worker.lost`, `step.failed`, `scope.failed`, `run.failed` |
| Cancelled while `a` runs, with `b` after it | `run.created`, `scope.opened`, `step.queued`, `step.claimed`, `run.cancel_requested`, `step.canceled` for `b`, `scope.canceled`, `step.canceled` for `a`, `run.canceled` |

For steps that run in parallel, only the order within each step is fixed. The database returns the rows of a cancel in no fixed order, so the engine sorts them by path before it writes the events.

## The sessions

Four, in this order, each on its own branch and merged before the next. The first starts when M2 is merged.

| # | Builds | Done when |
| --- | --- | --- |
| 1 | The patch, `make generate`, and the tests in its plan. Resolving expressions: `now()`, the table of values, manifest defaults, the check against `params`, the two error codes | Every statement passes its plan. `now()` equals the database's time with the machine in another time zone |
| 2 | First a proposal for a time limit on expressions, which the owner decides on (asked for on 25 December 2026, see [the report of session 1](../status/m3-expressions.md#decided-by-the-owner)). Then `core/run`: starting, advancing, failing, `on_failure`, the output, cancelling, the first policy. `engine run` and `engine cancel` | The sequences above come out exactly, with a test that plays the worker. A storm of cancels leaves nothing open |
| 3 | `core/worker`: the loop, heartbeat, time limits, retries, credentials, the filter on results, log batches. `engine worker` | The minimal example, two parallel steps, 300 steps, and cancelling |
| 4 | The reaper, `ExpireOverdueSteps`, the pings and their check on `attempts`, `engine serve`. Stopping came with session 3, but for the tests that kill processes | Killed worker processes, late results, stopping and starting again. Then the whole "Done when" list of M3 |

- **The end-to-end tests live in `cmd/engine`,** with the tag `testkit`, because `core` may import no node module. They start real processes and kill them.
- **The minimal example uses `discord.send_message`.** The test runs it with that node replaced by `testkit.echo`, which is how I read "with testkit nodes".
- **New dependency:** the pool in pgx needs `github.com/jackc/puddle/v2` (MIT) and `golang.org/x/sync` (BSD-3-Clause). It arrives in session 3.

## Chosen and rejected

| Topic | Chosen | Rejected, and why |
| --- | --- | --- |
| Lock against cancelling | A shared lock on the run | One exclusive lock for every result: parallel branches would wait for each other, which the scopes are there to prevent |
| | | Cancelling twice, to catch what appeared: it can go on forever, and a step could still start |
| Clock for `now()` | The transaction's `now()` | `clock_timestamp()`: two `now()` in one step would differ, and neither would match the times stored with it |
| Reading the version | Kept in memory once read | Reading it for every result: it can be large, and it never changes |
| Failing a pending step | `FailPendingStep` | Queueing it and letting a worker fail it: it would use a worker, and the input it would store is the one that is wrong |
| After a failure | Running steps finish | Stopping them: there is no way to undo half a command |
| Lost step | `worker.lost`, and the step's own event | One event for both: a step's history could not be read from `step.*` alone |
| Restart | Nothing special | A repair pass at the start: it would hide a transaction that stored half of a change |

## Left for later

- **M4:** `ListStepsInScope` reads every output of the scope each time a step ends. 300 small steps took about 1 second in all with 12 slots. Large outputs would be slower.
- **M4:** `StopQueuedSteps` leaves waiting steps alone. When containers and approvals exist, a failed scope must close those as well.
- **M5:** a queued run needs an event `run.started`. The end of a run must call `NextQueuedRun`, also when it was cancelled.
- **M5:** cancelling a run that is still queued. The owner decided on 25 December 2026 that `FinishRun` then also accepts a queued run, but only with the status `canceled`. `RequestCancel` and `FinishRun` must share one transaction, or the run could start in between. Such a run has no `started_at`. Until this is built, a cancelled queued run cannot be ended and can still start.
- **M6:** `CancelPendingApprovals` returns nothing, so its events cannot be written.
- **M10:** a step's `node_version` is set when the scope opens. After an upgrade in the middle of a run, it names the older version.
