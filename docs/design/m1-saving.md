# Saving a definition

As of 23 December 2026. The owner has approved the whole design, with the SQL, and it is built. What was built and how it was checked is in [the report](../status/m1-saving.md).

This covers the saving half of M1: `engine apply <file>`, and later the API's save (M8). The SQL it needed came in [m1-saving.patch](m1-saving.patch), with a test plan for each statement. It is now part of `spec/db/queries.sql`.

## In short

- A save is one transaction. It stores everything or nothing.
- A definition is known by its hash. A new hash makes a new version. A known hash makes none.
- Saving an older definition again makes that older version current again.
- A save that changes nothing writes nothing: no row, no event.
- A schedule that did not change keeps its next slot, so a save never loses a missed run.

## Decisions

The owner decided these on 23 December 2026:

1. **Saving an older definition again:** approved as designed. The old version becomes current again; see "Which version becomes current".
2. **Clock changes:** approved. A job at a set hour runs exactly once; an hourly job runs every real hour. See "When the clocks change".
3. **Layout saves write no event.** Layout is not engine state and never affects a run, so D10 does not cover it.
4. **More checks in `engine validate`:** approved. `m1-checks` already refuses a cron line that never matches and the time zone `Local`, so only the other three are new; see "What must be refused first".

5. **The eight statements in the patch:** approved as written, casts included.
6. **Two day fields in a cron line:** if either starts with `*`, both must match, also for a step such as `*/2`. See "What a cron line means".
7. **A schedule that is off before and after,** with the same `cron` and `timezone`, keeps its row and writes no event. See "Which slot a schedule gets".

## How a save works

### Before the transaction

1. **Validate** the file with `definition.Load`. If anything is wrong, list it and stop.
2. **Take out the `ui` blocks**: the one at the top level, and the one on each step at any depth, including `on_failure`. Only these places count. A key named `ui` inside `with`, `details`, `input` or `output` is the author's data and stays.
3. **Write the rest in one fixed form**, so that spacing and key order do not matter:
   - keys sorted, no spaces, strings escaped one way (RFC 8785)
   - whole numbers in full, with every digit
   - other numbers in the shortest form that gives the same 64-bit value
4. **Hash it** with SHA-256, in lowercase hex. The same bytes are what gets stored.

Defaults are not filled in before hashing. The stored document is what the author wrote, and a later change to a default cannot change old hashes.

RFC 8785 alone is not enough. It rounds whole numbers above 2^53, so 9007199254740993 and 9007199254740992 would get the same hash and the change would be lost without a word. Go's `Canonicalize` did this when tried, and its `CanonicalizeRawInts(false)` option prevented it. It also writes 1e21 as `1e+21`, while Postgres gives back all the digits, so the engine must write those itself.

### The transaction

It runs as `wf_engine`, at READ COMMITTED.

| Step | Statement | When |
| --- | --- | --- |
| 1 | `LockWorkflow` | Always. Saves of one workflow take turns |
| 2 | `GetWorkflow` | Always. Gives the current version, or no row for a new workflow |
| 3 | `FindVersion` | Always. Looks for the hash |
| 4 | `UpsertWorkflow` | Only for a new workflow. It always sets `updated_at`, so calling it on every save would be a change with no event |
| 5 | `InsertWorkflowVersion` | Only when step 3 found nothing |
| 6 | `SetCurrentVersion` | Only when the version is not already current |
| 7 | The trigger statements | Only after step 6 |
| 8 | `SaveLayout` | Only when the file has `ui` blocks |
| 9 | `AppendEvent` | Once for each change made above, except the layout |

`node_versions` records the modules the definition uses, with the version it was checked against when the version was first saved. The table cannot be changed, so saving again does not update it.

Runs that exist, including queued ones, keep the version they were created with. A save does not touch `enabled` or `archived_at`.

### If it fails

- **A deadlock (40P01):** run the whole transaction again, at most 3 times. The clock locks a trigger row and then the workflow; a save does the opposite, so they can meet.
- **A webhook route that is taken:** roll back, and name the owner: `trigger disk_alert: route: path: POST /hooks/disk-alert is used by trigger alert of workflow other`. A disabled trigger still holds its route.
- **Anything else:** roll back and report the error.

### `engine apply <file>`

It takes `--manifests <dir>`, as `validate` does. It needs only `wf_engine`'s password.

Before saving it calls `EnsureEventPartitions(3)` in its own transaction. Without this, a database that has not had an engine running for some months has no partition for this month, and every event is refused.

| Result | What it prints |
| --- | --- |
| New version | `disk_cleanup: saved version 3` |
| Older version current again | `disk_cleanup: version 1 is current again (was version 3)` |
| Only the layout changed | `disk_cleanup: version 3 is unchanged; layout saved` |
| Nothing changed | `disk_cleanup: version 3 is unchanged` |

