-- 002_approvals.sql
-- Approvals (M6). Run as wf_owner, after 001_init.sql.
--
--   * Remembered approvals (D9): once a person has approved an agent's use of a tool, later
--     calls of that tool by that agent in the same run do not ask again.
--   * What the approver was shown is what runs: a step keeps its node and its input once it has
--     left pending, and a request and its answer never change.
--
-- Engines that are running may stay up while this is applied. It takes short locks on steps and
-- approvals, and fills in nothing.

BEGIN;

-- =====================================================================
-- Remembered approvals
-- The approval itself is the memory, so there is no second table that could
-- disagree with it. It ends with the run, and is removed with it.
-- =====================================================================

ALTER TABLE approvals
  ADD COLUMN agent    text,    -- tool calls only: the path of the agent in the definition, so without
                               -- the numbers of a run: each/triage, and not each[2]/triage
  ADD COLUMN tool     text,    -- tool calls only: the name the agent knows it by. One node can be two tools
  ADD COLUMN remember boolean NOT NULL DEFAULT false, -- later calls of this tool by this agent do not ask
  ADD CONSTRAINT approvals_tool_has_agent CHECK ((agent IS NULL) = (tool IS NULL)),
  ADD CONSTRAINT approvals_remember_tools CHECK (NOT remember OR (status = 'approved' AND tool IS NOT NULL));

-- For the memory, for closing the requests of a run, and for pruning runs.
CREATE INDEX approvals_by_run ON approvals (run_id);

-- =====================================================================
-- What was shown is what runs
-- =====================================================================

-- Replaces the function of 001, which kept the input only. The node could still be changed, and
-- a step could go back to pending and get another input there.
CREATE OR REPLACE FUNCTION freeze_step_input() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.status <> 'pending'
     AND (NEW.status = 'pending' OR NEW.input IS DISTINCT FROM OLD.input
          OR NEW.kind <> OLD.kind OR NEW.node IS DISTINCT FROM OLD.node) THEN
    RAISE EXCEPTION 'what step % runs is fixed once it leaves pending', OLD.id
      USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN NEW;
END
$$;

DROP TRIGGER steps_freeze_input ON steps;
CREATE TRIGGER steps_freeze_input
  BEFORE UPDATE OF status, kind, node, input ON steps
  FOR EACH ROW EXECUTE FUNCTION freeze_step_input();

-- A request is answered once, and is never changed besides that.
CREATE FUNCTION freeze_approval() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  IF OLD.status <> 'pending'
     OR (NEW.id, NEW.step_id, NEW.run_id, NEW.by_policy, NEW.by_flow, NEW.capabilities, NEW.approvers,
         NEW.message, NEW.details, NEW.requested_at, NEW.expires_at, NEW.agent, NEW.tool)
        IS DISTINCT FROM
        (OLD.id, OLD.step_id, OLD.run_id, OLD.by_policy, OLD.by_flow, OLD.capabilities, OLD.approvers,
         OLD.message, OLD.details, OLD.requested_at, OLD.expires_at, OLD.agent, OLD.tool) THEN
    RAISE EXCEPTION 'approval % can only be answered, and only once', OLD.id
      USING ERRCODE = 'restrict_violation';
  END IF;
  RETURN NEW;
END
$$;

CREATE TRIGGER approvals_freeze
  BEFORE UPDATE ON approvals
  FOR EACH ROW EXECUTE FUNCTION freeze_approval();

COMMIT;
