# Triggers

Design note for M5, as of 30 December 2026: schedules, webhooks and the limit on runs at once. The owner approved it on 31 December 2026, together with the changes to `spec/` in [m5-triggers.patch](m5-triggers.patch). The patch is applied and all three sessions of the build are done: see the reports on [the limit](../status/m5-limit.md), on [schedules](../status/m5-schedules.md) and on [webhooks](../status/m5-webhooks.md).

## In short

- A run that finds the limit reached is stored as queued, skipped or failed. When a run ends, whoever ended it starts the next one, **in a transaction of its own**. In the same transaction, two reapers deadlocked every time I tried it.
- The workflow's lock always comes first, so nobody who holds a run waits for a workflow. In the trials it was never part of a deadlock.
- The clock starts each slot in its own transaction, so a long outage needs no huge one. The place where it stopped is in the database.
- `engine serve` receives webhooks if it is given an address. They have their own database connections, so a flood of calls cannot keep heartbeats waiting.
- **Finding 3 is worse than it was reported.** It needs no unusual schema: with a plain `"type": "integer"`, one call could keep a processor busy for half an hour. The check of the input now has a limit on work.
- The SQL needs four new statements and five changed ones. No table changes, so there is no migration.
- I tried it with a throwaway engine on Postgres 16.16. Every item on M5's "Done when" list worked, also with `kill -9`.

## The owner's decisions

On 31 December 2026 the owner approved all 17 as proposed. The links lead to the reasons.

