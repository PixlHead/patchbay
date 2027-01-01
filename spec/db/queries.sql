-- queries.sql
-- The statements the engine runs against 001_init.sql and 002_approvals.sql. Reference, not a
-- migration.
--
-- Each statement is named in the form sqlc reads ("-- name: X :one|:many|:exec").
-- "make generate" writes the Go functions in core/internal/db from this file.
-- Parameters are positional and described above each statement.
--
-- Which statements share a transaction
--
--   Save a definition  LockWorkflow, GetWorkflow, FindVersion. Then only what differs:
--                      UpsertWorkflow (no row yet), InsertWorkflowVersion (no version with
--                      this hash), and, when another version becomes current,
--                      SetCurrentVersion, DatabaseNow, ListTriggers, DeleteTriggers,
--                      UpsertSchedule and InsertWebhook. SaveLayout if there are ui blocks.
--                      One AppendEvent per change, except the layout.
--   First policy       InsertPolicyVersion with version 1, AppendEvent if it returned a row,
--                      then CurrentPolicy
--   Change the policy  CurrentPolicy, InsertPolicyVersion with the next version, AppendEvent. If
--                      it returned no row, begin again
--   Start a run        GetWorkflow, and the check of the input, before the transaction. Then
--                      LockWorkflow, GetWorkflow again, CurrentPolicy, CountRunningRuns and
--                      CreateRun with the status that the limit leaves it. If it runs: ReadRun,
--                      CreateScope (the top scope), InsertStep (once per step of the scope),
--                      QueueStep (the steps with nothing to wait for). One AppendEvent per
--                      change. If CreateRun returns no row, FindRun says which run it was.
--   Start a queued     In a transaction of its own, after the one that ended a run, and whenever
--   run                QueuesWithRoom names the workflow: LockWorkflow, GetWorkflow,
--                      CountRunningRuns, NextQueuedRun, CurrentPolicy, StartQueuedRun, ReadRun,
--                      CreateScope, and so on as above
--   Worker loop        ClaimStep and its AppendEvent in their own short transaction. The node
--                      runs outside any transaction, with Heartbeat every few seconds.
--   Report a result    ReadRun, CompleteStep or FailStep, then LockScope, ListStepsInScope,
--                      EnclosingScopes, and whatever follows from the definition: QueueStep,
--                      SkipStep, FailPendingStep, "Ask for approval", StartTimer, or
--                      StartContainer with CreateScope and InsertStep for what it opens.
--                      ReadResults first, for the steps that an expression names. When the scope
--                      has no open steps left: FinishScope, then ChildFinished on the step that
--                      opened it, which opens its next scope or ends with FinishWaitingStep, and
--                      so on upward; at the top, FinishRun. One AppendEvent per change. All of it
--                      in one transaction. ReapLostSteps and ExpireOverdueSteps are followed up
--                      the same way, with ReadRun after them.
--   When a step fails  SkipStep for the pending steps of its scope, StopQueuedSteps, and
--   its scope          FinishWaitingStep for the timers, the containers and the steps that wait
--                      for approval. For each container, StopStepsInside and CloseScopesInside,
--                      under LockRun. CancelPendingApprovals after either. The scope ends when
--                      ListRunningInside is empty. FailuresInScope says which step was first.
--   A container ends   StopStepsInside, CancelPendingApprovals and CloseScopesInside if anything
--   early              in it is still open, under LockRun: an item of a foreach has failed, or
--                      OverdueContainers named it. The step after it waits until
--                      ListRunningInside is empty.
--   Cancel a run       LockRun, RequestCancel, CancelOpenSteps, CancelPendingApprovals,
--                      CancelOpenScopes, CountRunningSteps, and FinishRun if none is running.
--                      The same for a queued run, which has no scope and no step.
--                      A worker that stopped a node: LockRun, CancelStep, CountRunningSteps, and
--                      FinishRun if it was the last. One AppendEvent per change.
--   Ask for approval   HoldStepForApproval, InsertApproval, InsertNotification, AppendEvent. For a
--                      tool call, FindRememberedApproval first. If there is one, InsertStep as
--                      queued. Otherwise InsertStep as waiting, and then the same
--   Decide             GetApproval, on its own. Then LockRun, LockUser and DecideApproval. If the
--                      answer is yes, ReleaseApprovedStep for a node or a tool call, and
--                      FinishWaitingStep for an approval step. If it is no, RejectStep. If it is
--                      remembered, the same for each row of ListSameTool. One AppendEvent per
--                      change, and the same follow-up as "Report a result"
--   Expiry             DueApprovals, on its own. Then one transaction for each row: LockRun,
--                      ExpireApproval, RejectStep, AppendEvent, and the same follow-up
--   First user         InsertFirstUser, and AppendEvent if it returned a row
--   Clock              DueSchedules on its own. Then one transaction for each slot that is run:
--                      LockWorkflow, LockSchedule, "Start a run" without its first lines, and
--                      AdvanceSchedule. One for each batch of slots that are skipped:
--                      LockWorkflow, LockSchedule, AppendEvent and AdvanceSchedule
--   Webhook            FindWebhook, GetWorkflow and GetCredential, each on its own. Then "Start a
--                      run", which begins again if another version is current by then.
--                      FinishedRuns, on its own, for the callers that wait
--   Timers and limits  DueTimers and OverdueContainers, each on its own. Then one transaction for
--                      each row. A timer: ReadRun, LockScope for the scope of the step,
--                      FinishWaitingStep for a wait, or StartContainer and the next scope for a
--                      container, and the same follow-up as "Report a result". A container past
--                      its limit: LockRun, LockScope, FinishWaitingStep, and "A container ends
--                      early".
--   Credentials        InsertCredential, UpdateCredential or DeleteCredential, and AppendEvent.
--                      To move every credential to a new key: ListCredentials, then
--                      UpdateCredential and AppendEvent for each, all in one transaction
--
-- Rules for the code that calls these
--   * LockWorkflow comes before every other lock: before the triggers of the workflow, and before
--     a run. So a transaction that has locked a run never calls it. What a run leaves to do for
--     its workflow when it ends, which is to start the next one, has its own transaction.
--   * A fenced statement (CompleteStep, FailStep, CancelStep, Heartbeat) that returns no
--     row means the worker no longer owns the step. Throw the result away and move on.
--   * Lock the run first: with ReadRun, which any number of transactions can hold at once, or
--     with LockRun, which waits for all of them and keeps new ones out. Cancelling uses
--     LockRun, so nothing is queued behind its back. If ReadRun says that a cancel was
--     requested, roll back and begin again with LockRun: then whoever counts the running steps
--     is the only one counting.
--   * Closing what is inside a container takes locks from the outside in. So it needs LockRun
--     too: roll back and begin again when it turns out that there is something to close.
--   * Answering an approval needs LockRun too, and so does its expiry. Approvals have no place in
--     the order of the locks: whoever closes one holds its run, and LockRun keeps those out. It
--     also keeps out a tool call that asks while the first answer for its tool is on its way.
--   * For a timer, take the scope of the step before the step. A scope that fails holds that lock
--     while it closes its timers. Nothing is open inside a container that waits for a timer.
--   * Then take locks from the inside out: a scope, then the step that opened it, then that
--     step's scope. ReapLostSteps and ExpireOverdueSteps lock steps before the run, so they can
--     still deadlock with another transaction. Postgres aborts one side (SQLSTATE 40P01); run
--     that transaction again.
--   * Never compare against a clock other than now().
--   * Use the default isolation level, READ COMMITTED. The statements rely on each one
--     seeing what was committed just before it, in particular after LockScope.