## Which version becomes current

The version that holds the saved definition always becomes current.

| Saved so far | Now saving | Result |
| --- | --- | --- |
| Nothing | A | Version 1 is created and current |
| A (1) | A | Nothing changes |
| A (1) | B | Version 2 is created and current |
| A (1), B (2) | A | **Version 1 is current again.** No version 3 |
| A (1), B (2), version 1 current | C | Version 3 is created and current |

**Why reuse the old version:** the plan says to create a version only when the hash is new, and here it is not. It also means one definition has one version number.

**What this costs:** the current version is not always the highest number, so code must read `current_version_id` and never take the maximum. `created_by` and `created_at` stay those of the first save; who brought the version back, and when, is in the event.

The older definition is validated again like any other. If a node has changed so that it no longer passes, it cannot be brought back this way.

## The layout

`workflow_layouts.ui` holds the blocks by step path, in the form validation messages use:

```json
{
  "workflow": { "positions": { "triage": { "x": 280, "y": 0 } } },
  "steps": {
    "check_hosts/df": { "x": 10, "y": 20 },
    "escalate/default/all_clear": { "note": "anything" },
    "@on_failure/notify_failure": { "x": 0, "y": 300 }
  }
}
```

- The new layout replaces the whole stored one. No event is written.
- **A file with no `ui` blocks leaves the stored layout alone.** Applying a hand-written file does not wipe the canvas.
- A new version saved without `ui` blocks has no layout. It is not copied from the version before; the canvas arranges it (M9).

## Events

Names follow those in `001_init.sql`: the thing, then what happened. A save writes only those that apply, in this order.

| Type | Written when | `data`, besides `workflow_id` |
| --- | --- | --- |
| `workflow.created` | The workflow is saved for the first time | |
| `workflow.version_created` | A version is stored | `version`, `sha256` |
| `workflow.version_activated` | Another version becomes current | `version`, `previous_version` (null the first time) |
| `trigger.removed` | A trigger row is deleted | `trigger_id`, `type`, `before` |
| `trigger.changed` | A trigger row gets other values | `trigger_id`, `type`, `before`, `after` |
| `trigger.added` | A trigger row is new | `trigger_id`, `type`, `after` |

- `before` and `after` hold the row's `enabled` and its `next_slot`, or its `method` and `path`.
- `run_id`, `scope_id` and `step_id` are NULL, because no run is involved. That is why `workflow_id` is in `data`.
- No event holds the definition itself.
- **Who did it:** `engine apply` has no login, so it writes `operator` with the database role, as `drop_events_month` does, and leaves `created_by` NULL. The API will write `user` with the user's id.

## Triggers

They are rebuilt only when another version becomes current. The old settings come from the current version's definition, read without validating it, because it may no longer pass.

1. `ListTriggers` reads and locks the workflow's rows.
2. The engine compares them with the new definition. A row that would not change is left alone.
3. `DeleteTriggers` removes triggers that are gone, that changed type, and webhooks that changed. This comes first, so two triggers can swap paths.
4. `UpsertSchedule` and `InsertWebhook` write the rest, webhooks in order of method and path.

### Which slot a schedule gets

| Case | Next slot |
| --- | --- |
| Same id, `cron` and `timezone`, enabled before and after | **Kept**, even if it is in the past |
| Same id, `cron` and `timezone`, disabled before and after | **Kept**. The row does not change, so there is no event |
| Anything else: new, changed, switched on or switched off | The first slot after `DatabaseNow` |

**Why keep a slot that is past:** suppose the engine was down at 02:00 and someone saves an unrelated change at 03:00, before it is back. Computing a new slot would drop the 02:00 run, which D16 says must be caught up.

**Why not keep it otherwise:** the times a trigger was switched off for were not missed. When `cron` or `timezone` changes, a slot still waiting under the old times is dropped, and `trigger.changed` shows it as `before.next_slot`.

## Computing the next slot

One function: given `cron`, `timezone` and an instant, it returns the first slot strictly after that instant. Saving calls it with the database's time. The clock (M5) will call it again and again to list missed slots.

### What a cron line means

- Five fields: minute, hour, day of month, month, day of week. Each takes `*`, numbers, ranges `1-5`, lists `1,15` and steps `*/10` or `8-18/2`.
- Months and days of the week may also be names, such as `JAN` and `MON`. Sunday is 0 or 7.
- If both day fields are limited, either one matching is enough: `0 9 1 * 1` runs on the 1st and on every Monday. If one of them starts with `*`, both must match, so `0 0 30 2 */2` never comes and is refused. This is how cron has always worked.
- Nothing else is accepted, such as `?`, `L`, `#` or a seconds field.

