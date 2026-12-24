package db_test

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"testing"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/spec"
	"github.com/jackc/pgx/v5/pgtype"
)

// Every statement in queries.sql parses and type-checks.
func TestStatementsPrepare(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		b := must(fs.ReadFile(spec.FS, "db/queries.sql"))
		starts := regexp.MustCompile(`(?m)^-- name: (\w+) :(?:one|many|exec)$`).FindAllSubmatchIndex(b, -1)
		var bad []string
		for i, m := range starts {
			end := len(b)
			if i+1 < len(starts) {
				end = starts[i+1][0]
			}
			if _, err := e.conn.Prepare(e.ctx, "", string(b[m[0]:end])); err != nil {
				bad = append(bad, fmt.Sprintf("%s: %v", b[m[2]:m[3]], err))
			}
		}
		e.check(fmt.Sprintf("%d statements prepared", len(starts)), len(starts) > 0 && bad == nil, bad)
	})
}

// Append-only log and immutable versions.
func TestAppendOnly(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		owner := testdb.Owner(t, e.cfg)
		done(e.q.AppendEvent(e.ctx, db.AppendEventParams{Type: "test.event", ActorType: "engine", Column7: []byte(`{"n": 1}`)}))
		events := func() int { return val[int](e, e.conn, `SELECT count(*) FROM events WHERE type = 'test.event'`) }
		e.check("engine can append an event", events() == 1)
		for _, c := range []struct{ table, update string }{
			{"events", `UPDATE events SET type = 'x'`},
			{"workflow_versions", `UPDATE workflow_versions SET sha256 = 'x'`},
			{"policy_versions", `UPDATE policy_versions SET document = '{"a": 1}'`},
		} {
			remove, truncate := "DELETE FROM "+c.table, "TRUNCATE "+c.table+" CASCADE"
			e.check("engine role: UPDATE "+c.table+" refused (no privilege)", e.raises(e.conn, c.update) == noPrivilege)
			e.check("engine role: DELETE "+c.table+" refused (no privilege)", e.raises(e.conn, remove) == noPrivilege)
			e.check("engine role: TRUNCATE "+c.table+" refused (no privilege)", e.raises(e.conn, truncate) == noPrivilege)
			e.check("owner: UPDATE "+c.table+" refused by trigger", e.raises(owner, c.update) == restrict)
			e.check("owner: DELETE "+c.table+" refused by trigger", e.raises(owner, remove) == restrict)
			e.check("owner: TRUNCATE "+c.table+" refused by trigger", e.raises(owner, truncate) == restrict)
		}
		e.check("rows still there", events() == 1 && val[int](e, e.conn, `SELECT count(*) FROM workflow_versions`) == 1)
		e.check("engine role cannot create tables", e.raises(e.conn, `CREATE TABLE sneaky (x int)`) == noPrivilege)
		e.check("engine role cannot disable the trigger",
			e.raises(e.conn, `ALTER TABLE events DISABLE TRIGGER events_append_only`) == noPrivilege)
		e.check("engine role cannot drop the table", e.raises(e.conn, `DROP TABLE events`) == noPrivilege)
	})
}