-- =====================================================================
-- Definitions
-- =====================================================================

-- name: GetWorkflow :one
-- The workflow and its current version. No row: it has never been saved.
-- Call after LockWorkflow. A start also calls it before, to check the input without the lock, and
-- begins again if the version is another one by then.
-- $1 workflow id
SELECT w.current_version_id, w.enabled, v.version, v.definition
FROM workflows w
LEFT JOIN workflow_versions v ON v.id = w.current_version_id
WHERE w.id = $1;

-- name: GetVersion :one
-- The definition a run was started with. A version never changes, so a process may keep
-- what it has read.
-- $1 version id
SELECT workflow_id, version, definition
FROM workflow_versions
WHERE id = $1;

-- name: FindVersion :one
-- The version that already holds this definition. No row: the definition is new.
-- Call after LockWorkflow, so two saves of one definition cannot both find nothing.
-- $1 workflow id, $2 sha256
SELECT id, version
FROM workflow_versions
WHERE workflow_id = $1 AND sha256 = $2
ORDER BY version DESC
LIMIT 1;

-- name: UpsertWorkflow :exec
-- $1 workflow id
INSERT INTO workflows (id) VALUES ($1)
ON CONFLICT (id) DO UPDATE SET updated_at = now();

-- name: InsertWorkflowVersion :one
-- Call after LockWorkflow, so two saves cannot pick the same version number.
-- $1 workflow id, $2 definition, $3 sha256, $4 node versions, $5 user id
INSERT INTO workflow_versions (workflow_id, version, definition, sha256, node_versions, created_by)
SELECT $1, COALESCE(max(version), 0) + 1, $2::jsonb, $3, $4::jsonb, $5::uuid
FROM workflow_versions
WHERE workflow_id = $1
RETURNING id, version;

-- name: SetCurrentVersion :exec
-- $1 workflow id, $2 version id
UPDATE workflows SET current_version_id = $2, updated_at = now() WHERE id = $1;

-- name: SaveLayout :one
-- No row means the stored layout was already the same, so nothing changed.
-- $1 version id, $2 the ui blocks
INSERT INTO workflow_layouts (version_id, ui)
VALUES ($1, $2::jsonb)
ON CONFLICT (version_id) DO UPDATE
SET ui = EXCLUDED.ui, updated_at = now()
WHERE workflow_layouts.ui IS DISTINCT FROM EXCLUDED.ui
RETURNING version_id;

-- name: DatabaseNow :one
-- The instant that the first slot of a schedule must come after.
SELECT now()::timestamptz AS db_now;

-- name: ListTriggers :many
-- Locks the rows, so the clock cannot advance a schedule between this and UpsertSchedule.
-- $1 workflow id
SELECT trigger_id, type, enabled, next_fire_at, webhook_method, webhook_path
FROM trigger_state
WHERE workflow_id = $1
ORDER BY trigger_id
FOR UPDATE;

-- name: DeleteTriggers :exec
-- Call before UpsertSchedule and InsertWebhook, so that a route or an id given up by one
-- trigger is free for another.
-- $1 workflow id, $2 trigger ids
DELETE FROM trigger_state
WHERE workflow_id = $1 AND trigger_id = ANY($2::text[]);

-- name: UpsertSchedule :exec
-- $1 workflow id, $2 trigger id, $3 enabled, $4 next slot
INSERT INTO trigger_state (workflow_id, trigger_id, type, enabled, next_fire_at)
VALUES ($1, $2, 'schedule', $3, $4)
ON CONFLICT (workflow_id, trigger_id) DO UPDATE
SET type = 'schedule', enabled = EXCLUDED.enabled, next_fire_at = EXCLUDED.next_fire_at,
    webhook_method = NULL, webhook_path = NULL;

-- name: InsertWebhook :one
-- No row means another trigger has this route: FindWebhook says which. Roll the save back.
-- A webhook that changes is deleted and inserted again.
-- $1 workflow id, $2 trigger id, $3 enabled, $4 method, $5 path
INSERT INTO trigger_state (workflow_id, trigger_id, type, enabled, webhook_method, webhook_path)
VALUES ($1, $2, 'webhook', $3, $4, $5)
ON CONFLICT (webhook_method, webhook_path) WHERE type = 'webhook' DO NOTHING
RETURNING trigger_id;

-- name: FindWebhook :one
-- $1 method, $2 path
SELECT workflow_id, trigger_id, enabled
FROM trigger_state
WHERE type = 'webhook' AND webhook_method = $1 AND webhook_path = $2;


-- =====================================================================
-- Users
-- =====================================================================

-- name: InsertFirstUser :one
-- The admin, if there is no user yet. No row: there is one.
-- $1 username
INSERT INTO users (username)
SELECT $1::text
WHERE NOT EXISTS (SELECT 1 FROM users)
ON CONFLICT (username) DO NOTHING
RETURNING id;

-- name: LockUser :one
-- Who decides. Whoever disables the user at this moment waits until the decision is stored, or
-- this waits for them.
-- $1 username
SELECT id, role, (disabled_at IS NOT NULL)::boolean AS disabled
FROM users
WHERE username = $1
FOR SHARE;


-- =====================================================================
-- Policy
-- =====================================================================

-- name: CurrentPolicy :one
-- No row: there is no policy yet. No run can start before there is one.
SELECT id, version, document
FROM policy_versions
ORDER BY version DESC
LIMIT 1;

-- name: GetPolicy :one
-- The policy that a run follows. It never changes, so a process may keep what it has read.
-- $1 policy version id
SELECT version, document
FROM policy_versions
WHERE id = $1;

