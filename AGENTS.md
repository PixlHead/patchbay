# Instructions for agents

Read `docs/BUILD_PLAN.md` before doing anything. It holds the fixed decisions (D1 to D21), the milestones and their "Done when" lists. Then read `docs/STATUS.md`, if it exists, to see where the last session stopped.

These rules hold in every session:

- Work on one milestone only: the one you were given. Stop when its "Done when" list passes.
- At a design gate (M2, M6, M7, M8), write the design note in `docs/design/` and stop until the owner approves it.
- Never edit a file under `spec/` without the owner's approval.
- Test database behaviour against a real Postgres, never a mock.
- Every state change writes an event in the same transaction.
- Engine code connects as `wf_engine`, never as the owner.
- Never write a secret into a definition, a step input, an event, a log line or a test fixture.
- Stop and ask when the spec is silent or contradicts itself, or when a fixed decision looks wrong.

End every session by updating `docs/STATUS.md` (create it if it is missing) and reporting: what you built, each check and its result, what you did not do, and your open questions. Report a failing check as failing.

The full rules are in the plan's "Working rules for agents" section. If this file and the plan disagree, the plan wins.