// The event log by month.
func TestEventPartitions(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		owner := testdb.Owner(t, e.cfg)
		done(e.q.AppendEvent(e.ctx, db.AppendEventParams{Type: "test.event", ActorType: "engine", Column7: []byte(`{}`)}))
		this := val[string](e, e.conn, `SELECT 'events_' || to_char(now() AT TIME ZONE 'UTC', 'YYYY_MM')`)
		parts := val[[]string](e, owner, `SELECT array_agg(c.relname::text ORDER BY c.relname) FROM pg_inherits i
			JOIN pg_class c ON c.oid = i.inhrelid WHERE i.inhparent = 'events'::regclass`)
		e.check("the migration made this month and the next three", len(parts) == 4 && parts[0] == this, parts)
		e.check("new events land in this month's partition",
			val[int](e, owner, `SELECT count(*) FROM `+this+` WHERE type = 'test.event'`) == 1)
		e.check("engine role cannot read or change a partition directly",
			e.raises(e.conn, `SELECT * FROM `+this) == noPrivilege &&
				e.raises(e.conn, `UPDATE `+this+` SET type = 'x'`) == noPrivilege &&
				e.raises(e.conn, `DELETE FROM `+this) == noPrivilege &&
				e.raises(e.conn, `TRUNCATE `+this) == noPrivilege &&
				e.raises(e.conn, `DROP TABLE `+this) == noPrivilege)
		e.check("owner: UPDATE and DELETE straight on a partition refused by the same trigger",
			e.raises(owner, `UPDATE `+this+` SET type = 'x'`) == restrict &&
				e.raises(owner, `DELETE FROM `+this) == restrict)

		made := must(e.q.EnsureEventPartitions(e.ctx, 6))
		again := must(e.q.EnsureEventPartitions(e.ctx, 6))
		e.check("the engine can add the months ahead, and asking twice adds nothing", made == 3 && again == 0, made, again)
		var asks []<-chan result[int32]
		for range 4 {
			_, q := e.engine()
			asks = append(asks, start(func() (int32, error) { return q.EnsureEventPartitions(e.ctx, 8) }))
		}
		var total int32
		var errs []error
		for _, ask := range asks {
			n, err := finish(ask)
			total += n
			if err != nil {
				errs = append(errs, err)
			}
		}
		e.check("four engines asking at once: no errors, each month made once", errs == nil && total == 2, total, errs)
		e.check("asking for an absurd number of months is refused",
			e.raises(e.conn, `SELECT ensure_event_partitions(500)`) == raised)
		last := val[string](e, owner, `SELECT max(c.relname::text) FROM pg_inherits i
			JOIN pg_class c ON c.oid = i.inhrelid WHERE i.inhparent = 'events'::regclass`)
		triggers := val[int](e, owner, `SELECT count(*) FROM pg_trigger WHERE tgrelid = $1::text::regclass
			AND tgname = 'events_append_only'`, last)
		indexes := val[int](e, owner, `SELECT count(*) FROM pg_indexes WHERE tablename = $1`, last)
		e.check("a month added later has the append-only trigger and all three indexes",
			triggers == 1 && indexes == 3, last, triggers, indexes)
		e.check("the engine role cannot drop a month",
			e.raises(e.conn, `SELECT drop_events_month('2025-01-01')`) == noPrivilege)
		e.check("an event dated in a month with no partition is refused, not misfiled",
			e.raises(owner, `INSERT INTO events (at, type, actor_type) VALUES ('2020-06-01', 'old', 'engine')`) == checkViolation)

		e.exec(owner, `CREATE TABLE events_2025_01 PARTITION OF events
			FOR VALUES FROM ('2025-01-01 00:00:00+00') TO ('2025-02-01 00:00:00+00')`)
		oldRun := uuid()
		e.exec(owner, `INSERT INTO events (at, type, run_id, actor_type)
			SELECT unnest(ARRAY['2025-01-03 00:00:00+00', '2025-01-17 00:00:00+00', '2025-01-31 23:59:59+00']::timestamptz[]),
			'old.event', $1, 'engine'`, oldRun)
		events := func() int { return val[int](e, e.conn, `SELECT count(*) FROM events`) }
		before := events()
		e.check("old events are read through the one events table", len(must(e.q.RunHistory(e.ctx, oldRun))) == 3)
		e.check("the current month cannot be dropped",
			e.raises(owner, `SELECT drop_events_month((now() AT TIME ZONE 'UTC')::date)`) == raised)
		e.check("a month that does not exist cannot be dropped",
			e.raises(owner, `SELECT drop_events_month('2019-03-01')`) == raised)
		n := val[int](e, owner, `SELECT drop_events_month('2025-01-15')`)
		e.check("the owner drops a finished month; its three events are gone",
			n == 3 && len(must(e.q.RunHistory(e.ctx, oldRun))) == 0 &&
				val[bool](e, owner, `SELECT to_regclass('public.events_2025_01') IS NULL`), n)
		var actorType, actorID string
		var data []byte
		done(e.conn.QueryRow(e.ctx, `SELECT actor_type, actor_id, data FROM events WHERE type = 'log.month_dropped'`).
			Scan(&actorType, &actorID, &data))
		e.check("the log records that the month was dropped, by whom, and how many events",
			actorType == "operator" && actorID == "wf_owner" && sameJSON(data, `{"month": "2025-01", "events": 3}`),
			actorType, actorID, string(data))
		e.check("every other event is still there", events() == before-3+1)
	})
}