-- name: InsertPolicyVersion :one
-- No row means that this version exists already: another engine was faster. Read
-- CurrentPolicy again.
-- $1 version (the current one plus 1, or 1), $2 document, $3 user id
INSERT INTO policy_versions (version, document, created_by)
VALUES ($1, $2, $3)
ON CONFLICT (version) DO NOTHING
RETURNING id;


-- =====================================================================
-- Credentials
-- The engine encrypts and decrypts. The database only ever sees ciphertext.
-- =====================================================================

-- name: InsertCredential :one
-- Returns no row when the name is taken.
-- $1 name, $2 type, $3 ciphertext, $4 key id, $5 user id
INSERT INTO credentials (name, type, ciphertext, key_id, created_by)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (name) DO NOTHING
RETURNING id;

-- name: GetCredential :one
-- Read by a worker just before each attempt, and by the command that replaces a value.
-- $1 name
SELECT id, name, type, ciphertext, key_id
FROM credentials
WHERE name = $1;

-- name: ListCredentials :many
-- Every credential, locked, for encrypting them again with another key. Without the
-- lock, a value replaced at the same moment could be overwritten with the old one.
SELECT id, name, type, ciphertext, key_id
FROM credentials
ORDER BY name
FOR UPDATE;

-- name: UpdateCredential :one
-- By id, so that a credential deleted and added again under the same name is left
-- alone. No row means it is gone.
-- $1 id, $2 ciphertext, $3 key id, $4 whether the value changed, not only the key
UPDATE credentials
SET ciphertext = $2,
    key_id     = $3,
    rotated_at = CASE WHEN $4::boolean THEN now() ELSE rotated_at END
WHERE id = $1
RETURNING name, type;

-- name: DeleteCredential :one
-- $1 name
DELETE FROM credentials
WHERE name = $1
RETURNING id, type, key_id;


-- =====================================================================
-- Runs
-- =====================================================================

-- name: LockWorkflow :exec
-- Serialises "count the running runs, then start one" and "pick the next version number"
-- for a single workflow. Released at commit.
-- $1 workflow id
SELECT pg_advisory_xact_lock(hashtextextended('workflow:' || $1::text, 0));

-- name: CountRunningRuns :one
-- A run that waits has a claim to the next free slot. So a new run finds the limit reached when
-- both together reach it, and does not overtake.
-- $1 workflow id
SELECT count(*) FILTER (WHERE status = 'running') AS running,
       count(*) FILTER (WHERE status = 'queued')  AS queued
FROM runs
WHERE workflow_id = $1 AND status IN ('queued', 'running');

-- name: CreateRun :one
-- Returns no row when a run with the same dedupe key already exists: this schedule slot
-- or webhook delivery has been handled, so do nothing.
-- A run that is over from the start, because of the limit or because a schedule could not start
-- it, never gets a started_at.
-- $1 id, $2 workflow id, $3 version id, $4 policy version id,
-- $5 status (queued | running | skipped | failed), $6 lane, $7 priority, $8 trigger id,
-- $9 dedupe key, $10 scheduled for, $11 input, $12 user id, $13 error, for failed
INSERT INTO runs (id, workflow_id, version_id, policy_version_id, status, lane,
                  priority, trigger_id, dedupe_key, scheduled_for, input, created_by,
                  error, started_at, finished_at)
VALUES ($1, $2, $3, $4, $5, $6,
        $7, $8, $9, $10, $11, $12,
        $13,
        CASE WHEN $5 = 'running' THEN now() END,
        CASE WHEN $5 IN ('skipped', 'failed') THEN now() END)
ON CONFLICT (dedupe_key) DO NOTHING
RETURNING id;

-- name: FindRun :one
-- The run that already has a dedupe key, for a webhook that is delivered again.
-- $1 dedupe key
SELECT id, status
FROM runs
WHERE dedupe_key = $1;

-- name: ReadRun :one
-- What a run's expressions and its next steps depend on. The first statement of every
-- transaction that moves a run along. The lock lets others do the same at the same time,
-- and keeps LockRun out until commit. db_now is the time that now() gives in expressions.
-- $1 run id
SELECT workflow_id, version_id, policy_version_id, status, lane, priority, trigger_id,
       scheduled_for, input, started_at, (cancel_requested_at IS NOT NULL)::boolean AS cancel_requested,
       now()::timestamptz AS db_now
FROM runs
WHERE id = $1
FOR KEY SHARE;

-- name: LockRun :one
-- The same, for a transaction that cancels the run or part of it. It waits until no other
-- transaction is moving the run along, and none can start to before commit.
-- $1 run id
SELECT workflow_id, version_id, policy_version_id, status, lane, priority, trigger_id,
       scheduled_for, input, started_at, (cancel_requested_at IS NOT NULL)::boolean AS cancel_requested,
       now()::timestamptz AS db_now
FROM runs
WHERE id = $1
FOR UPDATE;

-- name: QueuesWithRoom :many
-- Workflows that have a queued run and a free slot. Whoever ends a run starts the next one right
-- after. This finds what is left: that process died in between, the limit was raised or taken
-- away, or a cancel held the run and did not go through. The limit is that of the current
-- version. Takes no lock: whoever starts the run counts again after LockWorkflow.
-- $1 batch size
SELECT w.id
FROM (SELECT workflow_id,
             count(*) FILTER (WHERE status = 'running') AS running,
             count(*) FILTER (WHERE status = 'queued')  AS queued
      FROM runs
      WHERE status IN ('queued', 'running')
      GROUP BY workflow_id) r
JOIN workflows w ON w.id = r.workflow_id
JOIN workflow_versions v ON v.id = w.current_version_id
WHERE r.queued > 0 AND w.enabled
  AND r.running < COALESCE((v.definition->'concurrency'->>'limit')::numeric, 'Infinity')
ORDER BY w.id
LIMIT $1;

-- name: NextQueuedRun :one
-- Call after LockWorkflow, when CountRunningRuns leaves a free slot. A run that is being
-- cancelled at this moment is passed over.
-- $1 workflow id
SELECT id
FROM runs
WHERE workflow_id = $1 AND status = 'queued'
ORDER BY priority DESC, created_at
LIMIT 1
FOR UPDATE SKIP LOCKED;

-- name: StartQueuedRun :one
-- The run follows the policy of now, and not that of the time when it began to wait.
-- $1 run id, $2 policy version id
UPDATE runs SET status = 'running', started_at = now(), policy_version_id = $2
WHERE id = $1 AND status = 'queued'
RETURNING id;

