-- 001_init.sql
-- Workflow engine: initial schema. PostgreSQL 14 or newer (tested on 16).
-- Run as wf_owner, after 000_roles.sql.
--
-- Reading guide
--   Definitions   workflows, workflow_versions, workflow_layouts
--   Execution     runs, scopes, steps (the steps table is also the queue), step_logs
--   Gates         policy_versions, approvals
--   Audit         events (append-only, one partition per month)
--   Triggers      trigger_state
--   Plumbing      users, credentials, workers, notifications
--
-- Conventions
--   * Status columns are text with a CHECK, not ENUM types, so adding a value is a one-line migration.
--   * The engine generates run, step and approval ids (UUIDs; version 7 keeps them in time order),
--     so it can refer to a row before inserting it.
--   * Every "is it due" comparison uses the database clock, never a worker's clock.
--   * runs, scopes and steps hold the current state. events is the history: one line per thing
--     that happened. State is never rebuilt from events.

BEGIN;

-- =====================================================================
-- Guard functions
-- =====================================================================

-- Rejects any change. Attached to tables whose rows must never change.
CREATE FUNCTION forbid_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION '% on "%" is not allowed: its rows are immutable', TG_OP, TG_TABLE_NAME
    USING ERRCODE = 'restrict_violation';
END
$$;

-- A finished run, scope or step stays finished. Retrying a failed run creates a new run.
CREATE FUNCTION forbid_reopen() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.status IN ('success', 'failed', 'skipped', 'canceled') AND NEW.status <> OLD.status THEN
    RAISE EXCEPTION '"%" row % is finished (%) and cannot become %',
      TG_TABLE_NAME, OLD.id, OLD.status, NEW.status
      USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN NEW;
END
$$;

-- A step's input is fixed once the step leaves 'pending'.
-- This is what makes an approval mean something: the input shown to the
-- approver is the input the worker receives.
CREATE FUNCTION freeze_step_input() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.status <> 'pending' AND NEW.input IS DISTINCT FROM OLD.input THEN
    RAISE EXCEPTION 'input of step % is fixed once it leaves pending', OLD.id
      USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN NEW;
END
$$;

-- Wakes idle workers when a job is queued. Workers LISTEN on 'step_queued'
-- and still poll every few seconds, in case a notification is missed.
CREATE FUNCTION notify_step_queued() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_notify('step_queued', NEW.lane);
  RETURN NULL;
END
$$;

-- =====================================================================
-- Users
-- First build: exactly one row, the admin. The table exists from day one
-- so every approval and event can record a real user id.
-- =====================================================================

CREATE TABLE users (
  id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  username      text NOT NULL UNIQUE,
  role          text NOT NULL DEFAULT 'admin' CHECK (role IN ('admin')),
  password_hash text,
  created_at    timestamptz NOT NULL DEFAULT now(),
  disabled_at   timestamptz
);

-- =====================================================================
-- Definitions
-- =====================================================================

CREATE TABLE workflows (
  id                 text PRIMARY KEY CHECK (id ~ '^[a-z][a-z0-9_-]{0,62}$'),
  current_version_id bigint,                        -- foreign key added below
  enabled            boolean NOT NULL DEFAULT true, -- false: triggers do not fire and manual starts are refused
  archived_at        timestamptz,                   -- hidden in the UI. Workflows are never deleted: runs point at them.
  created_at         timestamptz NOT NULL DEFAULT now(),
  updated_at         timestamptz NOT NULL DEFAULT now()
);

-- One row per saved definition. Never updated or deleted: a run keeps the version it started with.
CREATE TABLE workflow_versions (
  id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  workflow_id   text    NOT NULL REFERENCES workflows(id),
  version       integer NOT NULL CHECK (version >= 1),
  definition    jsonb   NOT NULL,              -- the JSON document with its ui blocks removed
  sha256        text    NOT NULL,              -- of the definition; a save that changes nothing creates no version
  node_versions jsonb   NOT NULL DEFAULT '{}', -- module -> version the definition was validated against
  created_by    uuid REFERENCES users(id),
  created_at    timestamptz NOT NULL DEFAULT now(),
  UNIQUE (workflow_id, version)
);

ALTER TABLE workflows
  ADD CONSTRAINT workflows_current_version_fk
  FOREIGN KEY (current_version_id) REFERENCES workflow_versions(id);

