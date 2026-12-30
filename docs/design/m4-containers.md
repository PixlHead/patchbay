# Containers

Design note for M4, as of 29 December 2026: `switch`, `foreach`, `loop` and `wait`. The owner approved it on 30 December 2026, together with the SQL in [m4-containers.patch](m4-containers.patch). The patch is applied and all three sessions are built. What came out differently, or was tried only then, is in the reports of [session 2](../status/m4-switch-wait.md) and [session 3](../status/m4-foreach-loop.md).

## In short

- A container is a step that waits for the scopes it opens. When a scope ends, its transaction goes on with the container, and then with the scope around it. So a restart still needs no repair step.
- When a container ends early, everything open inside it is closed in the same transaction. Steps that are running finish, and nothing after the container starts before they have.
- Closing needs the run to itself, with `LockRun`. Without that lock, a trial left a step open in a closed scope both times I ran it.
- `engine serve` gets a third loop, the clock. It looks every second for timers that are due and containers past their time limit.
- The SQL needs nine new statements and four changed ones. No table changes, so there is no migration.
- I tried it with a throwaway engine on Postgres 16.16. Every item on M4's "Done when" list worked, also with `kill -9`.

## The owner's decisions

On 30 December 2026 the owner approved all seven as proposed.

| # | Question | Approved |
| --- | --- | --- |
| 1 | May `queries.sql` and `spec/checks/db_test.py` change as in the patch? | Yes. See [the SQL](#what-the-sql-cannot-do-yet) |
| 2 | Do `index` and `loop.iteration` start at 0 or at 1? They are also the number in the path. | Both at 0. `input.hosts[index]` needs it, and the comment on `CountScopesOpened` already says so for both. The third iteration is then `verify[2]` |
| 3 | A loop with `on_exhausted: continue` runs out. Has its step succeeded or failed? The schema does not say. | Failed, with the code `exhausted`. It keeps its output, and the run goes on. The disk-cleanup example reads it this way: its output `verified` is `steps.verify.status == 'success'`, which would otherwise always be true |
| 4 | What does a container's error say when a step inside it failed? | The code and message of that step, and its path in a new field `step`. `run.failed_step` then names the step at the bottom, such as `a[1]/b[0]/c/yes/d` |
| 5 | A container ends early because of its time limit, a failed item or a failed step beside it. What happens to the steps running inside? | They finish, as decided for M3, and what comes after waits for them. The price: a container with a limit of 5 minutes can hold up the run for as long as the slowest step in it |
| 6 | What status do containers and timers get that are stopped because something else failed? | `canceled`. `on_failure` can then tell them from the step that failed. The schema allows it |
| 7 | How large may the output of a `foreach` be? Without a limit, 1,000 items of 4 MiB would be more than Postgres can store, and the run could never go on. | 4 MiB for all items together, as for a node. Over that, the step fails with `bad_output` |

**Rejected for 5:** stopping a running step at its next heartbeat. It needs a change to `Heartbeat`, and it would stop `unsafe` nodes halfway.

## What the SQL cannot do yet

Each "Done when" item, held against `spec/db/queries.sql`:

| Done when | What is there | What is missing |
| --- | --- | --- |
| Each container has tests for success, failure and limits | `StartContainer`, `ChildFinished`, `StartTimer`, `DueTimers`, `FinishWaitingStep` | **Output:** a `foreach` cannot collect the outputs of its items: `ForeachOutput`. **Failure:** nothing closes what is inside a container: `StopStepsInside`, `CloseScopesInside`, `ListRunningInside`. **Limits:** `ExpireOverdueSteps` returns containers, but 60 seconds late, and with a lock in the wrong order: `OverdueContainers` |
| 20 items, never more than 2 scopes at once | `ChildFinished` locks the container, so two items that end together take turns. `CountScopesOpened` gives the next number | The next item cannot be read without the whole list: `ReadItem`. `StartContainer` forgets the number of items when a container comes back from a timer |
| A loop stops at `max_iterations` and follows `on_exhausted` | `ChildFinished` counts the iterations. `FinishWaitingStep` can store an output and an error together | `StartContainer` does not check that the delay is over, so two clocks could start two iterations |
| Three deep, and a failure at the bottom reaches the run | `ChildFinished` returns the scope around the container | The way from a scope to those around it, for `steps.<id>`, the item and the index: `EnclosingScopes`, `ReadResults` |
| Step paths match `001_init.sql` | `CreateScope` and `InsertStep` take any path | Nothing |

Two more gaps come from M3:

| Gap | Change |
| --- | --- |
| `ListStepsInScope` reads every output each time a step ends | It no longer returns them. `ReadResults` reads the steps that an expression names, and only when it is evaluated |
| To find the step that failed a scope, the engine reads the whole history of the run. With containers this would happen for every failed item | `FailuresInScope` returns the failed steps of one scope |

201 steps side by side, one after the other through one worker:

| Each output | Today | With the patch |
| --- | --- | --- |
| 10 bytes | 0.4 s | 0.3 s |
| 100 KiB | 10.9 s | 0.6 s |

`DueTimers` loses its lock, because the run has to be locked first. Two clocks can now see the same timer, and the statement that fires it lets only one through.

## How a scope advances now

M3's rules stay. What is new:

**A list instead of a call.** Opening a scope, or ending a container, puts a scope on a list. The transaction works through the list until it is empty, and reads each scope afresh. Calling `advance` from within `advance` would go on with an outdated picture of the outer scope.

**Going up.** When a scope inside a container ends:

1. `FinishScope`, with the output of its last step.
2. `ChildFinished` on the container. This locks the container, so items that end together take turns.
3. The container opens its next scope, waits, or ends with `FinishWaitingStep`.
4. If it has ended, the scope around it goes on the list.

**A result for a closed scope.** A step can still run in a scope that was closed. Its result and its event are stored. If the step went back to the queue, because of a retry or a lost worker, `StopQueuedSteps` ends it at once. Then the nearest scope around it that is still open goes on the list.

**What an expression reads.** `steps.<id>` means the step of that name in the nearest scope, as the check on saving does it. The item, the index and `loop` come from the `vars` of the scopes, the inner ones first. In `on_failure`, also inside its containers, the steps of the top scope come last.

**The definition of a step** is found by walking along its path. `loadScope` and `backoff` both use this. Today `backoff` compares whole paths, so a step inside a container would get no delay.

**"Ended"** also asks that nothing is running inside. This matters only for a container that failed and has `on_error: continue`.

## The four types

`if` works as for a node. If something in a step's own expressions is wrong, the step fails before it opens anything, with `FailPendingStep`. No container has a retry.

| | `switch` | `foreach` | `loop` | `wait` |
| --- | --- | --- | --- | --- |
| Starts by | Testing the cases in order and opening the first that is true, or `default` | Evaluating `items` once and storing the list as its input | Opening iteration 0 | `StartTimer`. `for` counts from the database's time |
| Scope | `escalate/still_full` | `check_hosts[2]` | `verify[2]` | None |
| `vars` | None | The item under its `as` name, and `index` | `loop.iteration` | |
| Goes on | | Opens the next items, up to `concurrency` | Evaluates `until` in the scope of the iteration. Then `delay`, then the next one | |
| Output | That of the branch's last step | A list with one entry for each item | That of the last iteration's last step | null |
| Limit | | More than `max_items`: fails with `too_many_items`, and nothing opens | `max_iterations`, see below | |

Things the schema leaves open, and how I read them:

- **The last step** is the last in the list, whatever `needs` says. If it was skipped, the output is null.
- **No case is true and there is no `default`:** the step is skipped, with the reason `no_match`.
- **An empty list** succeeds with `[]`.
- **`on_item_error: continue`** leaves null for a failed item, and the step succeeds, even if all items failed. Null can also mean that the last step was skipped.
- **A loop without `until`** succeeds after `max_iterations`. `on_exhausted` is only about an `until` that is still false.
- **An iteration that fails** fails the loop. A wrong `until` does too, with `bad_expression`.
- **`until` of a wait:** a time in the past goes on at the clock's next look. Anything but a timestamp fails with `bad_expression`.
- **`defaults.timeout` is for nodes only.** A container without its own `timeout` has no limit. `newStep` gives every step a limit of 10 minutes today, so this must change.

**Two new error codes,** `too_many_items` and `exhausted`. The `sdk` must reserve them, so that no node can use them.

### A limit on one transaction

If no step of an iteration needs a worker, for example because its `if` is false, the next iteration follows in the same transaction. A loop with `max_iterations: 1000000` would then hold its locks for hours. `max_iterations` has no upper limit in the schema.

So one transaction opens at most 100 scopes. After that:

- If a scope of this container is still open, the rest follows when that one ends.
- Otherwise the container waits for a timer that is due at once, and the clock goes on with it.

A loop with 2,000 such iterations took 20 further transactions, the longest 0.23 seconds. The expressions count too: the transaction also stops opening scopes after 50 million units of work, the limit of one step. That second part I did not try.

## When something fails

**A step fails its scope,** in this order:

1. Pending steps are skipped, and queued ones stop, as in M3.
2. Timers and containers of the scope end as `canceled`.
3. Everything inside those containers is closed, at any depth: `StopStepsInside`, then `CloseScopesInside`.
4. When nothing is running below the scope any more, it fails. If it is inside a container, that goes on as [above](#how-a-scope-advances-now). At the top, `on_failure` opens.

**An item fails,** with `on_item_error: fail`: the `foreach` fails at once, and the other items are closed as in step 3.

**A container reaches its time limit:** it fails with `timeout`, and what is inside is closed as in step 3.

**The run is cancelled:** nothing changes. `CancelOpenSteps` and `CancelOpenScopes` already work at any depth.

**The error of a container** is stored as `{code, message, retryable, step}`. `step` is left out when the container itself is the cause, as with `timeout` or `exhausted`.

## Locks

Going up takes locks from the inside out. Closing goes the other way, so two transactions could wait for each other, or miss each other's changes.

**So closing takes the run alone.** If a transaction finds that it has to close an open container, it rolls back and begins again with `LockRun`. M3 does the same for a cancel. A failure with nothing open beside it needs no second try.

| 120 runs in a storm | Result |
| --- | --- |
| With `LockRun`, 7 times | Nothing left open |
| Without it, twice | One and three steps left open in closed scopes |

**A timer** takes the scope of its step first and then the step. A scope that fails holds that lock while it closes its timers. Nothing is open inside a container that waits for a timer, so this cannot collide with going up.

**The reaper** still locks steps before the run, so the deadlocks known from M3 remain. There were 26 to 44 in each storm, and all recovered. Without the reaper there were none. When it has to close something, its whole transaction begins again too.

## The clock

A third loop in `core/upkeep`, because the other loop there has different needs:

| | Lost steps | Clock |
| --- | --- | --- |
| Looks every | 5 seconds | 1 second, and at once again while there is work |
| After a break | Waits 30 seconds, because every heartbeat is old | Goes on at once. A due timer is due, however long the database was away |
| Grace for a time limit | 60 seconds, because a worker may still report it | None, because no worker watches a container |
| Transactions | One for all steps found | One for each timer or container |

- **One transaction for each** means that one run with a fault cannot hold up the others.
- **A timer fires up to 1 second late.** In a trial, waits of 0.3 seconds came 0.7 seconds late.
- **1,000 timers due at once** took 2.4 seconds.
- **Without `engine serve` no timer fires.** That is already the rule for lost steps.
- Several can run at once. The schedules of M5 can use the same loop.

After every commit, a run that is not over now has a step that is queued, running, **or waiting for a timer**. A watcher looked more than 9,000 times during the storms and found no exception.

## Events

One new type, and new values for two that exist:

| Type | When | `data` |
| --- | --- | --- |
| `step.waiting` | A container starts or goes on after a timer, a wait starts, a loop begins its delay | `path`, `for`: `children` or `timer`. Also `items` for a `foreach` that starts, and `until` for a timer |
| `step.canceled` | Also: stopped because something else failed | `path`, `reason`: `scope_failed` for a step of that scope, `scope_closed` for one inside a closed container |
| `step.skipped` | Two more reasons | `no_match` for a `switch`, `scope_closed` as above |

- A container or a wait ends with `step.succeeded` or `step.failed`, with `attempt` 0, because it has none.
- **Which case a `switch` chose** is in the path of its `scope.opened`.
- What is closed inside a container is sorted by path, steps first and then scopes, as for a cancel.
- `scope.opened` comes for all items first. Then each scope queues its steps.

### The exact sequences

These came out of the throwaway engine, and become tests. The path follows the type. In brackets is what the event waits for, its code or its reason. All of them begin with `run.created`, `scope.opened`, which is left out here.

**`w` waits, then `b`**

```
step.waiting w (timer), step.succeeded w, step.queued b, step.claimed b, step.succeeded b,
scope.succeeded, run.succeeded
```

**`s` is a `switch` whose case `one` is true, with step `x`**

```
step.waiting s (children), scope.opened s/one, step.queued s/one/x, step.claimed s/one/x,
step.succeeded s/one/x, scope.succeeded s/one, step.succeeded s, scope.succeeded, run.succeeded
```

**No case is true, and there is no `default`. Then `b`**

```
step.skipped s (no_match), step.queued b, step.claimed b, step.succeeded b, scope.succeeded,
run.succeeded
```

**`f` is a `foreach` over 3 items with `concurrency: 2`. Item 1 ends first**

```
step.waiting f (children), scope.opened f[0], scope.opened f[1], step.queued f[0]/x,
step.queued f[1]/x, step.claimed f[0]/x, step.claimed f[1]/x, step.succeeded f[1]/x,
scope.succeeded f[1], scope.opened f[2], step.queued f[2]/x, step.claimed f[2]/x,
step.succeeded f[0]/x, scope.succeeded f[0], step.succeeded f[2]/x, scope.succeeded f[2],
step.succeeded f, scope.succeeded, run.succeeded
```

**`f` has `x` and then `y`, 4 items and `concurrency: 3`. `f[1]/x` fails while `f[0]/x` runs. After `f` comes `z`**

```
step.waiting f (children), scope.opened f[0], scope.opened f[1], scope.opened f[2],
step.queued f[0]/x, step.queued f[1]/x, step.queued f[2]/x, step.claimed f[0]/x,
step.claimed f[1]/x, step.failed f[1]/x (busy), step.skipped f[1]/y (scope_failed),
scope.failed f[1], step.failed f (busy), step.skipped f[0]/y (scope_closed),
step.skipped f[2]/x (scope_closed), step.skipped f[2]/y (scope_closed), scope.canceled f[0],
scope.canceled f[2], step.skipped z (scope_failed), step.succeeded f[0]/x, scope.failed
```

Then `run.failed`, or `on_failure` first, as in M3.

**The middle one of 3 items fails, with `on_item_error: continue`**

```
step.waiting f (children), scope.opened f[0], step.queued f[0]/x, step.claimed f[0]/x,
step.succeeded f[0]/x, scope.succeeded f[0], scope.opened f[1], step.queued f[1]/x,
step.claimed f[1]/x, step.failed f[1]/x (busy), scope.failed f[1], scope.opened f[2],
step.queued f[2]/x, step.claimed f[2]/x, step.succeeded f[2]/x, scope.succeeded f[2],
step.succeeded f, scope.succeeded, run.succeeded
```

**`l` is a `loop` with a `delay`. `until` is true after the second iteration**

```
step.waiting l (children), scope.opened l[0], step.queued l[0]/x, step.claimed l[0]/x,
step.succeeded l[0]/x, scope.succeeded l[0], step.waiting l (timer), step.waiting l (children),
scope.opened l[1], step.queued l[1]/x, step.claimed l[1]/x, step.succeeded l[1]/x,
scope.succeeded l[1], step.succeeded l, scope.succeeded, run.succeeded
```

**A loop runs out,** from the end of its last iteration, with `b` after it

```
fail:      scope.succeeded l[2], step.failed l (exhausted), step.skipped b (scope_failed),
           scope.failed, run.failed (exhausted)
continue:  scope.succeeded l[2], step.failed l (exhausted), step.queued b, step.claimed b,
           step.succeeded b, scope.succeeded, run.succeeded
```

**`n` fails beside `a`, a `foreach` whose step `a[0]/x` runs, and beside the wait `w`.** From the failure on

```
step.failed n (busy), step.canceled a (scope_failed), step.skipped a[0]/y (scope_closed),
step.skipped a[1]/x (scope_closed), step.skipped a[1]/y (scope_closed), scope.canceled a[0],
scope.canceled a[1], step.canceled w (scope_failed), step.succeeded a[0]/x, scope.failed,
run.failed (busy)
```

**`a` reaches its time limit while `a[0]/x` runs, with `on_error: continue`. Then `b`.** From the limit on

```
step.failed a (timeout), step.skipped a[0]/y (scope_closed), step.skipped a[1]/x (scope_closed),
step.skipped a[1]/y (scope_closed), scope.canceled a[0], scope.canceled a[1],
step.succeeded a[0]/x, step.queued b, step.claimed b, step.succeeded b, scope.succeeded,
run.succeeded
```

**A failure three deep,** in a `switch` in a `loop` in a `foreach`, while the same step of item 0 runs. After `a` comes `z`. From the failure on

```
step.failed a[1]/b[0]/c/yes/d (busy), scope.failed a[1]/b[0]/c/yes, step.failed a[1]/b[0]/c (busy),
scope.failed a[1]/b[0], step.failed a[1]/b (busy), scope.failed a[1], step.failed a (busy),
step.canceled a[0]/b (scope_closed), step.canceled a[0]/b[0]/c (scope_closed), scope.canceled a[0],
scope.canceled a[0]/b[0], scope.canceled a[0]/b[0]/c/yes, step.skipped z (scope_failed),
step.succeeded a[0]/b[0]/c/yes/d, scope.failed
```

**Cancelled while `a[0]/x` runs, with `b` after `a`.** From the cancel on

```
run.cancel_requested, step.canceled a, step.canceled a[0]/y, step.canceled a[1]/x,
step.canceled a[1]/y, step.canceled b, scope.canceled, scope.canceled a[0], scope.canceled a[1],
step.canceled a[0]/x, run.canceled
```

## What it costs

| | Measured, with one worker that needs no time for a step |
| --- | --- |
| `foreach` over 1,000 items with 2 steps each | 4.7 seconds, at most 8 ms for one result |
| The same, and every item fails | 4.3 seconds |
| The same with `concurrency: 1000` | 4.9 seconds, at most 0.18 for one result |
| 200 items that each read an output of 1 MiB | 2.0 seconds |
| Closing 100 items with 300 steps | 0.04 seconds |

**An output inside a container is stored more than once:** with the step, with its scope and with the container, and again for each further level. 4 MiB three deep is about 28 MiB. Pruning old runs removes it.

## The sessions

Three, in this order, each on its own branch and merged before the next.

| # | Builds | Done when |
| --- | --- | --- |
| 1 | The patch, `make generate` and the tests in its plan. Finding a step by its path, the names an expression reads, `vars` in expressions. `core/run` reads outputs only when they are needed, works through a list, and uses `FailuresInScope`. Still no new step type | Every statement passes its plan. M3's sequences and tests are unchanged. A test shows that a step's output is not read when nobody names it |
| 2 | `switch` and `wait`, and the clock in `core/upkeep`. Going up, closing with `LockRun`, results for closed scopes, the errors, and the time limits of containers. `unsupported` opens for the two, at any depth | The sequences of the two come out exactly, with a test that plays the worker. Success, failure and limits of both. A storm of nested ones, with two clocks, leaves nothing open |
| 3 | `foreach` and `loop`, `max_items`, the size of the output, and at most 100 scopes in one transaction. `unsupported` opens for them. The README | The rest of the sequences. The storm with all four. Real processes: 20 items, three deep with `kill -9`, waits. Then the whole "Done when" list of M4 |

- **The clock comes before `foreach` and `loop`,** because both need it to go on after 100 scopes.
- **`agent`, `approval`, `require_approval` and `concurrency` stay refused,** so the disk-cleanup example still cannot run.
- **No new dependency.**

### Tests for each type

| | Success | Failure | Limit |
| --- | --- | --- | --- |
| `switch` | A case, `default`, no match | A step of the branch, a wrong `when` | Its time limit |
| `foreach` | 3 items, none, in the right order | An item, with both values of `on_item_error`, a wrong `items` | `max_items`, `concurrency`, 4 MiB, its time limit |
| `loop` | `until`, no `until`, with and without `delay` | An iteration, a wrong `until` | `max_iterations` with both values of `on_exhausted`, its time limit, also during the delay |
| `wait` | `for`, `until`, a time in the past | An `until` that is no timestamp | It has no time limit. A failure beside it, and a cancel |

## Chosen and rejected

| Topic | Chosen | Rejected, and why |
| --- | --- | --- |
| Closing a container | All at once. Running steps report to the nearest open scope | Letting each scope inside run dry: every scope would need a mark that it is being closed, and there is no column for one |
| Lock for closing | `LockRun`, after beginning again | Locks from the outside in: it left steps open |
| | | `LockRun` for every result: parallel branches would wait for each other |
| What is inside | By how the path begins | Following the scopes down one by one: more statements for the same rows |
| Due timers | A list without locks, then one transaction for each | `FOR UPDATE SKIP LOCKED` as today: it locks the step before the run, and one bad run would hold up the others |
| Time limits of containers | A statement of their own | `ExpireOverdueSteps` for both: 60 seconds late for no reason |
| Outputs | Read when an expression names them | Reading them with the list of steps: 10.9 instead of 0.6 seconds |
| Long loops | At most 100 scopes in one transaction | A limit on `max_iterations`: it would refuse loops that wait between iterations and do no harm |

## Left for later

- **M5:** the clock can also start the schedules.
- **M6:** a gated step inside a closed container ends as `canceled`, but its row in `approvals` stays open. It must be closed as well.
- **M7:** an agent's scope is `triage`, so what is inside begins with `triage/`, as for a `switch`.
- **The reaper** still follows up on all lost steps in one transaction, because `ReapLostSteps` takes them all at once.