-- name: FinishRun :one
-- Called when the run's top scope (and its on_failure scope, if one ran) has finished. A run that
-- is still queued can only be cancelled, in one transaction with RequestCancel.
-- $1 run id, $2 status (success | failed | canceled), $3 output, $4 error
UPDATE runs
SET status = $2, output = $3, error = $4, finished_at = now()
WHERE id = $1 AND (status = 'running' OR (status = 'queued' AND $2 = 'canceled'))
RETURNING workflow_id;

-- name: FinishedRuns :many
-- Those of these runs that are over, for the webhooks that wait for the output.
-- $1 run ids
SELECT id, status, output, error
FROM runs
WHERE id = ANY($1::uuid[]) AND finished_at IS NOT NULL;

-- name: IsCancelRequested :one
-- $1 run id
SELECT (cancel_requested_at IS NOT NULL)::boolean AS cancel_requested FROM runs WHERE id = $1;


-- =====================================================================
-- Scopes
-- =====================================================================

-- name: CreateScope :exec
-- The top scope when a run starts ($3 NULL, $4 ''), or one opened by a container step.
-- $1 id, $2 run id, $3 parent step id, $4 path, $5 vars
INSERT INTO scopes (id, run_id, parent_step_id, path, vars)
VALUES ($1, $2, $3, $4, $5);

-- name: LockScope :one
-- Taken before deciding what a scope does next, so two workers that finish
-- steps of the same scope at the same moment take turns. Without it both can
-- look, each see the other's step still running, and leave the next step
-- waiting forever. Other scopes of the same run are not held up.
-- $1 scope id
SELECT id, run_id, parent_step_id, path, vars, status
FROM scopes
WHERE id = $1
FOR NO KEY UPDATE;

-- name: FindScope :one
-- Another scope of the same run, for what its steps left behind: on_failure reads the
-- steps and the error of the top scope. Takes no lock.
-- $1 run id, $2 path
SELECT id, status, vars, error
FROM scopes
WHERE run_id = $1 AND path = $2;

-- name: EnclosingScopes :many
-- A scope and all those around it, the innermost first: what the expressions in it can
-- read, and the scope that goes on when this one is closed. Takes no lock.
-- $1 scope id
WITH RECURSIVE around AS (
  SELECT s.id, s.parent_step_id, s.path, s.vars, s.status, 0 AS distance
  FROM scopes s
  WHERE s.id = $1
  UNION ALL
  SELECT s.id, s.parent_step_id, s.path, s.vars, s.status, a.distance + 1
  FROM around a
  JOIN steps opener ON opener.id = a.parent_step_id
  JOIN scopes s ON s.id = opener.scope_id
)
SELECT id, parent_step_id, path, vars, status
FROM around
ORDER BY distance;

-- name: ListStepsInScope :many
-- Without the outputs, which can be large: see ReadResults.
-- $1 scope id
SELECT id, step_key, path, kind, status, waiting_for, error
FROM steps
WHERE scope_id = $1
ORDER BY seq;

-- name: ReadResults :many
-- What expressions can read of the steps they name.
-- $1 scope ids, $2 step keys
SELECT scope_id, step_key, status, output, error
FROM steps
WHERE scope_id = ANY($1::uuid[]) AND step_key = ANY($2::text[]);

-- name: FailuresInScope :many
-- The steps of a scope that have failed, in the order of the log. The first one that failed
-- the scope is the cause.
-- $1 run id, $2 scope id
SELECT step_id
FROM events
WHERE run_id = $1 AND scope_id = $2 AND type = 'step.failed'
ORDER BY id;

-- name: FinishScope :one
-- When every step of the scope has finished. If parent_step_id comes back set,
-- follow with ChildFinished on it; if not, this was the run's own scope: FinishRun.
-- $1 scope id, $2 status (success | failed | canceled), $3 output, $4 error
UPDATE scopes
SET status = $2, output = $3, error = $4, finished_at = now()
WHERE id = $1 AND status = 'running'
RETURNING parent_step_id, run_id, path;

-- name: CountScopesOpened :one
-- How many scopes a container has opened so far: the next foreach item to start,
-- or the number of the next loop iteration.
-- $1 container step id
SELECT count(*) AS opened FROM scopes WHERE parent_step_id = $1;


-- =====================================================================
-- Steps
-- =====================================================================

-- name: InsertStep :exec
-- All steps of a scope are inserted as 'pending' when the scope starts.
-- Model turns and tool calls are inserted as they come up, already 'queued'
-- or 'waiting' for approval.
-- $1 id, $2 scope id, $3 run id, $4 step key, $5 path, $6 kind, $7 node, $8 node version,
-- $9 status, $10 waiting for, $11 rerun safe, $12 max attempts, $13 timeout, $14 lane,
-- $15 priority, $16 input
INSERT INTO steps (id, scope_id, run_id, step_key, path, kind, node, node_version,
                   status, waiting_for, rerun_safe, max_attempts, timeout, lane,
                   priority, input)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8,
        $9, $10, $11, $12, $13, $14,
        $15, $16);

-- name: QueueStep :one
-- $1 step id, $2 input with expressions resolved
UPDATE steps
SET status = 'queued', input = $2, run_at = now()
WHERE id = $1 AND status = 'pending'
RETURNING id;

-- name: SkipStep :one
-- The step's "if" was false, or a step it needs did not succeed.
-- $1 step id
UPDATE steps
SET status = 'skipped', finished_at = now()
WHERE id = $1 AND status = 'pending'
RETURNING id;

-- name: FailPendingStep :one
-- The step's expressions or parameters turned out to be wrong, so it cannot be queued.
-- It has had no attempt.
-- $1 step id, $2 error
UPDATE steps
SET status = 'failed', error = $2, finished_at = now()
WHERE id = $1 AND status = 'pending'
RETURNING id;

-- name: StopQueuedSteps :many
-- The scope has failed, so what is still in the queue must not start. A step that never
-- ran is skipped. One that was waiting for another attempt has failed, with the error it
-- has. Steps that are running are left alone. Call after LockScope.
-- $1 scope id
UPDATE steps
SET status = CASE WHEN attempt = 0 THEN 'skipped' ELSE 'failed' END, finished_at = now()
WHERE scope_id = $1 AND status = 'queued'
RETURNING id, path, status, attempt, error;