CREATE TRIGGER workflow_versions_immutable
  BEFORE UPDATE OR DELETE ON workflow_versions
  FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER workflow_versions_no_truncate
  BEFORE TRUNCATE ON workflow_versions
  FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- Canvas layout for a version: the ui blocks taken out of the definition.
-- Kept apart and mutable, so dragging a box on the canvas does not create a new version.
-- The engine never reads it. Export puts it back into the JSON document.
CREATE TABLE workflow_layouts (
  version_id bigint PRIMARY KEY REFERENCES workflow_versions(id),
  ui         jsonb NOT NULL,
  updated_at timestamptz NOT NULL DEFAULT now()
);

-- =====================================================================
-- Policy: which capabilities need approval
-- Versioned and immutable, like definitions. The highest version is current.
-- Every run records the policy version it ran under.
-- =====================================================================

CREATE TABLE policy_versions (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  version    integer NOT NULL UNIQUE CHECK (version >= 1),
  document   jsonb   NOT NULL,
  created_by uuid REFERENCES users(id),
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TRIGGER policy_versions_immutable
  BEFORE UPDATE OR DELETE ON policy_versions
  FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER policy_versions_no_truncate
  BEFORE TRUNCATE ON policy_versions
  FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- =====================================================================
-- Credentials
-- Encrypted by the engine with a key that is not stored in the database.
-- Definitions and step inputs refer to a credential by name only.
-- =====================================================================

CREATE TABLE credentials (
  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name       text NOT NULL UNIQUE CHECK (name ~ '^[a-z][a-z0-9_]{0,62}$'),
  type       text NOT NULL,          -- module.credential_type, for example ssh.key
  ciphertext bytea NOT NULL,
  key_id     text  NOT NULL,         -- which encryption key sealed it, so keys can be rotated
  created_by uuid REFERENCES users(id),
  created_at timestamptz NOT NULL DEFAULT now(),
  rotated_at timestamptz
);

-- =====================================================================
-- Workers
-- One row per worker process, for the UI and for naming a lost worker.
-- Whether a job is still alive is tracked on the step itself (steps.last_ping).
-- =====================================================================

CREATE TABLE workers (
  id             text PRIMARY KEY,                    -- chosen by the worker at start-up
  hostname       text NOT NULL,
  pid            integer,
  engine_version text NOT NULL,
  lanes          text[] NOT NULL DEFAULT '{default}', -- which lanes it claims from; see steps.lane
  started_at     timestamptz NOT NULL DEFAULT now(),
  last_seen_at   timestamptz NOT NULL DEFAULT now(),
  stopped_at     timestamptz
);

-- =====================================================================
-- Runs
-- One row per execution of a workflow: what a person or a trigger started,
-- and what the run list in the UI shows. Nothing else lives here.
-- Deleting a run removes its scopes, steps, logs and approvals.
-- =====================================================================

CREATE TABLE runs (
  id                  uuid PRIMARY KEY,
  workflow_id         text   NOT NULL REFERENCES workflows(id),
  version_id          bigint NOT NULL REFERENCES workflow_versions(id),
  policy_version_id   bigint NOT NULL REFERENCES policy_versions(id),
  status              text NOT NULL
                      CHECK (status IN ('queued', 'running', 'success', 'failed', 'canceled', 'skipped')),
                      -- queued: waiting for a concurrency slot. skipped: dropped by a concurrency limit.
                      -- A run paused on an approval or a timer is still 'running'; its step is the one waiting.
  lane                text NOT NULL DEFAULT 'default',     -- copied to every step; 'timed' for scheduled starts
  priority            smallint NOT NULL DEFAULT 50 CHECK (priority BETWEEN 0 AND 100),
  trigger_id          text,                                -- NULL for manual starts
  dedupe_key          text UNIQUE,                         -- 'sched:<workflow>:<trigger>:<slot>' or 'hook:<workflow>:<trigger>:<delivery id>'
  scheduled_for       timestamptz,                         -- the slot a scheduled run belongs to; compare with started_at
  input               jsonb NOT NULL DEFAULT '{}',
  output              jsonb,
  error               jsonb,
  cancel_requested_at timestamptz,                         -- workers see it at their next heartbeat
  created_by          uuid REFERENCES users(id),
  created_at          timestamptz NOT NULL DEFAULT now(),
  started_at          timestamptz,
  finished_at         timestamptz
);

CREATE INDEX runs_by_workflow ON runs (workflow_id, created_at DESC);
CREATE INDEX runs_active      ON runs (workflow_id) WHERE status IN ('queued', 'running');

CREATE TRIGGER runs_no_reopen
  BEFORE UPDATE OF status ON runs
  FOR EACH ROW EXECUTE FUNCTION forbid_reopen();

-- =====================================================================
-- Scopes
-- A scope is one list of steps being worked through. Every run has a top
-- scope (path ''), created when the run starts. Each container step opens
-- more of them: one per foreach item, one per loop iteration, one for the
-- chosen switch branch, one for an agent's conversation. Scopes are internal
-- structure: the UI lists runs, and shows scopes only inside a run.
--
-- Each scope is advanced and locked on its own, so two parallel branches
-- never wait for each other.
--
--   path                    opened by
--   ''                      the run itself (parent_step_id is NULL)
--   '@on_failure'           the workflow's on_failure block (parent_step_id is NULL;
--                           '@' cannot appear in a step id, so it cannot clash)
--   'check_hosts[2]'        a foreach step, item 2; or a loop step, iteration 2
--   'escalate/still_full'   a switch step, the case that matched
--   'triage'                an agent step
-- =====================================================================

