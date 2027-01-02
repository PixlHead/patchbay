# M6 session 2: gates, the approval step, and engine approvals

As of 2 January 2027, on branch `claude/awesome-davinci-pj9qbz`, from `master` at `47a4322`, which has pull request 39. This is the second of the three sessions in [the design of M6](../design/engine-config.md#the-sessions). **Every item on its "Done when" list passes.** Steps now wait until a person has approved them.

## What was built

- **Gates on node steps** (`core/run/approval.go`, `core/policy`). A step asks if the policy of its run has the rule `always` for a capability of its node, or if it says `require_approval`. `{}` still has no rule.
- **The approval step,** with `message`, `details`, `approvers` and its own `timeout`. Its output has `decision`, `by`, `at` and `comment`.
- **Asking, answering and expiry,** with the events and the order of locks in the design. The clock of `engine serve` fails a step that nobody has approved in time, and prints a line about it.
- **Closing open requests** in all three places that close waiting steps: a cancel, a failure beside them, and a container that ends early.
- **`engine approvals list`, `show`, `approve` and `deny`** (`cmd/engine/approvals.go`). The approver is always `admin`, made on first use, with an event.
- **A plain text for the ping about a request.** It names the workflow, the run, the step, the deadline and the command that shows the request.
- **The README** has a section on approvals. What it said about approvals that cannot run is gone, and so is `notYetAsked`.

Nothing under `spec/` changed, no generated code changed, and there is no new dependency.

## "Done when" of this session

The tests are in `core/run/approval_test.go` unless the table says otherwise.

| Item | Test | Result |
| --- | --- | --- |
| The six sequences of events | `TestEventsOfAnApproval`, `TestEventsOfADenial`, `TestEventsOfAnApprovalStep`, `TestEventsWhenNobodyAnswers`, `TestEventsOfACancelWhileAStepWaitsForApproval`, `TestEventsOfAFailureBesideARequest`. What is in them: `TestWhatEventsOfApprovalsSay` | Pass |
| A definition cannot remove or weaken a gate that the policy requires | `TestADefinitionCannotWeakenAGate`, `TestWhoAsks`, `TestARunKeepsItsPolicy`. With real processes: `TestProcesses/an_approval` | Pass |
| The worker gets exactly the input that was shown, and a change in between fails | `TestTheWorkerGetsWhatWasShown`. With real processes: `TestProcesses/an_approval` compares what `show` printed with what ran | Pass |
| An approval that expires fails its step with `timed_out` | `TestEventsWhenNobodyAnswers`, `TestClockOfRequests` in `core/upkeep`, `TestProcesses/kill_while_it_waits` | Pass |
| A disabled user cannot decide, and each decision records who made it | `TestWhoDecides`, `TestPeopleWhoAnswerAtOnce` | Pass |
| 100 answers against a cancel, and 100 against a failure, without a deadlock | `TestAnswersAgainstOthers`: 100 pairs each against a cancel, a failure beside the step and a failure outside its container. Then the same three with the clock in place of the answer. `TestAnAnswerLocksTheRunFirst` shows the order of the locks | Pass, 0 deadlocks |
| The storm | `TestStormOfApprovals`, with a reaper and without one. Without one there may be no deadlock at all | Pass, see [the checks](#checks) |
| Processes that are killed while a request is open | `TestProcesses/kill_while_it_waits`: two `engine serve` are killed with three open requests. One is approved while nothing runs, one expires, and one is approved after the restart | Pass |
| Control characters in an input are shown as escapes | `TestShown`, `TestApprovalCommands`, `TestProcesses/an_approval` | Pass |

The two checks of the older storms have changed as the end of "Events" in the design says.

## How some things were read

The design does not say these, or not clearly. Each can be changed easily.

- **A message that is too long fails the approval step** with `bad_expression`, and is not cut. The limit is 16 KiB. Whoever approves a text without its end does not know what they have approved.
- **A comment of more than 16 KiB is refused.**
- **The comment of a denial is part of the step's error,** `denied by admin: too loud`. So its beginning is also in the ping about the run that failed, and goes to Discord. It is in no event.
- **A policy that this build cannot read** makes every node with a capability ask, as the design says. The request then waits 24 hours, because the policy's own time cannot be read either.
- **`capabilities` of a request** has only those that the policy has a rule for. It is empty if only the workflow asks.
- **More than control characters are shown as escapes:** also characters that change the direction of writing, invisible ones, and spaces other than the usual one. All of them can make a text look like another one.
- **The message of a gated step** is `May the step <path> run <node>?`. The definition has no part in it but those two names.
- **`engine approvals list` shows the 200 most urgent requests,** and says so if there are more. Requests past their deadline are not in it.
- **`user.created` names the engine** as the one who did it.

## Checks

On Go 1.27.5 and an installed Postgres 16.16, in the session's own container.

| Check | Result |
| --- | --- |
| The test command of `make test` before any change | `TestManyCallsAtOnce` in `core/webhook` **failed**, everything else passed. It passed 11 times when I ran it again, so it is flaky. See the open questions |
| The same at the end, twice | Pass, all 22 packages with tests |
| `go vet work`, without and with the tag `testkit`, and `gofmt` | Pass |
| The race detector on `core/run`, `core/policy`, `core/definition`, `core/upkeep`, `core/worker`, `core/webhook` and `cmd/engine`, with real processes | No race. The first time `TestStormOfApprovals` failed there: the machine was so slow that no approved step was ever stopped, and the test wants to see one. It has longer deadlines and more people who answer now, and passed 5 times with the detector |
| `TestStormOfApprovals`, 11 more times | Pass. With a reaper 2 to 10 deadlocks each, all solved by trying again, as in the other storms. Without one 0 |
| The four older storms, 3 more times | Pass |
| `TestAnswersAgainstOthers`, 3 more times | Pass. 1,800 pairs without a deadlock, and both sides came first in each of the six kinds |
| 20 breaks of the new code, one at a time in scratch copies | All caught. They include each of the three places that close requests, an answer and an expiry that share the run, and the policy of today in place of the run's own |
| `sqlc diff`, with sqlc 1.32.0 | The generated code matches |
| `go mod tidy -diff` in every module | No difference |
| `golangci-lint`, without a configuration because the repository has none | Not clean, and it was not before: 113 remarks now and 105 before. The new ones are of the same kinds: errors of `Fprintf` and `Close` that are not checked, and the usage text as an error |
| The two Python scripts in `spec/checks` | **Not run.** Nothing under `spec/` changed, and the Go checks of the same things pass |
| `make test` and `make generate-check` themselves | **Not run:** there is no Docker daemon. I ran the commands inside them |
| CI | **Not run yet.** It runs on pull requests and on `master` |

Three older tests expected that a workflow with `require_approval` or an `approval` step is refused. They now use an `agent` step, or expect that only `agent` is named.

## Not done

- **Session 3:** the function for tool calls, remembered approvals, `--once`, and the final text and the link of the ping. `web_url` is still unused.
- **The `agent` step** stays refused, so the disk-cleanup example still cannot run.

## Open questions

None of them blocks session 3.

1. **May the comment of a denial go to Discord?** Now its beginning does, as part of the error of the run. I recommend to leave it: it tells whoever reads the ping why the run failed, and the README says so.
2. **A flaky test that is older than this session:** `TestManyCallsAtOnce` in `core/webhook` failed once in the run before any change. It expects that the first line is about one refused call. If a second call is refused before that line is printed, the line says "refused 2 calls". May a later session fix the test?