-- name: ClaimStep :one
-- The heart of the queue. Locks one due job, skipping any that another worker is
-- claiming at this instant, and hands it to this worker. No row means nothing to do.
-- The worker measures timeout on its own clock, from the moment of the claim. timeout_at is
-- in database time, for ExpireOverdueSteps.
-- $1 worker id, $2 lanes this worker serves
WITH next AS (
  SELECT id
  FROM steps
  WHERE status = 'queued'
    AND run_at <= now()
    AND lane = ANY($2::text[])
  ORDER BY priority DESC, run_at, seq
  LIMIT 1
  FOR UPDATE SKIP LOCKED
)
UPDATE steps s
SET status      = 'running',
    worker_id   = $1,
    attempt     = s.attempt + 1,
    started_at  = now(),
    last_ping   = now(),
    timeout_at  = now() + s.timeout,
    finished_at = NULL
FROM next
WHERE s.id = next.id
RETURNING s.id, s.scope_id, s.run_id, s.path, s.kind, s.node, s.attempt,
          s.max_attempts, s.restarts, s.input, s.timeout, s.timeout_at;

-- name: Heartbeat :one
-- Fenced. No row: the step was taken away (reaped, timed out or cancelled); stop work.
-- $1 step id, $2 worker id, $3 attempt
UPDATE steps s
SET last_ping = now()
WHERE s.id = $1 AND s.worker_id = $2 AND s.attempt = $3 AND s.status = 'running'
RETURNING (SELECT r.cancel_requested_at IS NOT NULL
           FROM runs r
           WHERE r.id = s.run_id)::boolean AS cancel_requested;

-- name: CompleteStep :one
-- Fenced by worker and attempt, so a late result from a worker that was presumed
-- dead cannot overwrite the result of the attempt that replaced it.
-- $1 step id, $2 worker id, $3 attempt, $4 output, $5 tokens in, $6 tokens out, $7 cost
UPDATE steps
SET status = 'success', output = $4, error = NULL, finished_at = now(),
    timeout_at = NULL, tokens_in = $5, tokens_out = $6, cost_usd = $7
WHERE id = $1 AND worker_id = $2 AND attempt = $3 AND status = 'running'
RETURNING scope_id, run_id, path;

-- name: FailStep :one
-- Fenced. Goes back to the queue when the error is retryable and attempts remain,
-- otherwise fails. Attempts lost to a dead worker do not count against the limit.
-- A step whose node is unsafe always has max_attempts 1 (constraint
-- steps_unsafe_runs_once), so it fails here whatever the error says.
-- $1 step id, $2 worker id, $3 attempt, $4 error, $5 retryable, $6 delay before the next attempt
UPDATE steps
SET status      = CASE WHEN $5::boolean AND attempt - restarts < max_attempts THEN 'queued' ELSE 'failed' END,
    run_at      = CASE WHEN $5::boolean AND attempt - restarts < max_attempts THEN now() + $6::interval ELSE run_at END,
    finished_at = CASE WHEN $5::boolean AND attempt - restarts < max_attempts THEN NULL ELSE now() END,
    worker_id   = CASE WHEN $5::boolean AND attempt - restarts < max_attempts THEN NULL ELSE worker_id END,
    error       = $4,
    last_ping   = NULL,
    timeout_at  = NULL
WHERE id = $1 AND worker_id = $2 AND attempt = $3 AND status = 'running'
RETURNING status, scope_id, run_id, path, attempt;

-- name: CancelStep :one
-- Fenced. The worker saw cancel_requested on a heartbeat and stopped the node.
-- $1 step id, $2 worker id, $3 attempt
UPDATE steps
SET status = 'canceled', finished_at = now(), last_ping = NULL, timeout_at = NULL
WHERE id = $1 AND worker_id = $2 AND attempt = $3 AND status = 'running'
RETURNING scope_id, run_id, path;

-- name: ReapLostSteps :many
-- Run every few seconds by any engine instance. A running step with no recent
-- heartbeat has lost its worker. If the node can safely run twice the step goes
-- back to the queue; otherwise it fails with code worker_lost and a person decides.
-- $1 silence that counts as lost (a few heartbeat intervals), $2 most restarts allowed per step
WITH lost AS (
  SELECT id, worker_id, (rerun_safe AND restarts < $2::int) AS requeue
  FROM steps
  WHERE status = 'running' AND last_ping < now() - $1::interval
  FOR UPDATE SKIP LOCKED
)
UPDATE steps s
SET status      = CASE WHEN lost.requeue THEN 'queued' ELSE 'failed' END,
    restarts    = s.restarts + CASE WHEN lost.requeue THEN 1 ELSE 0 END,
    run_at      = CASE WHEN lost.requeue THEN now() ELSE s.run_at END,
    worker_id   = CASE WHEN lost.requeue THEN NULL ELSE s.worker_id END,
    finished_at = CASE WHEN lost.requeue THEN NULL ELSE now() END,
    last_ping   = NULL,
    timeout_at  = NULL,
    error       = jsonb_build_object(
                    'code', 'worker_lost',
                    'message', 'worker ' || lost.worker_id || ' stopped responding',
                    'retryable', lost.requeue)
FROM lost
WHERE s.id = lost.id
RETURNING s.id, s.scope_id, s.run_id, s.path, s.status, s.attempt, s.restarts, lost.worker_id AS lost_worker;

-- name: ExpireOverdueSteps :many
-- Backstop for time limits. A worker enforces the limit itself and reports the failure;
-- this catches attempts that ran past it anyway. For containers see OverdueContainers.
-- $1 grace period on top of the limit
WITH overdue AS (
  SELECT id
  FROM steps
  WHERE timeout_at IS NOT NULL
    AND status = 'running'
    AND timeout_at < now() - $1::interval
  FOR UPDATE SKIP LOCKED
)
UPDATE steps s
SET status = 'failed', finished_at = now(), last_ping = NULL, timeout_at = NULL,
    error = jsonb_build_object('code', 'timeout', 'message', 'time limit reached', 'retryable', false)
FROM overdue
WHERE s.id = overdue.id
RETURNING s.id, s.scope_id, s.run_id, s.path, s.kind, s.attempt;

-- name: InsertStepLogs :exec
-- Stores a batch of lines in the order given. The two arrays have the same length: the
-- first line belongs to the first stream, and so on. In a transaction of its own, since
-- step logs are not part of the audit log.
-- $1 step id, $2 attempt, $3 streams (stdout | stderr | engine), $4 lines
INSERT INTO step_logs (step_id, attempt, stream, line)
SELECT $1::uuid, $2::integer, unnest($3::text[]), unnest($4::text[]);


-- =====================================================================
-- Containers, timers and other steps the engine moves along itself
-- =====================================================================

