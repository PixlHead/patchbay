# Approvals, policy and the config file

Design note for M6, as of 1 January 2027: who has to be asked before a step runs, how the answer gets to the step, and the one file that holds the engine's settings. The owner approved it on 1 January 2027, together with the changes to `spec/` in [m6-approvals.patch](m6-approvals.patch). Sessions 1 and 2 are built: [the config file and the policy](../status/m6-config.md), and [asking and answering](../status/m6-approvals.md). Session 3 is not.

## In short

- **The policy is a short list:** a capability, and whether it needs approval `always` or only when an agent uses it. A capability that is not in the list has no rule, so `{}` still means "no rule".
- **One JSON file holds the settings:** policy, pings, defaults and the address for webhooks. It has no secrets. It replaces three environment variables.
- **The policy in force is the one in the database.** `engine policy apply` puts the file's there. `engine serve` refuses to start if the two differ.
- **An answer takes the run for itself, as a cancel does.** In the order that `queries.sql` has today, 96 to 100 of 100 answers deadlocked with a cancel at the same moment. With the run first, none did.
- **A remembered approval belongs to one tool of one agent in one run.** The approval itself is the memory, so there is no second table.
- **Today's tables do not keep D7.** The input of a waiting step is fixed, but its node, the message and the deadline could still be changed. Migration `002` closes that.
- I tried it with a throwaway engine on Postgres 16.16. [What I tried](#what-i-tried) has the results, and [the status report](../status/m6-design.md#not-tried) what I did not try.

## The owner's decisions

Decided before this note: a remembered approval lasts for the rest of that run, and it covers agents' tools only, not a gated step repeated in a `foreach`.

On 1 January 2027 the owner approved all 19, with one addition to number 10. The links lead to the reasons.

| # | Question | Approved |
| --- | --- | --- |
| 1 | May `spec/` change as in the patch? It has migration `002`, `queries.sql`, a schema and an example for the config file, the two check scripts, and two descriptions in the workflow schema | Yes. See [the SQL](#what-the-sql-cannot-do-yet) |
| 2 | Which format has the config file, and how is it found? | JSON, like the definitions, and checked against a schema. `PATCHBAY_CONFIG_FILE` names it. YAML would need a new dependency. See [the file](#the-config-file) |
| 3 | What happens to `PATCHBAY_CATCH_UP`, `PATCHBAY_LISTEN` and `PATCHBAY_PING_CREDENTIAL`? | The file replaces them. `engine serve` refuses to start while one is still set, and says where it goes. Passwords and the key file stay in the environment |
| 4 | Do the limits of webhooks move into the file as well? | No. They were measured together, and nobody has needed others. A key can be added later |
| 5 | Which rules can a policy have? | `always` and `agents`, for each capability. No rule that forbids a node, and none for a single node or workflow. See [the policy](#the-policy) |
| 6 | Which rules apply if the owner writes none? | None, as today. The example file has a stricter set to start from |
| 7 | How does a policy come into force? | By a command, `engine policy apply`. See [changing it](#changing-the-policy) |
| 8 | Which policy does a run follow if it changes meanwhile? | The one it started with. A run that waited in a queue follows the one of its start, not of its creation |
| 9 | How long does a request wait? | 24 hours, or the policy's `approval_timeout`. An approval step's own `timeout` wins. The `timeout` of a gated node does not count the wait, but that of a container around it does |
| 10 | Who decides, as long as there is no login? | Always `admin`, made by the engine on first use. **Once there are users, each decision names the user who made it.** Until then the command cannot prove who types it. See [who decides](#who-decides) |
| 11 | Is an approved tool call remembered unless the approver says otherwise? | Yes, as D9 says. `--once` is the exception |
| 12 | An agent sits in a `foreach` with 10 items. Is that one agent or ten? | One. Otherwise "the rest of that run" would end with each item. See [remembered approvals](#remembered-approvals) |
| 13 | A node can be granted twice, under two names. Does approving one cover the other? | No. The name counts, because the two can have different fixed parameters |
| 14 | Other calls of the tool are waiting when it is approved for good. Are they released? | Yes, with an event for each. Otherwise a person answers again what was just answered |
| 15 | **The spec contradicts itself:** the schema says a tool with `require_approval` asks for "every call", and D9 says later calls do not ask | D9 wins, and the description changes |
| 16 | What does the ping show? | Workflow, run, step, node, capabilities, deadline and a link. **Not the input.** See [the ping](#the-ping) |
| 17 | Where does the link lead before there is a web app? | To `<web_url>/approvals/<id>`, which M9 has to build. Without `web_url` the ping has the command to type |
| 18 | Does a run that waits for approval count against the workflow's `concurrency`? | Yes. It is running. So one unanswered request can hold up a queue for 24 hours |
| 19 | How can the items about agents' tools be tested before M7? | M6 builds the function that M7 will call, and the tests play the agent. See [before M7](#agents-tools-before-m7) |

## What the SQL cannot do yet

Each "Done when" item, held against `spec/db/queries.sql` and the tables:

| Done when | What is there | What is missing |
| --- | --- | --- |
| A definition cannot weaken a gate | `policy_versions`, `runs.policy_version_id`, `approvals.by_policy` and `by_flow` | A run cannot read its own policy: **`GetPolicy`**, and `ReadRun` and `LockRun` must return which it is. `StartQueuedRun` keeps an old one |
| The worker gets what was shown, and a change in between fails | `HoldStepForApproval`, and a trigger that fixes the input | The node could be changed. A step could go back to `pending` and get another input there. The message, the details and the deadline could change too, and a denial could become an approval. **Two triggers in `002`**. Nothing reads a request back: **`ListPendingApprovals`**, **`GetApproval`** |
| Expiry fails the step with `timed_out` | `ExpireApprovals`, `RejectStep` | It locks approvals before their runs. **`DueApprovals`** lists them without a lock, and **`ExpireApproval`** takes one. `RejectStep` has a fixed message |
| A second call of the tool does not ask, another tool does | Nothing | **Three columns in `002`**, **`FindRememberedApproval`**, **`ListSameTool`** |
| A failed ping is retried, a sent one is not sent again | Everything, since M3. `notifications` has the kind and the column `approval_id` | Nothing |
| A disabled user cannot decide, and each decision records who made it | `DecideApproval` checks both | No statement makes a user: **`InsertFirstUser`**. A user who is disabled at the same moment still counted: **`LockUser`** |

Four more gaps, without an item of their own:

- **An approval step ends without its output.** The schema promises `decision`, `by`, `at` and `comment`, and `ReleaseApprovedStep` stores none. `FinishWaitingStep` can.
- **A closed container leaves its requests open.** [M4](m4-containers.md#left-for-later) left this. `CancelPendingApprovals` now closes each request whose step does not wait any more.
- **It returned nothing,** so no event could be written. [M3](m3-running.md#left-for-later) left this.
- **Requests of a run had no index.** Pruning runs and looking for a remembered answer both need one.

## The config file

```json
{
  "config_version": "v1alpha1",
  "policy": {
    "require_approval": {
      "external.delete": "always",
      "remote.exec": "agents"
    },
    "approval_timeout": "24h"
  },
  "notifier": {
    "credential": "ops_pings",
    "web_url": "https://patchbay.example.com"
  },
  "defaults": { "catch_up": 10, "restarts": 3 },
  "webhooks": { "listen": "127.0.0.1:8080" }
}
```

| Key | If left out | Replaces |
| --- | --- | --- |
| `config_version` | Refused | |
| `policy` | The file says nothing about it, and the one in the database counts | |
| `notifier.credential` | Without `notifier`, no pings are sent. They wait, as today | `PATCHBAY_PING_CREDENTIAL` |
| `notifier.web_url` | The ping names the command instead of a link | |
| `defaults.catch_up` | 10 (D16) | `PATCHBAY_CATCH_UP` |
| `defaults.restarts` | 3 (D13). 0 means that a lost step always fails | A constant |
| `webhooks.listen` | No webhooks are received | `PATCHBAY_LISTEN` |

- **Who reads it:** `engine serve` and `engine policy apply`. `engine worker` does not need it, because the policy is in the database and everything else belongs to `serve`.
- **Without the variable,** `serve` starts with the defaults. A name that leads to no file is an error.
- **An unknown key is an error.** A mistyped rule must not mean "no rule".
- **No secret can be in it,** only the name of a credential. An error never quotes a value, in case someone put a secret there all the same.
- **`defaults` and `policy` must be the same for every `serve`** of an installation. The engine can check that for the policy only. `listen` can differ.
- **What stays outside:** the database settings and `PATCHBAY_CREDENTIAL_KEY_FILE`, because they are or protect secrets, and `--lanes` and `--slots`, because they belong to one process.
- **M7** adds the profiles of model providers as a new key.

## The policy

| Rule for a capability | Node steps | Tools of agents |
| --- | --- | --- |
| `always` | Ask | Ask |
| `agents` | Run | Ask |
| None | Run | Run |

- **A step asks if any capability of its node has a rule that applies,** or if the flow says `require_approval: true`. The request stores which of the two it was, and the capabilities.
- **A flow cannot remove a gate.** Nothing in a definition is read when the policy is checked, only the node's name. `require_approval: false` is the same as leaving it out. The check is at the one place where a step is queued, so a step in a container, in `on_failure`, or started by a schedule or a webhook meets it too.
- **An approval step in front does not replace the gate.** The author's question and the policy's are two requests.
- **It trusts the manifest.** A node that hides a capability is not caught. Node modules are compiled in, so that is a matter of reviewing them (D5).
- **A policy that this build cannot read asks for every node that has a capability.** That can happen when a newer engine stored it.
- **Once a step is approved, later attempts do not ask again.** Neither a retry nor a lost worker does. The input is the same.

`{}` has no rule and the usual 24 hours. Version 1 is in every database, old runs point to it, and they keep running as they did.

Since M5, runs that a trigger starts may use every node. That stays so without a rule. With `always`, such a run waits like any other.

### Changing the policy

- **`engine policy apply`** checks the file and stores its policy as the next version, with the event `policy.changed`. If it is the same as the one in force, nothing happens.
- **`engine policy`** shows the one in force.
- **`engine serve` compares at the start,** and refuses if the file has another policy than the database. The error names the command. Without a `policy` in the file it compares nothing. An empty `policy` is compared, and means "no rules".

`serve` does not apply it by itself. With two hosts whose files differ, the last one to restart would win each time, and a gate could disappear without anyone asking for it.

The policy has to be in the database in any case: workers, webhooks and `engine run` all hold steps, and only `serve` reads the file.

## Asking

Where the engine queues a step today, it looks at the policy first. If it has to ask, one transaction does all of this:

1. The step becomes `waiting`, with its input resolved, the defaults filled in, and the names of its credentials. From here on it is fixed.
2. The request, with its deadline.
3. The ping.
4. The events `step.waiting` and `approval.requested`.

An approval step does the same without an input. Its `message` and `details` are resolved and stored with the request. The message may have 16 KiB. If it is a single expression that gives a number or an object, it becomes text.

**What is shown is the step's own input,** read from the step and not copied into the request. Two copies could differ.

**The engine cannot start `agent` steps before M7.** `approval` and `require_approval` are no longer refused.

## Deciding

| Command | What it does |
| --- | --- |
| `engine approvals list` | What is waiting, the most urgent first |
| `engine approvals show <id>` | Everything: the node, the full input, why it asks, until when |
| `engine approvals approve <id> [--once] [--comment <text>]` | |
| `engine approvals deny <id> [--comment <text>]` | |

- **`show` is not in the plan.** A list has no room for an input, and nobody should approve what they have not seen.
- **Control characters are shown as escapes,** also those that change the direction of writing. Otherwise an input that a model wrote could look like another one.
- **`--once` is refused** for anything but the call of a tool.
- **If several answers come at once,** the first one counts. The others are told `approval … is closed already: denied`.

What follows:

| Answer | Node step or tool call | Approval step |
| --- | --- | --- |
| Approved | Goes to the queue | Succeeds, with `{decision, by, at, comment}` as its output |
| Denied | Fails with `denied`, and is not retried | The same |
| No answer in time | Fails with `timed_out`, and is not retried | The same |

A failed step then does what every failed step does: `on_error` and `on_failure` apply.

**Expiry** is a part of the clock in `engine serve`, which looks every second. If no `serve` is running, the step stays waiting until there is one, but a late answer is refused all the same. What counts is when the answer was given: one that came in time and then had to wait for a lock is stored.

### Who decides

- **No user exists today,** and a decision must name one. The engine makes `admin` the first time that someone decides, with the event `user.created`. M8 gives that user a password.
- **Until M8 it is always `admin`.** The command has no option for another name, because there is no other user.
- **Once there are users,** the approver is the user who is signed in: in the request (`decided_by`), in the event, in the output of an approval step, and in the error of a denied one. The tables have a place for it already, so M8 needs no migration for this. It must also say how the command knows its user.
- **The command cannot prove who types it.** Whoever has the password of `wf_engine` can decide as `admin`. So each `approval.decided` has `via: command`, and M8's login will have another value.
- **A disabled user cannot decide,** also not when they are disabled at the same moment. There is no command to disable one before M8, so the test does it in SQL.
- **The comment** is stored with the request and, for a denial, in the error of the step. It is never in an event, because the log is kept forever.

## Remembered approvals

An approval of a tool call is remembered if it has the flag `remember`. The key has three parts:

| Part | Example | So it does not cover |
| --- | --- | --- |
| The run | | Another run of the same workflow |
| The agent's path in the definition, **without numbers** | `check_hosts/triage` for `check_hosts[3]/triage` | Another agent in the same run |
| The name of the tool | `run_command` | Another tool, also one with the same node |

- **The parameters are not part of it.** Whoever approves `run_command` for good approves every command that this agent runs on any host, until the run ends. `show` and the answer of `approve` must say this clearly. `--once` is for everything else.
- **It ends with the run,** because the key has the run in it. Taking it back earlier is not possible, other than by cancelling the run.
- **A denial is not remembered.** The next call asks again.
- **It applies to a gate of the policy and to one of the flow alike.**
- **A call that did not ask** has the id of the approval that covers it in its `step.queued`, so the log says who allowed it.

A gated step in a `foreach` asks for each item, as the owner decided. Three items gave three requests.

### Agents' tools before M7

M6 cannot run an agent, but it can build everything between "the model wants to call a tool" and "the call is in the queue":

- **M6 builds one function** that takes the agent's scope, the tool and its parameters, and either queues the call or asks. M7 calls it for each call that a model makes.
- **The test plays the agent.** It stores the agent's scope itself and then calls the function, against a real Postgres. M3's tests played the worker in the same way. My trials did this, so it works.
- **What it shows:** the whole item "a second call of an approved tool does not ask again, and a call of a different tool does", and the policy on tool calls.
- **What it cannot show:** that a real agent uses this function for each call, and goes on after the answer. M7 has to prove that with its fake provider. Its plan has "Gates on tool calls" on the list already.

## The ping

```
**`disk_cleanup` needs your approval**
Run: `01a2…`
Step: `check_hosts[3]/cleanup`, node `ssh.exec` (remote.exec, net.outbound)
Until: 2027-01-02 14:03 UTC
https://patchbay.example.com/approvals/01a2…
```

- **The input is not in it.** It would go to an outside service and stay there, it can hold what nobody meant to publish, and Discord cuts at 2,000 characters. A command with its end cut off is worse than none.
- **For an approval step** it has the first 300 characters of the message, because its author wrote that for the approver. The author can put anything into it, so the README must say where it goes.
- **Without `web_url`** the last line is `engine approvals show 01a2…`.
- **Sending** is what M3 built. A ping that fails is tried again, a sent one is not sent again in normal running, and both have tests. M6 adds one of each for this kind.

## Locks

**The order stays: workflow, trigger, run, scope, step.** An approval has no place in it. Whoever answers one holds its run alone, and everyone else who closes one holds the run at least shared. So an answer never meets another transaction at the same approval.

| Transaction | Takes, in this order |
| --- | --- |
| Ask | Run (shared), scope, step. The request is new |
| Decide | Run (alone), the user (shared), the approval, the step, its scope |
| Expiry | Run (alone), scope, approval, step |
| A step fails beside a waiting one, or a container is closed | Run, scope, steps, then their approvals |
| Cancel | Run (alone), steps, approvals, scopes |

### What I tried

**An answer against something else at the same moment,** 100 pairs each, with up to 3 ms before each statement. I ran it three times:

| The answer begins with | Deadlocks with a cancel | Deadlocks with a step that fails beside it |
| --- | --- | --- |
| The approval, as in `queries.sql` today | 97, 100, 96 | 29, 30, 43 |
| The run, shared with others | 0, 0, 0 | 59, 58, 49 |
| **The run, alone** | **0, 0, 0** | **0, 0, 0** |

**Two people at once:** 200 requests, each with 4 answers at the same moment from two users, half yes and half no. 200 counted and 600 were refused. Every request had one event, the event named the right user, and the step did what the answer said. With real processes, `approve` against `deny` 20 times: one of the two counted each time.

| Other races | Without | With the design |
| --- | --- | --- |
| A tool is approved for good while the agent makes the next call, 60 runs, twice | 16 and 27 asked again, with the run shared | 0 and 0, with the run alone |
| A user is disabled while their answer waits for a lock | The answer counted, though the disabling was stored first | `LockUser`: the disabling waits until the answer is stored |
| The deadline passes while the answer waits | | The answer counts, and the clock finds nothing to do |

**Changing what was shown,** as `wf_engine`:

| Attempt | Today | With `002` |
| --- | --- | --- |
| Another input while the step waits | Refused | Refused |
| Another node | **Done** | Refused |
| Back to `pending`, then another input | **Done** | Refused |
| Another message, a later deadline | **Done** | Refused |
| A denial becomes an approval, another time of the decision | **Done** | Refused |

**Storms:** runs with gated steps, approval steps, a `foreach`, a `switch`, timers and `on_failure`, with 8 workers, 3 people who answer, 2 clocks, short deadlines, cancels and failures:

| | Storms | Deadlocks in each |
| --- | --- | --- |
| With a reaper that takes steps from live workers | 8 | 0, 3, 2, 4, 2, 5, 1, 3 |
| Without it | 8 | 0 in all |

- **In all 16** nothing was left open, no step ran without a yes or after a no, each request had one ending and one ping, and no request ever disagreed with its step, in any of the looks while the storm went on.
- **Before these,** one of 12 storms was reported as failed. By chance nobody said no in it, and the test wants to have seen every answer. I saw no other reason, but had not kept its whole output, so I ran these 16 and kept theirs.
- **The deadlocks that are left** need the reaper, are known since M3, and were all solved by trying again.

**Killed processes:** two `engine serve` were killed with `kill -9` while two runs waited. One was approved while nothing ran, and the deadline of the other passed. After a restart both were over within 0.1 seconds, the first with success and the second with `timed_out`.

**Upgrading:** `002` took 0.09 seconds on a database with 400 steps, while an engine of M5 worked on them. All 400 succeeded at the first attempt.

## Events

| Type | When | `data` |
| --- | --- | --- |
| `step.waiting` | As for timers, now also with `for: approval` | |
| `approval.requested` | With it | `path`, `approval_id`, `by_policy`, `by_flow`, `capabilities`, `expires_at` |
| `approval.decided` | An answer. The one who did it is the user | `path`, `approval_id`, `decision`, `via`. For a tool also `remember`, and `with` if another answer covered it |
| `approval.timed_out` | No answer in time | `path`, `approval_id` |
| `approval.canceled` | The step does not wait any more, for another reason | `path`, `approval_id` |
| `step.queued` | After a yes, and for a call that did not have to ask | Also `approval_id` |
| `step.failed` | After a no, or none in time | `code`: `denied` or `timed_out`, `attempt`: 0 |
| `policy.changed` | As today, now also for later versions | `version`, `previous_version` |
| `user.created` | The first user | `user_id`, `username` |

Neither the input nor the message nor the comment is in any of them.

These sequences came out of the throwaway engine, and become tests. All begin with `run.created, scope.opened`. `g` is gated, `b` comes after it:

```
approved:            step.waiting g, approval.requested g, approval.decided g, step.queued g,
                     step.claimed g, step.succeeded g, scope.succeeded, run.succeeded
denied:              step.waiting g, approval.requested g, approval.decided g, step.failed g (denied),
                     step.skipped b, scope.failed, run.failed (denied)
approval step:       step.waiting ask, approval.requested ask, approval.decided ask,
                     step.succeeded ask, step.queued b, ...
nobody answers:      step.waiting ask, approval.requested ask, approval.timed_out ask,
                     step.failed ask (timed_out), scope.failed, run.failed (timed_out)
cancelled:           step.waiting g, approval.requested g, run.cancel_requested, step.canceled b,
                     step.canceled g, approval.canceled g, scope.canceled, run.canceled
n fails beside it:   step.queued n, step.waiting g, approval.requested g, step.claimed n,
                     step.failed n, step.canceled g, approval.canceled g, scope.failed, run.failed
```

Two rules from earlier tests change:

- **A run that is not over** has a step that is queued, running or a timer, **or an open request.**
- **The last event of a step** can now be `approval.canceled`, so the check of M3's storms has to look at the last `step.` event.

## The sessions

Three, in this order, each on its own branch and merged before the next.

| # | Builds | Done when |
| --- | --- | --- |
| 1 | The patch, `make generate`, and the tests that follow it. The config file, `engine policy` and `engine policy apply`. The three variables move. `defaults.restarts` | Every statement passes the patch's plan, and both Python scripts pass. Each setting works from the file, and a wrong key, a wrong value, an old variable and a policy that differs each stop `serve` with a clear message. `{}` still has no rule. Two `policy apply` at once make two versions or one, and no error. `002` on a database with runs in it, while an engine of M5 works |
| 2 | Gates on node steps, the approval step, deciding, expiry, closing requests. `engine approvals` | The sequences above. M6's items on weakening a gate, on the input that was shown, on `timed_out`, and on users and decisions. 100 answers against a cancel, and 100 against a failure, without a deadlock. The storm. Processes that are killed while a request is open. Control characters in an input are shown as escapes |
| 3 | The function for tool calls, remembered approvals, `--once`. The text and the link of the ping. The README | M6's items on a second call and on pings, with the test playing the agent. The race of an approval against the next call. The longest ping fits into Discord's limit. Then the whole "Done when" list of M6, each item with a named test |

- **Session 1 comes first,** because every gate reads the policy.
- **Session 2 is the largest.** If it has to be split, the command and its output can go to session 3.
- **The disk-cleanup example still cannot run,** because of `agent`.
- **No new dependency.**

## Chosen and rejected

| Topic | Chosen | Rejected, and why |
| --- | --- | --- |
| Lock of an answer | The run, alone | The approval first, as today: it deadlocks with a cancel |
| | | The run, shared: it deadlocks with a step that fails beside it, and the next call of a tool can miss the answer |
| Remembering | A flag on the approval | A table of its own: two places that could disagree, and one more to prune |
| Key of an agent | Its path in the definition | The step in the run: each item of a `foreach` and each round of a `loop` would ask again |
| | | The name of the node: one node can be two tools |
| Changing the policy | A command | `serve` applies it: two hosts with different files would take turns |
| | | Only the file, without the database: a run could not keep its policy, and workers would need the file |
| Default policy | No rule | A strict one: existing workflows would stop and wait after an upgrade |
| A rule that forbids | Later, if it is needed | Now: no item asks for it, and leaving a module out of the build does the same |
| Old variables | An error | Reading both: two places for one setting, and no one sees which one wins |
| What is shown | The input of the step | A copy in `details`: it could differ from what runs |
| The first user | Made on first use | In the migration: every test database and M8 would inherit a user that nobody asked for |

## Left for later

- **A ping that is late** goes out even if the request has been answered by then. The link still shows how it ended.
- **No reminder** before a request expires.
- **M7:** calls the function for tool calls, and goes on with the agent after the answer. The time limit of an agent does not stop while a call waits, so M7 has to say what happens then.
- **M7:** the profiles of model providers in the config file.
- **M8:** a login, and the signed-in user as the approver in place of `admin` (number 10). Commands or pages for disabling users.
- **M9:** the page `/approvals/<id>`. Until then, leave `web_url` out.
- **Roles:** `approvers` accepts only `admin`, as the schema says.
- **The limits of webhooks** in the config file, when someone needs others.