CREATE TABLE scopes (
  id             uuid PRIMARY KEY,
  run_id         uuid NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  parent_step_id uuid,                               -- the container step that opened it; foreign key added below
  path           text NOT NULL DEFAULT '',
  vars           jsonb,                              -- the item and index, or the loop iteration
  status         text NOT NULL DEFAULT 'running'
                 CHECK (status IN ('running', 'success', 'failed', 'canceled')),
  output         jsonb,
  error          jsonb,
  created_at     timestamptz NOT NULL DEFAULT now(),
  finished_at    timestamptz,
  UNIQUE (run_id, path),
  CHECK ((parent_step_id IS NULL) = (path IN ('', '@on_failure')))
);

CREATE INDEX scopes_by_parent ON scopes (parent_step_id) WHERE parent_step_id IS NOT NULL;

CREATE TRIGGER scopes_no_reopen
  BEFORE UPDATE OF status ON scopes
  FOR EACH ROW EXECUTE FUNCTION forbid_reopen();

-- =====================================================================
-- Steps: run state and the queue in one table
-- One row per step instance. A row with status 'queued' is a job waiting
-- for a worker. Nodes, model turns and tool calls are run by workers.
-- Containers, approvals and waits are moved along by the engine and are never queued.
--
-- Keys the engine generates. They live only in an agent's scope, where no
-- step from a definition is ever stored, so they cannot clash with one:
--   turn_<n>          the n-th model call of an agent
--   call_<n>_<k>      the k-th tool call requested by turn n
-- =====================================================================

CREATE TABLE steps (
  id                uuid PRIMARY KEY,
  scope_id          uuid NOT NULL REFERENCES scopes(id) ON DELETE CASCADE,  -- the list of steps it belongs to
  run_id            uuid NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  seq               bigint GENERATED ALWAYS AS IDENTITY, -- creation order; puts an agent's turns and calls in sequence
  step_key          text NOT NULL,                       -- the id from the definition, or a generated key (see above)
  path              text NOT NULL,                       -- scope path + '/' + step key, for example check_hosts[2]/df
  kind              text NOT NULL
                    CHECK (kind IN ('node', 'switch', 'foreach', 'loop', 'agent', 'approval', 'wait',
                                    'model_turn', 'tool_call')),
  node              text,                                -- module.node, for kinds node and tool_call
  node_version      text,                                -- module version that ran it
  status            text NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending', 'queued', 'running', 'waiting',
                                      'success', 'failed', 'skipped', 'canceled')),
  waiting_for       text CHECK (waiting_for IN ('approval', 'timer', 'children')),
  rerun_safe        boolean NOT NULL DEFAULT false,      -- true when the node's manifest says safe or keyed. false: never run a second time.
  max_attempts      integer NOT NULL DEFAULT 1 CHECK (max_attempts >= 1),  -- from the retry policy; always 1 when rerun_safe is false
  attempt           integer NOT NULL DEFAULT 0,          -- incremented at each claim. Also the fencing token for results.
  restarts          integer NOT NULL DEFAULT 0,          -- claims lost to a dead worker; these do not use up max_attempts
  lane              text NOT NULL DEFAULT 'default',
  priority          smallint NOT NULL DEFAULT 50 CHECK (priority BETWEEN 0 AND 100),
  run_at            timestamptz NOT NULL DEFAULT now(),  -- queued: not before this (retry backoff). Waiting on a timer: wake at this.
  timeout           interval,                            -- time limit per attempt; for a container, for the whole container
  timeout_at        timestamptz,                         -- the deadline, set when the attempt or the container starts
  worker_id         text,
  started_at        timestamptz,
  last_ping         timestamptz,                         -- heartbeat from the worker running it
  finished_at       timestamptz,
  expected_children integer,                             -- containers: scopes to wait for. NULL for loops.
  done_children     integer NOT NULL DEFAULT 0,
  failed_children   integer NOT NULL DEFAULT 0,
  input             jsonb,                               -- resolved parameters; credentials stay as names. Fixed once set.
  output            jsonb,
  error             jsonb,                               -- {code, message, retryable}
  tokens_in         bigint,                              -- model turns only; summed for agent budgets
  tokens_out        bigint,
  cost_usd          numeric(12, 6),
  created_at        timestamptz NOT NULL DEFAULT now(),
  UNIQUE (scope_id, step_key),
  UNIQUE (run_id, path),                                 -- run_id + path is also the idempotency key handed to nodes
  CHECK ((status = 'waiting') = (waiting_for IS NOT NULL)),
  CHECK (status <> 'running' OR worker_id IS NOT NULL),
  CHECK (kind NOT IN ('node', 'tool_call') OR node IS NOT NULL),
  -- A step whose node is unsafe gets one attempt: no retry after an error and no
  -- re-queue after a lost worker. To relax this later, drop this one constraint.
  CONSTRAINT steps_unsafe_runs_once CHECK (rerun_safe OR max_attempts = 1)
);