-- name: StartContainer :one
-- A foreach, loop, switch or agent starts waiting for the scopes it opens.
-- Also used by a loop to go from its delay into the next iteration, and by any container
-- that went on a timer to split its work. No row then means that it is not due yet, or that
-- another clock was faster.
-- $1 step id, $2 scopes to wait for (NULL for a loop, and after a timer), $3 input
UPDATE steps
SET status = 'waiting', waiting_for = 'children',
    expected_children = COALESCE($2, expected_children),
    input      = COALESCE(input, $3::jsonb),
    started_at = COALESCE(started_at, now()),
    timeout_at = COALESCE(timeout_at, now() + timeout)
WHERE id = $1
  AND (status = 'pending' OR (status = 'waiting' AND waiting_for = 'timer' AND run_at <= now()))
RETURNING id, expected_children, done_children;

-- name: ChildFinished :one
-- Fan-in. The counters are raised in one statement, so any number of
-- children can finish at once and none is lost. The caller completes the container when
-- done_children reaches expected_children.
-- $1 container step id, $2 whether the scope failed
UPDATE steps
SET done_children   = done_children + 1,
    failed_children = failed_children + CASE WHEN $2::boolean THEN 1 ELSE 0 END
WHERE id = $1 AND status = 'waiting' AND waiting_for = 'children'
RETURNING done_children, failed_children, expected_children, scope_id;

-- name: StartTimer :one
-- A wait step, the delay between two loop iterations, or a container that leaves the rest of
-- its work to another transaction. Nothing may be open inside it.
-- $1 step id, $2 when to wake
UPDATE steps
SET status = 'waiting', waiting_for = 'timer', run_at = $2,
    started_at = COALESCE(started_at, now())
WHERE id = $1
  AND (status = 'pending' OR (status = 'waiting' AND waiting_for = 'children'))
RETURNING id;

-- name: DueTimers :many
-- Takes no lock, because the run has to be locked first. So two clocks can see the same
-- timer: the one that gets no row from FinishWaitingStep or StartContainer was too late.
-- $1 batch size
SELECT id, scope_id, run_id, path, kind
FROM steps
WHERE status = 'waiting' AND waiting_for = 'timer' AND run_at <= now()
ORDER BY run_at
LIMIT $1;

-- name: OverdueContainers :many
-- Containers past their time limit, also a loop that is in its delay. No worker watches them,
-- so they get no grace period. Takes no lock, like DueTimers.
-- $1 batch size
SELECT id, scope_id, run_id, path, waiting_for
FROM steps
WHERE status = 'waiting' AND waiting_for IN ('children', 'timer') AND timeout_at <= now()
ORDER BY timeout_at
LIMIT $1;

-- name: ReadItem :one
-- One item of a foreach, from the input that StartContainer stored.
-- $1 step id, $2 position, from 0
SELECT (input->'items'->$2::int)::jsonb AS item
FROM steps
WHERE id = $1;

-- name: ForeachOutput :one
-- The outputs of all items in their order, with null for one that failed. They are only put
-- together if they are not too large: bytes says how large they are.
-- $1 step id, $2 most bytes
WITH size AS (
  SELECT COALESCE(sum(octet_length(i.output::text)), 0)::bigint AS bytes
  FROM scopes i
  WHERE i.parent_step_id = $1
)
SELECT size.bytes,
       CASE WHEN size.bytes <= $2::bigint THEN
         (SELECT COALESCE(jsonb_agg(o.output ORDER BY (o.vars->>'index')::int), '[]')
          FROM scopes o
          WHERE o.parent_step_id = $1)
       END::jsonb AS output
FROM size;

-- name: StopStepsInside :many
-- Closes what has not started in the scopes inside a container that ends early, at any
-- depth, and the containers and timers there. Steps that are running are left alone. As in
-- StopQueuedSteps, one that waits for another attempt has failed. Call under LockRun.
-- $1 run id, $2 how the paths in it begin: 'a[' for a foreach or a loop, 'a/' for a switch
UPDATE steps
SET status = CASE WHEN status = 'waiting' THEN 'canceled'
                  WHEN status = 'queued' AND attempt > 0 THEN 'failed'
                  ELSE 'skipped' END,
    waiting_for = NULL, finished_at = now(), timeout_at = NULL
WHERE run_id = $1 AND starts_with(path, $2) AND status IN ('pending', 'queued', 'waiting')
RETURNING id, scope_id, path, status, attempt, error;

-- name: CloseScopesInside :many
-- Follows StopStepsInside. Steps still running in these scopes finish on their own.
-- $1 run id, $2 as for StopStepsInside
UPDATE scopes
SET status = 'canceled', finished_at = now()
WHERE run_id = $1 AND starts_with(path, $2) AND status = 'running'
RETURNING id, path;

-- name: ListRunningInside :many
-- What still runs below a scope or a container, at any depth. Nothing that comes after may
-- start before this is empty. Call after LockScope.
-- $1 run id, $2 how the paths in it begin: an empty text for the whole run
SELECT path
FROM steps
WHERE run_id = $1 AND starts_with(path, $2) AND status = 'running';

-- name: FinishWaitingStep :one
-- Ends a step the engine was holding: a wait whose timer fired, a container whose
-- children are done or that ends early, an approval step that was decided.
-- $1 step id, $2 what it was waiting for, $3 status (success | failed | canceled), $4 output,
-- $5 error
UPDATE steps
SET status = $3, waiting_for = NULL, output = $4, error = $5,
    finished_at = now(), timeout_at = NULL
WHERE id = $1 AND status = 'waiting' AND waiting_for = $2
RETURNING scope_id, run_id, path;

-- name: AgentUsage :one
-- What an agent has spent so far, checked against its budget before each model turn.
-- $1 the agent's scope id
SELECT count(*) FILTER (WHERE kind = 'model_turn')              AS turns,
       count(*) FILTER (WHERE kind = 'tool_call')               AS tool_calls,
       (COALESCE(sum(tokens_in), 0) + COALESCE(sum(tokens_out), 0))::bigint AS tokens,
       COALESCE(sum(cost_usd), 0)::numeric                      AS cost_usd
FROM steps
WHERE scope_id = $1;


-- =====================================================================
-- Approvals
-- =====================================================================

-- name: HoldStepForApproval :one
-- The input is written here and cannot change afterwards, nor can the node (trigger
-- steps_freeze_input), so what the approver is shown is what will run.
-- $1 step id, $2 input with expressions resolved. NULL for an approval step, which runs nothing
UPDATE steps
SET status = 'waiting', waiting_for = 'approval', input = $2, started_at = now()
WHERE id = $1 AND status = 'pending'
RETURNING id;