### How it is found

1. Convert the instant to the trigger's time zone and start from the day before, to be safe around clock changes.
2. For each matching day, turn every matching hour and minute into an instant.
3. Return the earliest one after the given instant, in UTC.
4. Give up after 50 years. The longest real wait is 40: 29 February on a Sunday, across the year 2100.

### When the clocks change

The rule depends on whether the hour field starts with `*`.

| Hour field | Time that is skipped | Time that comes twice |
| --- | --- | --- |
| A set hour, such as `2` or `1,13` | Runs once, at the moment the clocks change | Runs once, the first time |
| `*` or `*/2` | Does not run | Runs both times |

So a nightly job runs exactly once every night, and an hourly job runs every real hour. Debian's cron follows the same idea.

These are the slots a throwaway version of the function gave. They should become the test table:

| Cron, in Europe/Berlin | Around | Slots (UTC) |
| --- | --- | --- |
| `0 2 * * *` | 28 March 2027, 02:00 to 03:00 is skipped | 27th 01:00, 28th 01:00, 29th 00:00 |
| `30 2 * * *` | the same | 28th 01:00, 29th 00:30 |
| `0,30 2 * * *` | the same | 28th 01:00 once, 29th 00:00, 29th 00:30 |
| `0 * * * *` | the same | 28th 00:00, 01:00, 02:00 |
| `30 2 * * *` | 31 October 2027, 02:00 to 03:00 comes twice | 31st 00:30, 1 November 01:30 |
| `0 * * * *` | the same | 31st 00:00, 01:00, 02:00 |

Two set times that land on the same moment give one slot, because a slot is an instant.

### Write it, or use a library

It is written here, in `core/internal/cron`, with only the standard library. The usual choice, `robfig/cron`, documents that it does not run jobs in a skipped hour, so the rule above would have to be built around it anyway.

The binary should include Go's `time/tzdata`, so that time zones work on a machine that has no zone files.

## What must be refused first

I ran `engine validate` on one file with the first four of these problems, and it called the file valid. I tried the fifth on Go's `Canonicalize` alone.

| Definition | What would go wrong |
| --- | --- |
| A cron line that never matches, such as `0 0 30 2 *`, or is not valid cron | There is no next slot, and the table requires one |
| An unknown time zone, or `Local`, which Go reads as the zone of the machine | No slot, or a different one on each machine |
| Two webhooks in one workflow with the same method and path | The second cannot be stored |
| `\u0000` in any text | Postgres does not accept it in `jsonb` |
| A fraction or exponent too large for a 64-bit number, such as `1e400` | Go's `Canonicalize` turns it into 1.8e308 without an error |

I ran it before `m1-checks`, which refuses the first two. The build of saving added the last three. It refuses every number too large for 64 bits, also one written with all its digits, so that `1e400` gets one answer however it is written.

## Tests for the build

The tests for each statement are in the patch. These cover the save as a whole.

| Test | Shows |
| --- | --- |
| Both examples save | M1 "Done when" |
| Saving one twice: one version, and the second save adds no event and changes no `updated_at` | M1 "Done when" |
| Changing only `ui`: no version and no event, and the new layout is stored | M1 "Done when" |
| Key order, spacing and `1.0` against `1`: same hash. 9007199254740993 against 9007199254740992: different | The fixed form |
| The definition read back from the database gives the stored hash again, also with `1e21` | Export and save makes no version |
| A `ui` key inside `with` stays in the definition | Only real `ui` blocks are taken out |
| The hashes of both examples, written into the test | A later change to the fixed form is noticed |
| Each row of "Which version becomes current" | The older-version rule |
| The exact list of events for each kind of save | D10 |
| A failure forced after each statement: nothing is stored | One transaction |
| An overdue slot survives an unrelated change, and is replaced when `cron` or `timezone` changes or the trigger is switched back on | D16 |
| Two workflows want one route: the second save is refused, names the first, and stores nothing | Routes |
| Every row of the slot table, plus New York, leap days and the day-field rule | Slots |

## Left for later

- **M5:** in a deadlock with a save, Postgres may stop either side; both happened when tried. So the clock must also run its transaction again on 40P01.
- **M5:** after `DueSchedules` has locked a row, the clock must read `current_version_id` then, not from memory. `FindWebhook` is also what M5 needs to route a request.
- **M8:** two people editing at once. As designed, the last save wins. The API could send the version it started from and be refused if another is current.
- **M8:** switching a whole workflow off and on raises the same question as a trigger: were its slots missed, or not wanted?