-- The queue. It only holds waiting jobs, so it stays small however much history builds up.
CREATE INDEX steps_queue    ON steps (priority DESC, run_at, seq) WHERE status = 'queued';
-- For the reaper: running steps whose worker stopped pinging.
CREATE INDEX steps_running  ON steps (last_ping) WHERE status = 'running';
-- For the clock: timers that are due.
CREATE INDEX steps_timers   ON steps (run_at) WHERE status = 'waiting' AND waiting_for = 'timer';
-- For the clock: attempts and containers past their deadline.
CREATE INDEX steps_deadline ON steps (timeout_at) WHERE timeout_at IS NOT NULL AND status IN ('running', 'waiting');

ALTER TABLE scopes
  ADD CONSTRAINT scopes_parent_step_fk
  FOREIGN KEY (parent_step_id) REFERENCES steps(id) ON DELETE CASCADE;

CREATE TRIGGER steps_no_reopen
  BEFORE UPDATE OF status ON steps
  FOR EACH ROW EXECUTE FUNCTION forbid_reopen();
CREATE TRIGGER steps_freeze_input
  BEFORE UPDATE OF input ON steps
  FOR EACH ROW EXECUTE FUNCTION freeze_step_input();
CREATE TRIGGER steps_notify_insert
  AFTER INSERT ON steps
  FOR EACH ROW WHEN (NEW.status = 'queued')
  EXECUTE FUNCTION notify_step_queued();
CREATE TRIGGER steps_notify_update
  AFTER UPDATE OF status ON steps
  FOR EACH ROW WHEN (NEW.status = 'queued' AND OLD.status <> 'queued')
  EXECUTE FUNCTION notify_step_queued();

-- Output of a step as it runs. Not part of the audit log, so it may be pruned.
CREATE TABLE step_logs (
  id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  step_id uuid NOT NULL REFERENCES steps(id) ON DELETE CASCADE,
  attempt integer NOT NULL,
  at      timestamptz NOT NULL DEFAULT clock_timestamp(),
  stream  text NOT NULL CHECK (stream IN ('stdout', 'stderr', 'engine')),
  line    text NOT NULL
);
CREATE INDEX step_logs_by_step ON step_logs (step_id, id);

-- =====================================================================
-- Approvals
-- One request per gated step. The step waits (status 'waiting',
-- waiting_for 'approval') until the request is decided or expires.
-- =====================================================================