-- name: InsertApproval :one
-- $1 id, $2 step id, $3 run id, $4 by policy, $5 by flow, $6 capabilities,
-- $7 approvers, $8 message, $9 details, for an approval step: otherwise the input of the step is
-- what the approver is shown, $10 how long until it expires, $11 agent and $12 tool, for a tool call
INSERT INTO approvals (id, step_id, run_id, by_policy, by_flow, capabilities,
                       approvers, message, details, expires_at, agent, tool)
VALUES ($1, $2, $3, $4, $5, $6,
        $7, $8, $9, now() + $10::interval, $11, $12)
RETURNING expires_at;

-- name: FindRememberedApproval :one
-- The answer that lets this call run without asking. No row: ask.
-- $1 run id, $2 agent, $3 tool
SELECT id
FROM approvals
WHERE run_id = $1 AND agent = $2 AND tool = $3 AND remember
LIMIT 1;

-- name: ListPendingApprovals :many
-- What waits for an answer, the most urgent first. Without what will run: see GetApproval.
-- $1 most rows
SELECT a.id, r.workflow_id, a.run_id, s.path, s.kind, s.node, a.by_policy, a.by_flow,
       a.capabilities, a.tool, a.requested_at, a.expires_at
FROM approvals a
JOIN runs r  ON r.id = a.run_id
JOIN steps s ON s.id = a.step_id
WHERE a.status = 'pending' AND a.expires_at > now()
ORDER BY a.expires_at, a.id
LIMIT $1;

-- name: GetApproval :one
-- One request with what will run, which is the input of the step itself and no copy of it. Takes
-- no lock: DecideApproval says whether an answer still counts.
-- $1 approval id
SELECT a.id, r.workflow_id, a.run_id, a.step_id, s.scope_id, s.path, s.kind, s.node, s.input,
       a.by_policy, a.by_flow, a.capabilities, a.agent, a.tool, a.message, a.details, a.status,
       a.requested_at, a.expires_at, (a.expires_at <= now())::boolean AS overdue,
       a.decided_at, u.username AS decided_by, a.comment
FROM approvals a
JOIN runs r  ON r.id = a.run_id
JOIN steps s ON s.id = a.step_id
LEFT JOIN users u ON u.id = a.decided_by
WHERE a.id = $1;

-- name: DecideApproval :one
-- Call after LockRun and LockUser. No row means the decision did not count: already decided,
-- expired, or this user is disabled or does not hold a role that may decide. The time that counts
-- is when the transaction began.
-- $1 approval id, $2 decision (approved | denied), $3 user id, $4 comment, $5 whether later calls of
-- the same tool do not ask. Only for a tool call, and only if approved
UPDATE approvals a
SET status = $2, decided_at = now(), decided_by = $3, comment = $4, remember = $5
WHERE a.id = $1
  AND a.status = 'pending'
  AND a.expires_at > now()
  AND $2 IN ('approved', 'denied')
  AND EXISTS (SELECT 1
              FROM users u
              WHERE u.id = $3 AND u.disabled_at IS NULL AND u.role = ANY(a.approvers))
RETURNING a.step_id, a.run_id, a.decided_at;

-- name: ListSameTool :many
-- Other calls of the tool that were waiting when it was approved for good. Call under LockRun.
-- $1 run id, $2 agent, $3 tool
SELECT a.id, a.step_id, s.scope_id, s.path
FROM approvals a
JOIN steps s ON s.id = a.step_id
WHERE a.run_id = $1 AND a.agent = $2 AND a.tool = $3 AND a.status = 'pending' AND a.expires_at > now()
ORDER BY s.seq;

-- name: ReleaseApprovedStep :one
-- A gated node or tool call goes to the queue. An approval step ends with FinishWaitingStep,
-- because it has an output.
-- $1 step id
UPDATE steps
SET status = 'queued', waiting_for = NULL, run_at = now()
WHERE id = $1 AND status = 'waiting' AND waiting_for = 'approval' AND kind IN ('node', 'tool_call')
RETURNING scope_id, run_id, path, status;

-- name: RejectStep :one
-- $1 step id, $2 error code (denied | timed_out), $3 message
UPDATE steps
SET status = 'failed', waiting_for = NULL, finished_at = now(),
    error = jsonb_build_object('code', $2::text, 'message', $3::text, 'retryable', false)
WHERE id = $1 AND status = 'waiting' AND waiting_for = 'approval'
RETURNING scope_id, run_id, path;

-- name: DueApprovals :many
-- No answer in time counts as a denial. Takes no lock, like DueTimers.
-- $1 batch size
SELECT a.id, a.step_id, a.run_id, s.scope_id, s.path
FROM approvals a
JOIN steps s ON s.id = a.step_id
WHERE a.status = 'pending' AND a.expires_at <= now()
ORDER BY a.expires_at
LIMIT $1;

-- name: ExpireApproval :one
-- Call after LockRun. No row: it was answered or closed just before, or another clock was faster.
-- $1 approval id
UPDATE approvals
SET status = 'timed_out', decided_at = now()
WHERE id = $1 AND status = 'pending' AND expires_at <= now()
RETURNING step_id, run_id;


-- =====================================================================
-- Schedules
-- =====================================================================

-- name: TryClockLock :one
-- Optional. With it, one engine instance at a time does the clock's work.
-- Without it LockSchedule and the dedupe key still prevent double starts.
SELECT pg_try_advisory_xact_lock(hashtextextended('engine.clock', 0)) AS locked;

-- name: DueSchedules :many
-- Takes no lock, because the workflow has to be locked first, as a save does. So two clocks can
-- see the same schedule: LockSchedule says who was first.
-- db_now is returned so the engine works out missed slots against the database clock.
-- $1 batch size
SELECT t.workflow_id, t.trigger_id, t.next_fire_at, now()::timestamptz AS db_now
FROM trigger_state t
JOIN workflows w ON w.id = t.workflow_id
WHERE t.type = 'schedule' AND t.enabled AND w.enabled AND t.next_fire_at <= now()
ORDER BY t.next_fire_at
LIMIT $1;

-- name: LockSchedule :one
-- Call after LockWorkflow. No row: another clock was faster, or the trigger was changed, removed
-- or switched off. next_fire_at can differ from what DueSchedules gave.
-- $1 workflow id, $2 trigger id
SELECT t.next_fire_at
FROM trigger_state t
JOIN workflows w ON w.id = t.workflow_id
WHERE t.workflow_id = $1 AND t.trigger_id = $2
  AND t.type = 'schedule' AND t.enabled AND w.enabled AND t.next_fire_at <= now()