| # | Question | Approved |
| --- | --- | --- |
| 1 | May `queries.sql`, `db_test.py` and four descriptions in the workflow schema change as in the patch? | Yes. See [the SQL](#what-the-sql-cannot-do-yet) |
| 2 | The task says that the next run starts when one ends. In the same transaction? | No, in its own, right after. If the process dies in between, the clock does it within a second. See [locks](#locks) |
| 3 | Which limit counts, and may a new run overtake those that wait? | The limit of the current version, for the runs of all versions. No overtaking: a waiting run counts as if it had its place already. The queue of a workflow that is switched off waits until it is on again |
| 4 | `on_limit: fail`: does it ping, and does `on_failure` run? | It pings like any failed run. `on_failure` does not run, because no step has. `skip` is the quiet choice |
| 5 | Where does the engine's own `catch_up` come from before M6? | `PATCHBAY_CATCH_UP`, read by `engine serve`: a number, `none` or `unlimited`. 10 if not set |
| 6 | When is a slot missed? The clock is always a little late, and `none` must not drop every run. | When it is more than a minute late. This matters only for `none`. See [catch-up](#catch-up) |
| 7 | Should `unlimited` have a limit after all? | No. A year of minutes would give 525,600 runs, as it says |
| 8 | Where does `engine serve` listen? | On `PATCHBAY_LISTEN`, such as `127.0.0.1:8080`. Not set: nowhere, and it says so. Paths begin with `/webhooks`, so that they never clash with the API of M8. HTTP only: TLS belongs to a proxy in front |
| 9 | How large and how slow may a call be? | 1 MiB, 10 seconds to arrive, 50 calls at once. See [the limits](#limits) |
| 10 | What becomes the run's input? | The body, which must be a JSON object. For `GET`, the query, with every value as a text. The trigger's own `input` wins over both. Headers cannot be read |
| 11 | Which type of credential holds the secret? | A new one that belongs to the engine, `engine.webhook_secret`, with one field, `secret`, of at least 16 characters. For `hmac_sha256` and `bearer` |
| 12 | What does a signature look like, and in which header? | See [who may call](#who-may-call). `hmac_sha256` with `GET` is refused on saving: there is no body to sign, so anyone could change the query |
| 13 | A trigger has a `dedupe_header`, and a call comes without it? | Refused with 400. Otherwise a repeat could start a second run without anyone noticing |
| 14 | What does `wait` do when a run takes long? | After 30 seconds it answers 202 with the run's id, as `ack` does. The run goes on. A failed run gives 500 with its error code, never the message |
| 15 | What may a rejected call log? | The workflow, the trigger, the reason and a count. Nothing from the call itself. At most one event a minute for each trigger and reason. See [rejected calls](#rejected-calls) |
| 16 | A trigger's input does not match the workflow's schema? | A webhook answers 400 and starts nothing. A schedule is refused on saving. If it happens later all the same, the slot gives a failed run and a ping |
| 17 | How is the work of checking an input limited? | By counting it, with the limit that expressions have. Numbers of more than 400 characters, or too close to zero for 64 bits, are refused. See [finding 3](#finding-3-the-check-of-the-input) |

## What the SQL cannot do yet

Each "Done when" item, held against `spec/db/queries.sql`:

| Done when | What is there | What is missing |
| --- | --- | --- |
| Two clocks start one run per slot | `DueSchedules`, `AdvanceSchedule`, and `CreateRun` with a dedupe key | `DueSchedules` locks the trigger before the workflow, and a save does the opposite. [The M1 note](m1-saving.md#left-for-later) saw them deadlock. Now it takes no lock, and **`LockSchedule`** does, after `LockWorkflow` |
| 30 missed slots: 10, 1, 0 and 30 runs, and the log names the skipped ones | `AppendEvent` | `AdvanceSchedule` would note a skipped slot as the last one that ran |
| No `catch_up`: the engine's setting | Nothing needed: it is not in the SQL | |
| Clock changes, both ways | `core/internal/cron` | A list of slots. See [catch-up](#catch-up) |
| A bad signature is rejected and logged, a repeated id starts one run | `FindWebhook`, `GetCredential`, `CreateRun` | The id of the first run, for the answer: **`FindRun`**. The output, for those that wait: **`FinishedRuns`** |
| Limit 1: queued, skipped or failed | `LockWorkflow`, `CountRunningRuns`, `NextQueuedRun`, `StartQueuedRun` | `CreateRun` gives a failed run no error and no `finished_at`. `CountRunningRuns` does not count those that wait. `FinishRun` cannot end a queued run. Nothing finds a queue that was left behind: **`QueuesWithRoom`** |
| The slot, and when the run started | `scheduled_for`, `started_at` | Nothing |

`trigger.type` needs no SQL. A run keeps its version, so the type is that of the trigger with this id in that definition.

## The limit on runs at once

A start reads and checks everything first, without a lock. Then, in one transaction:

1. `LockWorkflow`, and `GetWorkflow` again. If another version is current by now, it begins again.
2. `CountRunningRuns`. The limit is reached when running and queued runs together reach it.
3. `CreateRun` with the status this gives. A key that is taken gives no row, and `FindRun` says which run has it.
4. A running one opens its scope, as today.

| `on_limit` | Stored as | Afterwards |
| --- | --- | --- |
| `queue` | `queued`, without a scope or a step | Starts by priority, then by age, with the version it was made with |
| `skip` | `skipped`, over at once | A repeated delivery id still finds it, and starts nothing |
| `fail` | `failed`, with the code `concurrency_limit`, over at once | A ping |

**Starting the next one.** After a transaction that ended a run, by a result, a cancel or the reaper, the same process calls `StartNext`: `LockWorkflow`, count, `NextQueuedRun`, `StartQueuedRun`, and then as for any start. It goes on while there is room. An error here does not touch the result, which is stored already. It gives up after 10 seconds and leaves the rest to the clock, so that it does not keep a worker for long.

**The clock looks every second** for queues that have room, with `QueuesWithRoom`. It finds what nobody else does:

- The process died between the two transactions.
- A save raised the limit or took it away, so no run ended.
- A cancel held the queued run just then and was rolled back.

**Cancelling a queued run** is `RequestCancel` and `FinishRun` in one transaction, under `LockRun`. It has no `started_at`. If it is started at the same moment, one of the two waits: either it never starts, or it is cancelled as a running one.

**`engine run`** prints the id of a queued run as usual, and says on standard error that it waits. For a skipped or failed one it ends with an error that names the limit.

## Schedules

A fourth loop in `core/upkeep`, every second, for queues and schedules. It is apart from the timers, so that a long catch-up delays no `wait`, and the other way round.

1. `DueSchedules` lists what is due, without a lock.
2. Each schedule gets **one transaction for its oldest slots**, and then the next one has its turn. While there is more to do, the loop looks again at once.
3. In the transaction: `LockWorkflow`, `GetWorkflow`, `LockSchedule`. If another clock was faster, or a save changed the trigger, it does nothing.
4. The run gets the lane `timed`, its slot in `scheduled_for`, and the key `sched:<workflow>:<trigger>:<slot in UTC>`.
5. `AdvanceSchedule` to the next slot.

### Catch-up

Of the slots that are due, the newest N are run, the oldest of them first. The rest is skipped.

- **For `none`,** the newest slot is still run if it is less than a minute old. Otherwise `none` would never run anything, or would lose a run whenever the engine restarts. So a schedule for every minute runs once when the engine comes back.
- **The first transaction skips the old slots and starts the first run.** After that at most N - 1 are left, so a slot that comes due meanwhile pushes none out. No column has to remember the decision.
- **Skipped slots** are listed in `trigger.slots_skipped`, at most 1,000 in one event and one transaction.
- **A crash in between** loses nothing: `next_fire_at` says where to go on.

| | Measured |
| --- | --- |
| 300 missed minutes, `unlimited`, two `engine serve` killed with `kill -9` on the way | Every slot has one run |
| A year of minutes, `catch_up: 10` | 535 transactions in 29 seconds. 10 runs, and 2.3 MB of events |
| Listing the slots of that year | 0.15 seconds with a function for whole days. `cron.Next` needs 0.23 ms for each, so 2 minutes |

**With a limit, the oldest slot wins.** With `limit: 1`, `on_limit: skip` and `catch_up: 10`, the first of the 10 slots runs and the others are skipped as runs. `catch_up: 1`, as in the disk-cleanup example, avoids this.

## Webhooks

The address of the example is `POST http://<listen>/webhooks/hooks/disk-alert`.

1. `FindWebhook`, then the current definition. No such route, or switched off: 404.
2. The secret, and for `bearer` the check of it, before the body is read.
3. The body, and for `hmac_sha256` the check of the signature.
4. The delivery id, then the input.
5. The start, as above. **If another version is current by then, everything begins again from 1,** so nobody gets in by a check that was just removed.

### Who may call

| `auth` | Header, if none is given | What it must hold |
| --- | --- | --- |
| `bearer` | `Authorization` | `Bearer <secret>`. In a header of your own choice, the secret alone |
| `hmac_sha256` | `X-Hub-Signature-256` | HMAC-SHA256 of the body in hex, with or without `sha256=` in front. This is what GitHub sends |
| `none` | | |

The secret is read again for each call, so a new one is used at once. It is compared in constant time. If it is missing, has the wrong type or cannot be decrypted, the call gets 503 and not 401: the fault is ours.

**What this does not do:**

- **A signed call that someone has recorded can be sent again,** with another delivery id, because the signature covers the body only. TLS prevents the recording.
- **Signatures with a time in them,** as Stripe and Slack send them, are not understood.

### Answers

| Case | Answer |
| --- | --- |
| Started, queued, skipped, or failed by the limit | 202 with `{"run": "<id>", "status": "queued"}` |
| A repeated delivery id | 200 with the same for the first run, and its status now |
| `wait`, and the run has succeeded | 200 with the output |
| `wait`, and it has failed or was cancelled | 500 with `run`, `status` and `error`, the code |
| `wait`, after 30 seconds, when the engine stops, or with 100 calls waiting already | As for `ack` |
| Wrong token or signature | 401 |
| No delivery id, no JSON object, or input that does not fit | 400. For the input, with the first 20 problems |
| Body too large | 413 |
| 50 calls at once already, no database, a bad credential, or a workflow that this engine cannot run yet | 503 |

One query every 0.2 seconds asks for all the runs that calls wait for. No call holds a connection.

### Limits

| | |
| --- | --- |
| Body | 1 MiB |
| Headers | 16 KiB, within 5 seconds |
| The whole call | 10 seconds to arrive, 10 for the database |
| Calls that are read or stored at once | 50, so at most 50 MiB. The next one gets 503 |
| Calls that wait for a run | 100 |
| Delivery id | 200 characters, printable ASCII |
| Database connections | 10 of its own, apart from the worker's |

- **There is no limit on calls per minute.** With `auth: none`, anyone who reaches the address can start runs. The workflow's `concurrency` and the proxy are what limits them.
- **A large input costs time at every step,** because each transaction reads it: 50 steps took 0.13 seconds with a small one, and 2.4 with 1 MiB.
- **A delivery id is remembered as long as its run is kept.** M10 prunes runs, so it must keep them longer than senders repeat.

### Rejected calls

- **An event `webhook.rejected`** with `workflow_id`, `trigger_id`, `reason` and `count`. The first call of its kind gives one at once. After that, one a minute says how many there were. The log is kept forever, and anyone can call.
- **The same as a line** in the output of `engine serve`. For a fault of ours it also says what is wrong, such as `there is no credential "alert_hook_secret"`.
- **Never:** the body, the query, a header, the address of the caller, or the message about the input, which can quote it.
- **Calls to unknown addresses** leave nothing behind.

The reasons are `bad_token`, `bad_signature`, `bad_credential`, `no_delivery_id`, `too_large`, `not_read`, `bad_input` and `cannot_start`.

## Input that does not fit

| | On saving | When it happens |
| --- | --- | --- |
| Schedule | The trigger's `input` and the defaults are all there is. So the check runs on saving, and the definition is refused: `trigger nightly: input: "host" is missing` | A definition that was saved before this check, or uses `agent` or `approval`: a run that is failed from the start, with the code `bad_input` or `cannot_start`, and a ping. The slot counts as handled |
| Webhook | Cannot be known | 400, and `webhook.rejected`. No run |

A schedule has nobody to answer to, so it leaves a run that people can see. A webhook has a caller.

### Finding 3: the check of the input

The review found a schema that doubles the work with each part. There is a simpler way, with any schema that has a number in it. The validator turns every number into an exact fraction:

| Input for a list of integers | Today |
| --- | --- |
| `1e-1000000`, 11 characters | 23 ms |
| Ten of them | 228 ms. A body of 1 MiB has room for 87,000, which is over 30 minutes |
| One number of 1 MB | 1.6 seconds |

Today this happens while the workflow is locked. Three changes:

1. **The check comes before the transaction,** so nobody waits for it.
2. **Such numbers are refused** before the schema is looked at.
3. **The check counts its work** and stops at 50 million units, the limit of an expression. The validator has no way to stop it, but it calls a function on every part of a schema before it goes deeper. The engine puts the counter there, about 100 lines. A check that stops gives `checking it takes too much work`.

| | Today | With the count |
| --- | --- | --- |
| The schema of the review, with 21 parts | 3.2 seconds | 0.2 |
| The same with 40 parts | Would take weeks | 0.2 |
| A pattern such as `((a?){30}){30}b` on 1 MiB of text | Not tried | At once |
| 45,000 small objects in 1 MiB | 55 ms | 57 ms, 40% of the limit |
| 150,000 numbers in 1 MiB | 97 ms | 97 ms, 33% |
| 524,000 numbers of one digit | 0.3 seconds | **Refused,** though it would have passed |

It needs no new dependency. The build must also fix how `checkStorable` notes its place: a list nested 9,000 deep takes 0.4 seconds, only for copying paths.

## Locks

**The order is: workflow, trigger, run, scope, step.** Scopes go from the inside out.

| Transaction | Takes, in this order |
| --- | --- |
| Start: by a person or a webhook | Workflow. The run is new, so nobody else can wait for it |
| Start of the next queued run | Workflow, then that run. If someone holds it, it is passed over and not waited for |
| A slot of a schedule | Workflow, trigger. The run is new |
| Save | Workflow, triggers |
| A result, also one that ends the run | Run (shared), scopes, steps. **Then a new transaction** for the next run |
| Cancel | Run (alone), steps, scopes. **Then a new transaction** for the next run |
| Timers and time limits | Run, scope, step, as in M4. Then the same |
| Reaper | Steps, then their runs, as in M3. Then the same, for each run that ended |

So whoever holds a run never asks for a workflow, and whoever holds a workflow never waits for a run. No circle can go through the workflow's lock. The deadlock between a clock and a save is gone too.

**In the same transaction it is different.** The reaper handles lost steps of several runs at once. If it ends runs of two workflows, it holds both workflows, in the order of the runs. A second reaper can hold them the other way round. The end of every run would also wait for whoever has the workflow, and a run that cannot start would undo the result of another one.

### What I tried

**Two reapers,** each with the last steps of two runs, in two workflows with a limit:

| Next run starts | Deadlocks |
| --- | --- |
| In the same transaction | In 6 of 6 tries, on the workflow's lock |
| In its own | In 0 of 5 |

In the storm below, the same transaction did not deadlock on that lock in the three runs where I counted it. It takes two reapers that meet in the wrong order, so a storm alone would not have shown it.

**A storm:** 3 workflows with limits that change all the time, runs with a `foreach`, 8 workers, 2 reapers that take steps from live workers, 2 clocks for timers, 2 for schedules and queues, starts, cancels and saves. Before each statement there was a random pause, and one in 50 was 20 times as long. On the busy machine, 12 loops kept its 4 processors occupied.

| Longest pause before a statement | Machine | Reapers | Runs | Deadlocks | With the workflow's lock |
| --- | --- | --- | --- | --- | --- |
| None | Idle | Yes | 298 | 6 | 0 |
| None | Idle | No | 298 | 0 | 0 |
| 20 ms, some 0.4 s | Idle | Yes | 34 | 1 | 0 |
| 60 ms, some 1.2 s | Idle | Yes | 24 | 1 | 0 |
| 60 ms, some 1.2 s | Idle | No | 24 | 0 | 0 |
| 2 ms, some 40 ms | Busy | Yes | 27 | 1 | 0 |
| None | Busy | No | 34 | 0 | 0 |

- **All of the roughly 25 storms with its own transaction ended well:** nothing open, one run for each slot, and never more than 2 runs of a workflow at once, by the log and by up to 17,000 looks. The limits changed between 1 and 2 all the time, so 2 is what could be checked.
- **The table has the last ones,** where I counted the workflow's lock separately. The worst ones came before: 15 deadlocks with 61 runs on a busy machine, and one report or cancel took 7.4 seconds. All of them recovered.
- **The deadlocks that are left** need the reaper, and are known since M3. Without it there was none in any storm.
- **Pauses of more than a second matter:** Postgres looks for a deadlock after one second. This is what "After M4" in [STATUS.md](../STATUS.md) was about.

## Events

| Type | When | `data` |
| --- | --- | --- |
| `run.created` | As today. The one who did it can now be `trigger`, with its id | Also `status`, and `scheduled_for` for a slot |
| `run.started` | A queued run starts. Not for one that runs at once, so the sequences of M3 and M4 stay | |
| `run.skipped` | The limit dropped it | `limit` |
| `run.failed` | Also: the limit failed it, or a schedule could not start it | `code`: `concurrency_limit`, `bad_input` or `cannot_start`. `failed_step` is null |
| `trigger.slots_skipped` | Slots are not run | `workflow_id`, `trigger_id`, `count`, `slots`, `reason`: `catch_up`, or `has_run` if the slot has a run already |
| `webhook.rejected` | A call was refused | `workflow_id`, `trigger_id`, `reason`, `count` |

The last two have no `run_id`. The three new codes are reserved in the `sdk`.

These sequences came out of the throwaway engine, and become tests:

```
queued, then started:   run.created, run.started, scope.opened, step.queued a, ...
queued, then cancelled: run.created, run.cancel_requested, run.canceled
skip:                   run.created, run.skipped
fail:                   run.created, run.failed (concurrency_limit)
```

## The sessions

Three, in this order, each on its own branch and merged before the next.

| # | Builds | Done when |
| --- | --- | --- |
| 1 | The patch, `make generate` and the tests in its plan. The limit on runs, the queue, `StartNext` and the loop for it. Cancelling a queued run. The check of the input before the transaction, with its limits. `concurrency` is no longer refused | Every statement passes its plan. Limit 1 with all three values. The sequences above. The storm without schedules, with pauses and on a busy machine: no deadlock with the workflow's lock. The inputs of finding 3 stop in under a second |
| 2 | Schedules: the clock, catch-up, `PATCHBAY_CATCH_UP`, the list of slots, `trigger.type`, the check on saving, runs that are failed from the start | The first four items of M5's list, and the last. Real processes killed during a catch-up. The storm with schedules and saves |
| 3 | `core/webhook`, `engine.webhook_secret`, `PATCHBAY_LISTEN`, the answers, `wait`, rejected calls, stopping. The README | The webhook item of M5's list. A flood of calls while steps run loses no worker. A test finds no secret in an event, a run or the output. Then the whole "Done when" list of M5 |

- **Session 1 comes first,** because schedules and webhooks both start runs, and both need the limit and the check.
- **The disk-cleanup example still cannot run,** because of `agent` and `approval`. Each slot of its schedule gives a failed run and a ping. Its webhook answers 503.
- **No new dependency.**

## Chosen and rejected

| Topic | Chosen | Rejected, and why |
| --- | --- | --- |
| Starting the next run | Right after the end, in its own transaction, and the clock for what is left | In the same transaction: it deadlocks |
| | | Only the clock: a queue of short runs would lose up to a second for each |
| Two clocks | Both work, and `LockSchedule` says who was first | `TryClockLock`: it ends with each transaction, so it would not cover a catch-up |
| Order of clock and save | Both take the workflow first | Trying again after a deadlock, as the M1 note has it: not needed any more |
| Remembering what to catch up | Not needed: the first transaction skips and starts | A new column, which would need a migration |
| Limit on checking the input | Counting | A time limit: the check could not be stopped and would go on using a processor |
| | | Refusing schemas whose parts refer to each other: many useful ones do, and plain numbers are enough for the problem |
| Input of a webhook | The body itself | An object with `body`, `headers` and `query`: the workflow's schema could no longer describe what a person enters for `engine run` |
| A bad slot | A failed run | Only an event: nobody would see it |
| Rejected calls | One event a minute | One for each call: strangers could fill a log that is never pruned |

## Left for later

- **M6:** `PATCHBAY_CATCH_UP` and `PATCHBAY_LISTEN` move into the config file. The limits of webhooks could, too.
- **M7:** the check of an agent's answer against `output_schema` needs the same limit on work.
- **M8:** the API can use the same listener. It also needs a way to switch a workflow off, and must say what happens to missed slots then.
- **M8:** after a `wait` of 30 seconds, a caller cannot ask for the result later.
- **M10:** delivery ids are gone when their runs are pruned.
- **A very long queue is slow:** with 100,000 queued runs, starting the next one takes 71 ms, with 10,000 it takes 11. An index would help, and needs a migration.