CREATE TABLE approvals (
  id           uuid PRIMARY KEY,
  step_id      uuid NOT NULL UNIQUE REFERENCES steps(id) ON DELETE CASCADE,
  run_id       uuid NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
  by_policy    boolean NOT NULL DEFAULT false,     -- the engine's policy required it
  by_flow      boolean NOT NULL DEFAULT false,     -- the flow's author required it
  capabilities text[]  NOT NULL DEFAULT '{}',      -- the labels that tripped the policy
  approvers    text[]  NOT NULL DEFAULT '{admin}', -- roles that may decide
  message      text    NOT NULL,
  details      jsonb   NOT NULL DEFAULT '{}',      -- what will run: node, target, resolved parameters
  status       text    NOT NULL DEFAULT 'pending'
               CHECK (status IN ('pending', 'approved', 'denied', 'timed_out', 'canceled')),
  requested_at timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL,               -- reaching it counts as a denial
  decided_at   timestamptz,
  decided_by   uuid REFERENCES users(id),
  comment      text,
  CHECK (by_policy OR by_flow),
  CHECK ((status IN ('approved', 'denied')) = (decided_by IS NOT NULL)),
  CHECK ((status = 'pending') = (decided_at IS NULL))
);
CREATE INDEX approvals_pending ON approvals (expires_at) WHERE status = 'pending';

-- =====================================================================
-- Events: the append-only audit log
-- One row per thing that happened: a run was created, a step was queued,
-- claimed, finished, an approval was asked for and decided, a worker was
-- lost. Written by the engine in the same transaction as the change.
-- An event says that something happened and who did it. It is not the
-- result of a node: that is the step's output, stored on the step.
--
-- No foreign keys, on purpose: the log outlives the rows it describes.
-- Ids are handed out at insert, not at commit, so a reader that tails the
-- table by id should stay a second or two behind the newest row.
--
-- One partition per calendar month (UTC), named events_YYYY_MM. Rows can
-- never be changed or deleted. The only way to free space is for the owner
-- to drop a whole finished month with drop_events_month(), which first
-- writes an event saying so.
-- =====================================================================

CREATE SEQUENCE events_id_seq AS bigint;

CREATE TABLE events (
  id         bigint NOT NULL DEFAULT nextval('events_id_seq'),
  at         timestamptz NOT NULL DEFAULT clock_timestamp(),
  type       text NOT NULL,      -- run.created, step.queued, step.claimed, step.succeeded, step.failed,
                                 -- approval.requested, approval.decided, worker.lost, policy.changed, ...
  run_id     uuid,
  scope_id   uuid,
  step_id    uuid,
  actor_type text NOT NULL CHECK (actor_type IN ('engine', 'worker', 'user', 'agent', 'trigger', 'operator')),
  actor_id   text,               -- user id, worker id, agent step path, trigger id, or database role
  data       jsonb NOT NULL DEFAULT '{}',
  PRIMARY KEY (id, at)
) PARTITION BY RANGE (at);

ALTER SEQUENCE events_id_seq OWNED BY events.id;

CREATE INDEX events_by_run  ON events (run_id, id);
CREATE INDEX events_by_type ON events (type, id);

CREATE TRIGGER events_append_only
  BEFORE UPDATE OR DELETE ON events
  FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER events_no_truncate
  BEFORE TRUNCATE ON events
  FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();

-- Makes sure this month and the next few have a partition. The engine calls
-- it at start-up and once a day. It runs with the owner's rights, because
-- only the owner of a table can add a partition to it, and it can do nothing else.
CREATE FUNCTION ensure_event_partitions(months_ahead integer DEFAULT 3) RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp
SET lock_timeout = '5s'
AS $$
DECLARE
  first_month date := date_trunc('month', now() AT TIME ZONE 'UTC')::date;
  m    date;
  part text;
  made integer := 0;
BEGIN
  IF months_ahead IS NULL OR months_ahead < 0 OR months_ahead > 24 THEN
    RAISE EXCEPTION 'months_ahead must be between 0 and 24';
  END IF;
  PERFORM pg_advisory_xact_lock(hashtextextended('events.partitions', 0));
  FOR i IN 0..months_ahead LOOP
    m    := (first_month + make_interval(months => i))::date;
    part := 'events_' || to_char(m, 'YYYY_MM');
    IF to_regclass('public.' || part) IS NULL THEN
      EXECUTE format(
        'CREATE TABLE public.%I PARTITION OF public.events FOR VALUES FROM (%L) TO (%L)',
        part,
        to_char(m, 'YYYY-MM-DD') || ' 00:00:00+00',
        to_char((m + interval '1 month')::date, 'YYYY-MM-DD') || ' 00:00:00+00');
      made := made + 1;
    END IF;
  END LOOP;
  RETURN made;