FOR UPDATE OF t;

-- name: AdvanceSchedule :exec
-- $1 workflow id, $2 trigger id, $3 next slot, $4 the slot that a run was made for, or NULL when
-- slots were only skipped
UPDATE trigger_state
SET next_fire_at = $3, last_fire_at = COALESCE($4, last_fire_at)
WHERE workflow_id = $1 AND trigger_id = $2;


-- =====================================================================
-- Cancelling
-- =====================================================================

-- name: RequestCancel :one
-- Call after LockRun. No row: the run has finished, or is being cancelled already.
-- $1 run id
UPDATE runs
SET cancel_requested_at = now()
WHERE id = $1 AND status IN ('queued', 'running') AND cancel_requested_at IS NULL
RETURNING id;

-- name: CancelOpenSteps :many
-- Everything that has not started is cancelled at once, in one transaction with
-- RequestCancel, CancelPendingApprovals and CancelOpenScopes. Steps that are running
-- learn of it at their next heartbeat and report CancelStep. When CountRunningSteps
-- reaches zero the run is over: FinishRun with status canceled.
-- $1 run id
UPDATE steps
SET status = 'canceled', waiting_for = NULL, finished_at = now(), timeout_at = NULL
WHERE run_id = $1 AND status IN ('pending', 'queued', 'waiting')
RETURNING id, scope_id, path, kind;

-- name: CancelOpenScopes :many
-- Nothing new will start in them. Steps still running in them finish on their own.
-- $1 run id
UPDATE scopes
SET status = 'canceled', finished_at = now()
WHERE run_id = $1 AND status = 'running'
RETURNING id, path;

-- name: CountRunningSteps :one
-- Call after LockRun, or two workers that stop at the same moment each count the other and
-- neither finishes the run.
-- $1 run id
SELECT count(*) AS running FROM steps WHERE run_id = $1 AND status = 'running';

-- name: CancelPendingApprovals :many
-- The requests of a run whose steps do not wait any more. Follows every statement that closes
-- steps: CancelOpenSteps, StopStepsInside, and FinishWaitingStep for a step beside one that failed.
-- $1 run id
UPDATE approvals a
SET status = 'canceled', decided_at = now()
FROM steps s
WHERE a.run_id = $1 AND a.status = 'pending' AND s.id = a.step_id AND s.status <> 'waiting'
RETURNING a.id, a.step_id, s.scope_id, s.path;


-- =====================================================================
-- Events
-- =====================================================================

-- name: EnsureEventPartitions :one
-- Called at start-up and once a day. Makes sure this month and the next $1 months
-- have a partition in the event log. Returns how many it had to create.
SELECT ensure_event_partitions($1::int) AS created;

-- name: AppendEvent :exec
-- $1 type, $2 run id, $3 scope id, $4 step id, $5 actor type, $6 actor id, $7 data
INSERT INTO events (type, run_id, scope_id, step_id, actor_type, actor_id, data)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: RunHistory :many
-- Everything that happened in one run, oldest first. Still answers after the run is pruned.
-- $1 run id
SELECT id, at, type, scope_id, step_id, actor_type, actor_id, data
FROM events
WHERE run_id = $1
ORDER BY id;


-- =====================================================================
-- Notifications (the engine's own pings)
-- =====================================================================

-- name: InsertNotification :exec
-- $1 kind, $2 payload, $3 approval id, $4 run id
INSERT INTO notifications (kind, payload, approval_id, run_id)
VALUES ($1, $2, $3, $4);

-- name: ClaimNotifications :many
-- Takes a batch and pushes its next attempt into the future, which acts as a lease:
-- if the sender dies mid-send, the row comes due again by itself.
-- $1 batch size, $2 lease
WITH due AS (
  SELECT id
  FROM notifications
  WHERE status = 'pending' AND next_attempt_at <= now()
  ORDER BY id
  LIMIT $1
  FOR UPDATE SKIP LOCKED
)
UPDATE notifications n
SET attempts = n.attempts + 1, next_attempt_at = now() + $2::interval
FROM due
WHERE n.id = due.id
RETURNING n.id, n.kind, n.channel, n.payload, n.attempts;

-- name: MarkNotificationSent :one
-- No row: another sender has taken the ping since, or what became of it is stored already,
-- because the connection broke just after the first report. Write no event then.
-- $1 notification id, $2 attempts, as ClaimNotifications returned it
UPDATE notifications
SET status = 'sent', sent_at = now(), last_error = NULL
WHERE id = $1 AND attempts = $2 AND status = 'pending'
RETURNING run_id;

-- name: MarkNotificationFailed :one
-- No row: as for MarkNotificationSent. The status is failed after the last attempt.
-- $1 notification id, $2 error text, $3 delay before the next attempt, $4 most attempts,
-- $5 attempts, as ClaimNotifications returned it
UPDATE notifications
SET last_error      = $2,
    status          = CASE WHEN attempts >= $4::int THEN 'failed' ELSE 'pending' END,
    next_attempt_at = now() + $3::interval
WHERE id = $1 AND attempts = $5 AND status = 'pending'
RETURNING status, run_id;


-- =====================================================================
-- Workers
-- =====================================================================

-- name: RegisterWorker :exec
-- $1 worker id, $2 hostname, $3 pid, $4 engine version, $5 lanes
INSERT INTO workers (id, hostname, pid, engine_version, lanes)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (id) DO UPDATE
SET hostname = EXCLUDED.hostname, pid = EXCLUDED.pid, engine_version = EXCLUDED.engine_version,
    lanes = EXCLUDED.lanes, started_at = now(), last_seen_at = now(), stopped_at = NULL;

-- name: WorkerSeen :exec
-- $1 worker id
UPDATE workers SET last_seen_at = now() WHERE id = $1;

-- name: WorkerStopped :exec
-- $1 worker id
UPDATE workers SET stopped_at = now() WHERE id = $1;


-- =====================================================================
-- Retention (off unless the engine is configured to prune)
-- =====================================================================

-- name: PruneRuns :many
-- Removes finished runs with their scopes, steps, step output, logs and approvals.
-- The events table is untouched: the timeline of a pruned run is still there.
-- $1 how old, $2 batch size
DELETE FROM runs
WHERE id IN (SELECT id
             FROM runs
             WHERE status IN ('success', 'failed', 'canceled', 'skipped')
               AND finished_at < now() - $1::interval
             ORDER BY finished_at
             LIMIT $2)
RETURNING id;