// Pruning old runs keeps the history.
func TestRetention(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		each := e.step(e.q, r.top, "each", kind("foreach"), pending)
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: each, ExpectedChildren: count(1)}))
		item := e.scope(e.q, r, each, "each[0]", []byte(`{"item": "db1", "index": 0}`))
		df := e.step(e.q, item, "df", path("each[0]/df"), pending)
		ask := e.hold(e.q, df, r, []byte(`{}`))
		done(e.q.InsertNotification(e.ctx, db.InsertNotificationParams{Kind: "approval_requested", Column2: []byte(`{}`), ApprovalID: ask, RunID: r.id}))
		e.exec(e.conn, `INSERT INTO step_logs (step_id, attempt, stream, line) VALUES ($1, 1, 'stdout', 'hello')`, df)
		done(e.q.AppendEvent(e.ctx, db.AppendEventParams{Type: "run.created", RunID: r.id, ScopeID: r.top.id, ActorType: "user", ActorID: text(e.user.String()), Column7: []byte(`{}`)}))
		done(e.q.AppendEvent(e.ctx, db.AppendEventParams{Type: "approval.requested", RunID: r.id, ScopeID: item.id, StepID: df, ActorType: "engine", Column7: []byte(`{}`)}))
		e.decide(ask, "denied", e.user)
		must(e.q.RejectStep(e.ctx, db.RejectStepParams{ID: df, Column2: "denied"}))

		denied, childFailed, stepFailed := []byte(`{"code": "denied"}`), []byte(`{"code": "child_failed"}`), []byte(`{"code": "step_failed"}`)
		inner := must(e.q.FinishScope(e.ctx, db.FinishScopeParams{ID: item.id, Status: "failed", Column4: denied}))
		child := must(e.q.ChildFinished(e.ctx, db.ChildFinishedParams{ID: each, Column2: true}))
		container := must(e.q.FinishWaitingStep(e.ctx, db.FinishWaitingStepParams{ID: each, WaitingFor: text("children"), Status: "failed", Column5: childFailed}))
		outer := must(e.q.FinishScope(e.ctx, db.FinishScopeParams{ID: r.top.id, Status: "failed", Column4: stepFailed}))
		finished := must(e.q.FinishRun(e.ctx, db.FinishRunParams{ID: r.id, Status: "failed", Column4: stepFailed}))
		e.check("a failure travels up: scope, the step that opened it, the top scope, the run",
			inner.ParentStepID == each && child.DoneChildren == 1 && child.FailedChildren == 1 &&
				container.ScopeID == r.top.id && !outer.ParentStepID.Valid && outer.RunID == r.id && finished == workflow)
		e.check("finishing a scope twice returns no row",
			maybe(e.q.FinishScope(e.ctx, db.FinishScopeParams{ID: item.id, Status: "success"})) == nil)

		keep := e.run()
		must(e.q.FinishRun(e.ctx, db.FinishRunParams{ID: keep.id, Status: "success"}))
		prune := func() []pgtype.UUID {
			return must(e.q.PruneRuns(e.ctx, db.PruneRunsParams{Column1: pgtype.Interval{Days: 30, Valid: true}, Limit: 100}))
		}
		e.check("a recent run is not pruned", len(prune()) == 0)
		e.exec(e.conn, `UPDATE runs SET finished_at = now() - interval '90 days' WHERE id = $1`, r.id)
		e.check("the engine role has no DELETE on steps or approvals",
			e.raises(e.conn, `DELETE FROM steps WHERE id = $1`, df) == noPrivilege &&
				e.raises(e.conn, `DELETE FROM approvals WHERE id = $1`, ask) == noPrivilege)
		pruned := prune()
		e.check("the old run is pruned", slices.Equal(pruned, []pgtype.UUID{r.id}), pruned)
		left := val[[]int64](e, e.conn, `SELECT ARRAY[
			(SELECT count(*) FROM runs WHERE id = $1), (SELECT count(*) FROM scopes WHERE run_id = $1),
			(SELECT count(*) FROM steps WHERE run_id = $1), (SELECT count(*) FROM approvals WHERE run_id = $1),
			(SELECT count(*) FROM step_logs WHERE step_id = $2)]`, r.id, df)
		e.check("its scopes, steps, approvals and logs went with it", slices.Equal(left, []int64{0, 0, 0, 0, 0}), left)
		var types []string
		for _, h := range must(e.q.RunHistory(e.ctx, r.id)) {
			types = append(types, h.Type)
		}
		e.check("its events are all still in the log", slices.Equal(types, []string{"run.created", "approval.requested"}), types)
		e.check("the sent ping survives, detached from the approval",
			val[int](e, e.conn, `SELECT count(*) FROM notifications WHERE run_id = $1 AND approval_id IS NULL`, r.id) == 1)
		e.check("the other run is untouched", val[int](e, e.conn, `SELECT count(*) FROM runs WHERE id = $1`, keep.id) == 1)
		e.check("a workflow with runs or versions cannot be deleted by the engine role",
			e.raises(e.conn, `DELETE FROM workflows WHERE id = $1`, workflow) == noPrivilege)
	})
}