END
$$;

-- Frees space by removing one finished month of the log. Owner only: the
-- engine's role may not run it. The removal is itself recorded in the log.
-- Returns the number of events removed.
CREATE FUNCTION drop_events_month(month date) RETURNS bigint
LANGUAGE plpgsql
SET search_path = pg_catalog, public, pg_temp
AS $$
DECLARE
  m    date := date_trunc('month', month)::date;
  part text := 'events_' || to_char(m, 'YYYY_MM');
  n    bigint;
BEGIN
  IF m >= date_trunc('month', now() AT TIME ZONE 'UTC')::date THEN
    RAISE EXCEPTION 'only a month that has ended can be dropped';
  END IF;
  IF to_regclass('public.' || part) IS NULL THEN
    RAISE EXCEPTION 'there is no partition %', part;
  END IF;
  EXECUTE format('SELECT count(*) FROM public.%I', part) INTO n;
  INSERT INTO events (type, actor_type, actor_id, data)
  VALUES ('log.month_dropped', 'operator', session_user,
          jsonb_build_object('month', to_char(m, 'YYYY-MM'), 'events', n));
  EXECUTE format('DROP TABLE public.%I', part);
  RETURN n;
END
$$;

REVOKE ALL ON FUNCTION ensure_event_partitions(integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION drop_events_month(date)         FROM PUBLIC;

SELECT ensure_event_partitions(3);

-- =====================================================================
-- Trigger state
-- Rebuilt from the definition whenever a version becomes current.
-- =====================================================================

CREATE TABLE trigger_state (
  workflow_id    text NOT NULL REFERENCES workflows(id),
  trigger_id     text NOT NULL,
  type           text NOT NULL CHECK (type IN ('schedule', 'webhook')),
  enabled        boolean NOT NULL DEFAULT true,
  next_fire_at   timestamptz,     -- schedules: the next slot, as an instant
  last_fire_at   timestamptz,
  webhook_method text,
  webhook_path   text,
  PRIMARY KEY (workflow_id, trigger_id),
  CHECK (type <> 'schedule' OR next_fire_at IS NOT NULL),
  CHECK (type <> 'webhook'  OR (webhook_method IS NOT NULL AND webhook_path IS NOT NULL))
);
CREATE INDEX trigger_state_due ON trigger_state (next_fire_at) WHERE type = 'schedule' AND enabled;
CREATE UNIQUE INDEX trigger_state_route ON trigger_state (webhook_method, webhook_path) WHERE type = 'webhook';

-- =====================================================================
-- Notifications: outbox for the engine's own pings
-- Written in the same transaction as the thing they announce, then sent
-- with retries by the engine itself. Never routed through a workflow.
-- =====================================================================

CREATE TABLE notifications (
  id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  kind            text NOT NULL CHECK (kind IN ('approval_requested', 'worker_lost', 'run_failed')),
  channel         text NOT NULL DEFAULT 'discord',
  payload         jsonb NOT NULL,
  approval_id     uuid REFERENCES approvals(id) ON DELETE SET NULL,
  run_id          uuid,
  status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'sent', 'failed')),
  attempts        integer NOT NULL DEFAULT 0,
  next_attempt_at timestamptz NOT NULL DEFAULT now(),
  last_error      text,
  created_at      timestamptz NOT NULL DEFAULT now(),
  sent_at         timestamptz
);
CREATE INDEX notifications_due ON notifications (next_attempt_at) WHERE status = 'pending';

-- =====================================================================
-- What the engine may do
-- The engine connects as wf_engine, a member of engine_app, never as the
-- owner. It can append to the log and to the versioned tables but cannot
-- change or remove what is there. The triggers above are the second lock:
-- they also stop the owner, and a privilege granted by mistake.
-- =====================================================================

GRANT SELECT, INSERT, UPDATE         ON users, workflows, workflow_layouts, scopes, steps, approvals TO engine_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON credentials, workers, runs, trigger_state, notifications TO engine_app;
GRANT SELECT, INSERT, DELETE         ON step_logs TO engine_app;
GRANT SELECT, INSERT                 ON events, workflow_versions, policy_versions TO engine_app;
GRANT USAGE                          ON SEQUENCE events_id_seq TO engine_app;
GRANT EXECUTE                        ON FUNCTION ensure_event_partitions(integer) TO engine_app;

COMMIT;
