# M1 checks

As of 23 December 2026, on branch `m1-checks`. This closes the gaps listed in [m1-validation.md](m1-validation.md). Saving definitions is not built, so M1 is not finished.

## What was built

All of it is in `core/definition`. `engine validate` now refuses these, and each message names the trigger, the step or `workflow`.

| Refused | Rule in the message | Test |
| --- | --- | --- |
| A cron line that cannot be read, such as `99 99 * * *`, or that never comes, such as `0 0 30 2 *` | `schedule` | `TestSchedule` |
| A time zone that is not an IANA name in its exact spelling, such as `europe/berlin` or `Local` | `schedule` | `TestSchedule`, `TestZoneList` |
| A wait `until` that is neither an RFC 3339 timestamp nor one `${...}` expression | `wait`, or `expression` when it holds a `${` | `TestWaitUntil` |
| An `input` or `output_schema` that is not a sound JSON Schema (draft 2020-12) | `json-schema` | `TestJSONSchemas` |

`${...}` in a trigger's `input` stays plain text, even when it is not a valid expression: `TestTriggerInputIsPlainText`.

**Time zones are checked against a list**, `zones.txt`, and not against the files of the machine. So the answer is the same on macOS and Linux. The list holds the 598 names in Go's own copy of the IANA database. `TestZoneList` fails when an update of Go changes them, and says to write the list again.

**A fix to an older message.** A name that is not allowed, such as a credential slot `Key`, was reported at random against another step or against `workflow`. The validator library overwrites the place it reports. `explain` now takes the place from the error around it. The new case is in `TestSchemaStage`.

## Checks

| Check | Result |
| --- | --- |
| `make test`, the whole suite on Postgres 16.16 | Pass |
| `go vet` on every module, together and each on its own | Pass |
| 27 parts of the new code removed or changed one at a time, in a scratch copy | All caught |
| Fuzzing, 3.5 million inputs, before the list of time zones was added | No crash |
| Both examples with `engine validate` | Valid |
| `make generate-check` | Not run; no SQL changed |
| CI on GitHub | Runs on the pull request; no result yet when this was written |

Nothing under `spec/` was changed.

## No cron library

The check only has to know whether a line ever comes, which a short parser in `schedule.go` can tell. Saving and M5 have to work out when the next slot is. They should build on this parser, or replace it, so that two readers of cron lines never disagree.

## How some things were read

The owner has accepted the choices on cron lines, text around an expression, and other drafts.

- **Cron lines** are read as in crontab(5): numbers, `*`, lists, ranges, steps, and English names for months and weekdays. Both 0 and 7 are Sunday. `@daily`, `?`, `L` and `5/15` are refused.
- **Two kinds of day.** With both a day of the month and a day of the week, either one is enough. So `0 0 30 2 mon` is accepted: it comes every Monday in February. Since [m1-saving.md](m1-saving.md), both must match when either field starts with `*`.
- **A trigger that is not enabled** is checked too, because its row in `trigger_state` needs a next slot.
- **Text around an expression** in `until`, such as `${input.day}T09:00:00Z`, is refused. Write `${input.day + 'T09:00:00Z'}`.
- **Another draft** named in `$schema` is refused, because the spec asks for draft 2020-12.
- **A timestamp in the past** is accepted.

## Still passes

- A JSON Schema with a value that refers only to itself, such as `{"$ref": "#/properties/a"}` at `properties.a`. It compiles, and then refuses every value given for `a`.

## Blocked commands

The sandbox refused two connections. `TestMigrateCommand` could not reach Postgres at `127.0.0.1:54316`; the owner then approved running `make test` outside the sandbox. A `git fetch --dry-run` could not reach `github.com:22`; it was only a look, and was not repeated.

## New dependencies

None. The time zone table from Go's standard library (`time/tzdata`) is now part of the binary, so that every zone on the list can be used on a server without zone files.

## Open questions

Questions 2 to 4 in [m1-validation.md](m1-validation.md) are still open. Question 1 is answered by this work.
