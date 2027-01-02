package db_test

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Constraints.
func TestConstraints(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		a := e.step(e.q, r.top, "a", pending)
		insert := func(key, path, kind string, node any, status string, waitingFor any) string {
			return e.raises(e.conn, `INSERT INTO steps (id, scope_id, run_id, step_key, path, kind, node, status, waiting_for)
				VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8)`, r.top.id, r.id, key, path, kind, node, status, waitingFor)
		}
		e.check("same step key twice in one scope refused", insert("a", "other", "node", "x.y", "pending", nil) == uniqueViolation)
		e.check("same path twice in one run refused", insert("b", "a", "node", "x.y", "pending", nil) == uniqueViolation)
		e.check("waiting without a reason refused", insert("c", "c", "wait", nil, "waiting", nil) == checkViolation)
		e.check("a reason without waiting refused", insert("d", "d", "wait", nil, "pending", "timer") == checkViolation)
		e.check("running without a worker refused", insert("e", "e", "node", "x.y", "running", nil) == checkViolation)
		e.check("node step without a node refused", insert("f", "f", "node", nil, "pending", nil) == checkViolation)
		e.check("unknown status refused", insert("g", "g", "node", "x.y", "exploded", nil) == checkViolation)
		e.check("unknown kind refused", insert("h", "h", "teleport", nil, "pending", nil) == checkViolation)

		open := func(parent any, path string) string {
			return e.raises(e.conn, `INSERT INTO scopes (id, run_id, parent_step_id, path) VALUES (gen_random_uuid(), $1, $2, $3)`,
				r.id, parent, path)
		}
		e.check("a second top scope for one run refused", open(nil, "") == uniqueViolation)
		e.check("a scope that no step opened must be the top or the on_failure scope", open(nil, "each[0]") == checkViolation)
		e.check("a scope opened by a step cannot take a reserved path", open(a, "@on_failure") == checkViolation)
		e.check("the on_failure scope is accepted, once",
			open(nil, "@on_failure") == "" && open(nil, "@on_failure") == uniqueViolation)
		set := func(status string) string {
			return e.raises(e.conn, `UPDATE scopes SET status = $2 WHERE run_id = $1 AND path = '@on_failure'`, r.id, status)
		}
		e.check("a finished scope cannot be reopened", set("canceled") == "" && set("running") == restrict)
		e.check("workflow id with capitals refused", e.raises(e.conn, `INSERT INTO workflows (id) VALUES ('Bad Id')`) == checkViolation)
		e.check("priority outside 0-100 refused", e.raises(e.conn, `UPDATE runs SET priority = 101 WHERE id = $1`, r.id) == checkViolation)
	})
}

// Finished stays finished; input is fixed once set.
func TestNoReopenAndFrozenInput(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		s := e.step(e.q, r.top, "done", pending)
		queue := db.QueueStepParams{ID: s, Input: []byte(`{"command": "df -h"}`)}
		e.check("queued with its input", maybe(e.q.QueueStep(e.ctx, queue)) != nil)
		e.check("changing the input of a queued step refused",
			e.raises(e.conn, `UPDATE steps SET input = '{"command": "rm -rf /"}' WHERE id = $1`, s) == restrict)
		c := e.claim("w")
		e.check("changing the input of a running step refused",
			e.raises(e.conn, `UPDATE steps SET input = '{}' WHERE id = $1`, s) == restrict)
		e.complete(c, "w", `{}`)
		e.check("a finished step cannot be queued again",
			e.raises(e.conn, `UPDATE steps SET status = 'queued' WHERE id = $1`, s) == restrict)
		e.check("the worker still received the original input", sameJSON(c.Input, `{"command": "df -h"}`), string(c.Input))
		must(e.q.FinishRun(e.ctx, db.FinishRunParams{ID: r.id, Status: "success"}))
		e.check("a finished run cannot be set running again",
			e.raises(e.conn, `UPDATE runs SET status = 'running' WHERE id = $1`, r.id) == restrict)
		e.check("FinishRun on a finished run returns no row",
			maybe(e.q.FinishRun(e.ctx, db.FinishRunParams{ID: r.id, Status: "failed"})) == nil)
	})
}

// Approvals.
func TestApprovals(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		gated := e.step(e.q, r.top, "cleanup", pending)
		const input = `{"host": "db1", "command": "journalctl --vacuum-size=500M"}`

		// All or nothing: the step, the request and the ping are one transaction.
		ask := func(q *db.Queries) pgtype.UUID {
			id := e.hold(q, gated, r, []byte(input))
			done(q.InsertNotification(e.ctx, db.InsertNotificationParams{Kind: "approval_requested", Payload: []byte(`{}`), ApprovalID: id, RunID: r.id}))
			done(q.AppendEvent(e.ctx, db.AppendEventParams{Type: "approval.requested", RunID: r.id, ScopeID: r.top.id, StepID: gated, ActorType: "engine", Data: []byte(`{}`)}))
			return id
		}
		tx, q := e.begin(e.conn)
		ask(q)
		done(tx.Rollback(e.ctx))
		e.check("a crash mid-request leaves no half state", e.stepStatus(gated) == "pending" && val[bool](e, e.conn,
			`SELECT NOT EXISTS (SELECT 1 FROM approvals) AND NOT EXISTS (SELECT 1 FROM notifications) AND NOT EXISTS (SELECT 1 FROM events)`))
		tx, q = e.begin(e.conn)
		first := ask(q)
		done(tx.Commit(e.ctx))
		e.check("step is waiting for approval, and a ping is queued", e.waitsFor(gated) == "waiting:approval" &&
			val[int](e, e.conn, `SELECT count(*) FROM notifications WHERE approval_id = $1 AND status = 'pending'`, first) == 1)
		e.check("a waiting step is not handed to a worker", e.claim("w") == nil)
		e.check("its input cannot be swapped while it waits",
			e.raises(e.conn, `UPDATE steps SET input = '{"command": "rm -rf /"}' WHERE id = $1`, gated) == restrict)
		e.check("a second request for the same step refused",
			codeOf(e.q.InsertApproval(e.ctx, approval(gated, r))) == uniqueViolation)

		e.check("unknown user cannot decide", e.decide(first, "approved", uuid()) == nil)
		off := val[pgtype.UUID](e, e.conn, `INSERT INTO users (username, disabled_at) VALUES ('old_admin', now()) RETURNING id`)
		e.check("disabled user cannot decide", e.decide(first, "approved", off) == nil)
		others := approval(e.step(e.q, r.top, "for_others", pending), r)
		others.Approvers = []string{"operator"}
		must(e.q.InsertApproval(e.ctx, others))
		e.check("a user whose role is not among the approvers cannot decide", e.decide(others.ID, "approved", e.user) == nil)
		e.check("only approved or denied are accepted as decisions", e.decide(first, "canceled", e.user) == nil)
		// "Nothing that is shown can change while it waits" and the rest of what 002 adds is in
		// approvals_test.go.
		d := e.decide(first, "approved", e.user)
		e.check("admin approves", d != nil && d.StepID == gated)
		e.check("a second decision does not count", e.decide(first, "denied", e.user) == nil)
		released := maybe(e.q.ReleaseApprovedStep(e.ctx, gated))
		e.check("approved node step goes to the queue", released != nil && released.Status == "queued")
		c := e.claim("w")
		e.check("the worker receives exactly the approved input", c != nil && c.ID == gated && sameJSON(c.Input, input))
		e.complete(c, "w", `{}`)

		// Denial
		s2 := e.step(e.q, r.top, "cleanup2", pending)
		e.decide(e.hold(e.q, s2, r, []byte(input)), "denied", e.user)
		rejected := e.reject(s2, "denied", "denied by admin: no")
		e.check("denied step fails with code denied and never runs", rejected != nil && e.stepStatus(s2) == "failed" &&
			sameJSON(val[[]byte](e, e.conn, `SELECT error FROM steps WHERE id = $1`, s2), `{"code": "denied", "message": "denied by admin: no", "retryable": false}`) &&
			e.claim("w") == nil)

		// Expiry
		s3 := e.step(e.q, r.top, "cleanup3", pending)
		slow := e.requested(s3, r, func(p *db.InsertApprovalParams) { p.Column10 = span(500 * time.Millisecond) })
		e.check("not expired yet: the clock finds nothing",
			len(must(e.q.DueApprovals(e.ctx, 10))) == 0 && maybe(e.q.ExpireApproval(e.ctx, slow)) == nil)
		time.Sleep(600 * time.Millisecond)
		listed := slices.ContainsFunc(must(e.q.ListPendingApprovals(e.ctx, 10)), func(a db.ListPendingApprovalsRow) bool { return a.ID == slow })
		e.check("approving after the deadline does not count", e.decide(slow, "approved", e.user) == nil &&
			must(e.q.GetApproval(e.ctx, slow)).Overdue && !listed, listed)
		due := must(e.q.DueApprovals(e.ctx, 10))
		expired := maybe(e.q.ExpireApproval(e.ctx, slow))
		e.check("the clock marks it timed out, once", slices.Equal(due, []db.DueApprovalsRow{{ID: slow, StepID: s3, RunID: r.id, ScopeID: r.top.id, Path: "cleanup3"}}) &&
			expired != nil && *expired == db.ExpireApprovalRow{StepID: s3, RunID: r.id} &&
			maybe(e.q.ExpireApproval(e.ctx, slow)) == nil && len(must(e.q.DueApprovals(e.ctx, 10))) == 0, due, expired)
		e.reject(s3, "timed_out", "nobody answered in time")
		e.check("timed-out step fails with code timed_out", e.stepError(s3) == "timed_out")

		// Approve and deny clicked at the same instant
		s5 := e.step(e.q, r.top, "cleanup5", pending)
		race := e.hold(e.q, s5, r, []byte(input))
		c1, _ := e.engine()
		_, q2 := e.engine()
		tx, q = e.begin(c1)
		yes := maybe(q.DecideApproval(e.ctx, db.DecideApprovalParams{ID: race, Status: "approved", DecidedBy: e.user}))
		deny := start(func() (db.DecideApprovalRow, error) {
			return q2.DecideApproval(e.ctx, db.DecideApprovalParams{ID: race, Status: "denied", DecidedBy: e.user})
		})
		blocked := waiting(deny)
		done(tx.Commit(e.ctx))
		no := maybe(finish(deny))
		e.check("approve and deny at the same instant: the first one counts, the second does not",
			yes != nil && blocked && no == nil &&
				val[string](e, e.conn, `SELECT status FROM approvals WHERE id = $1`, race) == "approved")

		// The approval step kind
		s4 := e.step(e.q, r.top, "confirm", kind("approval"), pending)
		confirm := e.hold(e.q, s4, r, nil)
		e.decide(confirm, "approved", e.user)
		e.check("an approval step is never queued", maybe(e.q.ReleaseApprovedStep(e.ctx, s4)) == nil)
		finished := maybe(e.q.FinishWaitingStep(e.ctx, db.FinishWaitingStepParams{
			ID: s4, WaitingFor: text("approval"), Status: "success", Output: []byte(`{"decision": "approved"}`),
		}))
		e.check("an approval step succeeds when approved, with an output", finished != nil &&
			val[string](e, e.conn, `SELECT status || ':' || (output->>'decision') FROM steps WHERE id = $1`, s4) == "success:approved")
		// The original asks this for a step that already has a request, which could
		// be refused for that reason instead.
		noReason := approval(e.step(e.q, r.top, "no_reason", pending), r)
		noReason.ByPolicy = false
		e.check("approval with neither policy nor flow as its reason refused",
			codeOf(e.q.InsertApproval(e.ctx, noReason)) == checkViolation)
		nameless := e.hold(e.q, e.step(e.q, r.top, "nameless", pending), r, []byte(input))
		e.check("an approved row must name who decided",
			e.raises(e.conn, `UPDATE approvals SET status = 'approved', decided_at = now() WHERE id = $1`, nameless) == checkViolation)
	})
}

// Deciding what runs next: two steps of one scope finish at the same moment.
func TestAdvance(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		connA, _ := e.engine()
		connB, _ := e.engine()
		type pair struct {
			r      *run
			z, opt pgtype.UUID
			ca, cb *db.ClaimStepRow
			qa, qb *db.Queries
			endA   func()
			endB   func()
		}
		// begin has x and y both reported as done, in two transactions still open.
		begin := func() pair {
			var p pair
			p.r = e.run()
			e.step(e.q, p.r.top, "x")
			e.step(e.q, p.r.top, "y")
			p.z = e.step(e.q, p.r.top, "z", pending)     // needs x and y
			p.opt = e.step(e.q, p.r.top, "opt", pending) // needs x and y; its "if" is false
			p.ca, p.cb = e.claim("wx"), e.claim("wy")
			ta, qa := e.begin(connA)
			tb, qb := e.begin(connB)
			p.qa, p.qb = qa, qb
			p.endA = func() { done(ta.Commit(e.ctx)) }
			p.endB = func() { done(tb.Commit(e.ctx)) }
			must(qa.CompleteStep(e.ctx, completion(p.ca, "wx", `{}`)))
			must(qb.CompleteStep(e.ctx, completion(p.cb, "wy", `{}`)))
			return p
		}
		statuses := func(q *db.Queries, r *run) (map[string]string, error) {
			rows, err := q.ListStepsInScope(e.ctx, r.top.id)
			out := map[string]string{}
			for _, s := range rows {
				out[s.StepKey] = s.Status
			}
			return out, err
		}
		// decide queues z if this worker can see that both x and y are done.
		decide := func(q *db.Queries, p pair) (bool, error) {
			st, err := statuses(q, p.r)
			if err != nil || st["x"] != "success" || st["y"] != "success" {
				return false, err
			}
			if _, err := q.QueueStep(e.ctx, db.QueueStepParams{ID: p.z, Input: []byte(`{"from": "advance"}`)}); err != nil {
				return false, err
			}
			_, err = q.SkipStep(e.ctx, p.opt)
			return true, err
		}

		p := begin()
		didA, didB := must(decide(p.qa, p)), must(decide(p.qb, p))
		p.endA()
		p.endB()
		e.check("without LockScope the next step is never queued (this is the bug the lock prevents)",
			!didA && !didB && e.stepStatus(p.z) == "pending", didA, didB)

		p = begin()
		must(p.qa.LockScope(e.ctx, p.r.top.id))
		didA = must(decide(p.qa, p))
		second := start(func() (bool, error) {
			if _, err := p.qb.LockScope(e.ctx, p.r.top.id); err != nil {
				return false, err
			}
			return decide(p.qb, p)
		})
		e.check("the second worker waits its turn", waiting(second))
		// Another scope of the same run must not be held up by the lock.
		other, otherQ := e.engine()
		each := e.step(e.q, p.r.top, "each", kind("foreach"), pending)
		began := time.Now()
		child := e.scope(otherQ, p.r, each, "each[0]", []byte(`{"item": "db1", "index": 0}`))
		tx, q := e.begin(other)
		must(q.LockScope(e.soon(), child.id))
		e.step(q, child, "df", path("each[0]/df"))
		done(tx.Commit(e.ctx))
		took := time.Since(began)
		e.check("meanwhile, another scope of the same run can be locked and worked on", took < time.Second && len(second) == 0, took)
		e.check("the container knows how many scopes it has opened", must(otherQ.CountScopesOpened(e.ctx, each)) == 1)
		p.endA()
		didB = must(finish(second))
		p.endB()
		st := must(statuses(e.q, p.r))
		e.check("with LockScope the second worker sees both results and queues the next step, once",
			!didA && didB && st["z"] == "queued", didA, didB, st)
		e.check("the step whose condition was false is skipped", st["opt"] == "skipped")
		e.check("queueing it a second time returns no row",
			maybe(e.q.QueueStep(e.ctx, db.QueueStepParams{ID: p.z, Input: []byte(`{"again": true}`)})) == nil)
	})
}

// Fan-in: 40 children finishing at once.
func TestFanIn(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		each := e.step(e.q, r.top, "each", kind("foreach"), pending)
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: each, ExpectedChildren: count(40), Column3: []byte(`{"items": 40}`)}))
		e.check("container waits for its children", e.waitsFor(each) == "waiting:children")
		var workers []<-chan result[[]int32]
		for n := range 8 {
			_, q := e.engine()
			workers = append(workers, start(func() (seen []int32, err error) {
				for i := n; i < 40; i += 8 {
					c, err := q.ChildFinished(e.ctx, db.ChildFinishedParams{ID: each, Column2: i%4 == 0})
					if err != nil {
						return seen, err
					}
					seen = append(seen, c.DoneChildren)
				}
				return seen, nil
			}))
		}
		var seen, want []int32
		for _, w := range workers {
			seen = append(seen, must(finish(w))...)
		}
		slices.Sort(seen)
		for i := range int32(40) {
			want = append(want, i+1)
		}
		counts := val[[]int32](e, e.conn, `SELECT ARRAY[done_children, failed_children] FROM steps WHERE id = $1`, each)
		e.check("done counter is exactly 40", counts[0] == 40, counts)
		e.check("failed counter is exactly 10", counts[1] == 10, counts)
		e.check("each caller saw a different count, so exactly one saw the last", slices.Equal(seen, want), seen)
		e.check("container completes", maybe(e.q.FinishWaitingStep(e.ctx, db.FinishWaitingStepParams{
			ID: each, WaitingFor: text("children"), Status: "success", Output: []byte(`{"results": []}`),
		})) != nil)
		e.check("a child reporting after that is ignored",
			maybe(e.q.ChildFinished(e.ctx, db.ChildFinishedParams{ID: each})) == nil)
	})
}

// Timers.
func TestTimers(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		settle := e.step(e.q, r.top, "settle", kind("wait"), pending)
		soon := e.step(e.q, r.top, "soon", kind("wait"), pending)
		now := val[time.Time](e, e.conn, `SELECT now()`)
		timer := func(id pgtype.UUID, when time.Time) {
			must(e.q.StartTimer(e.ctx, db.StartTimerParams{ID: id, RunAt: at(when)}))
		}
		timer(settle, now.Add(10*time.Minute))
		timer(soon, now.Add(-time.Second))
		other, _ := e.engine()
		tx, q := e.begin(e.conn)
		due := must(q.DueTimers(e.ctx, 50))
		e.check("only the due timer is returned", len(due) == 1 && due[0].ID == soon, due)
		otherTx, otherQ := e.begin(other)
		e.check("a second clock sees it too, because this takes no lock", len(must(otherQ.DueTimers(e.soon(), 50))) == 1)
		done(otherTx.Commit(e.ctx))
		fired := db.FinishWaitingStepParams{ID: soon, WaitingFor: text("timer"), Status: "success"}
		must(q.FinishWaitingStep(e.ctx, fired))
		done(tx.Commit(e.ctx))
		e.check("but only one of them can fire it", maybe(db.New(other).FinishWaitingStep(e.ctx, fired)) == nil)
		e.check("the wait step succeeded", e.stepStatus(soon) == "success")
		e.check("the other is still waiting", e.stepStatus(settle) == "waiting")

		// A loop: its delay, then the next iteration
		loop := e.step(e.q, r.top, "verify", kind("loop"), pending)
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: loop}))
		timer(loop, now.Add(time.Hour))
		e.check("a loop cannot leave its delay early", maybe(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: loop})) == nil)
		e.exec(e.conn, `UPDATE steps SET run_at = now() - interval '1 second' WHERE id = $1`, loop)
		e.check("loop pauses on a timer between iterations", e.waitsFor(loop) == "waiting:timer")
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: loop}))
		e.check("and goes back to waiting for the next iteration", e.waitsFor(loop) == "waiting:children")
	})
}

// Schedules: two clocks, one start per slot.
func TestSchedules(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		slot := val[time.Time](e, e.conn, `SELECT date_trunc('minute', now()) - interval '1 minute'`)
		upsert := func(trigger string, enabled bool, next time.Time) {
			done(e.q.UpsertSchedule(e.ctx, db.UpsertScheduleParams{WorkflowID: workflow, TriggerID: trigger, Enabled: enabled, NextFireAt: at(next)}))
		}
		upsert("nightly", true, slot)
		upsert("paused", false, slot)
		upsert("future", true, slot.AddDate(0, 0, 1))
		connA, _ := e.engine()
		connB, b := e.engine()
		ta, qa := e.begin(connA)
		lockA := must(qa.TryClockLock(e.ctx))
		dueA := must(qa.DueSchedules(e.ctx, 10))
		tb, qb := e.begin(connB)
		lockB := must(qb.TryClockLock(e.ctx))
		dueB := must(qb.DueSchedules(e.soon(), 10))
		e.check("first clock gets the lock, second does not", lockA && !lockB)
		e.check("first clock sees the one due, enabled schedule", len(dueA) == 1 && dueA[0].TriggerID == "nightly", dueA)
		e.check("a second clock sees it too, because this takes no lock", len(dueB) == 1 && dueB[0].TriggerID == "nightly", dueB)
		nightly := db.LockScheduleParams{WorkflowID: workflow, TriggerID: "nightly"}
		done(qa.LockWorkflow(e.ctx, workflow))
		e.check("the first clock takes the schedule", must(qa.LockSchedule(e.ctx, nightly)).Time.Equal(slot))
		late := start(func() (pgtype.Timestamptz, error) {
			if err := qb.LockWorkflow(e.ctx, workflow); err != nil {
				return pgtype.Timestamptz{}, err
			}
			return qb.LockSchedule(e.ctx, nightly)
		})
		waited := waiting(late)
		fire := func(p *db.CreateRunParams) {
			p.DedupeKey = text("sched:" + workflow + ":nightly:" + slot.UTC().Format(time.RFC3339))
			p.Lane, p.TriggerID, p.ScheduledFor = "timed", text("nightly"), at(slot)
		}
		r1 := must(e.tryRun(qa, fire))
		done(qa.AdvanceSchedule(e.ctx, db.AdvanceScheduleParams{WorkflowID: workflow, TriggerID: "nightly", NextFireAt: at(slot.AddDate(0, 0, 1)), LastFireAt: at(slot)}))
		done(ta.Commit(e.ctx))
		e.check("the second waits for the first, and then finds nothing due", waited && maybe(finish(late)) == nil, waited)
		done(tb.Commit(e.ctx))
		r2 := must(e.tryRun(b, fire))
		e.check("the slot starts one run", r1 != nil && r2 == nil)
		found := must(e.q.FindRun(e.ctx, text("sched:"+workflow+":nightly:"+slot.UTC().Format(time.RFC3339))))
		e.check("and its key gives that run", found.ID == r1.id && found.Status == "running", found)
		e.check("after advancing, nothing is due", len(must(b.DueSchedules(e.ctx, 10))) == 0)
		done(e.q.AdvanceSchedule(e.ctx, db.AdvanceScheduleParams{WorkflowID: workflow, TriggerID: "nightly", NextFireAt: at(slot.AddDate(0, 0, 2))}))
		e.check("skipping slots leaves the last one that was run", val[bool](e, e.conn,
			`SELECT last_fire_at = $1 AND next_fire_at = $2 FROM trigger_state WHERE trigger_id = 'nightly'`, slot, slot.AddDate(0, 0, 2)))
		e.check("the run records its slot and its actual start, in the timed lane", val[bool](e, e.conn,
			`SELECT scheduled_for = $2 AND started_at IS NOT NULL AND lane = 'timed' FROM runs WHERE id = $1`, r1.id, slot))
		e.exec(e.conn, `UPDATE trigger_state SET next_fire_at = now() - interval '1 minute' WHERE trigger_id = 'nightly'`)
		dueBefore := len(must(b.DueSchedules(e.ctx, 10)))
		e.exec(e.conn, `UPDATE workflows SET enabled = false WHERE id = $1`, workflow)
		e.check("a disabled workflow's schedules do not fire", dueBefore == 1 && len(must(b.DueSchedules(e.ctx, 10))) == 0 &&
			maybe(b.LockSchedule(e.ctx, nightly)) == nil, dueBefore)
		e.check("two webhooks cannot share a route",
			e.raises(e.conn, `INSERT INTO trigger_state (workflow_id, trigger_id, type, webhook_method, webhook_path)
				VALUES ($1, 'h1', 'webhook', 'POST', '/hooks/disk'), ($1, 'h2', 'webhook', 'POST', '/hooks/disk')`, workflow) == uniqueViolation)
	})
}

// A concurrency limit of 1: two starts at the same instant.
func TestConcurrencySlot(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		const single = "single"
		done(e.q.UpsertWorkflow(e.ctx, single))
		as := func(status string) func(*db.CreateRunParams) {
			return func(p *db.CreateRunParams) { p.WorkflowID, p.Status = single, status }
		}
		type started struct {
			id     pgtype.UUID
			status string
		}
		a, _ := e.engine()
		b, _ := e.engine()
		var starts []<-chan result[started]
		for _, c := range []*pgx.Conn{a, b} {
			starts = append(starts, start(func() (s started, err error) {
				tx, err := c.Begin(e.ctx)
				if err != nil {
					return s, err
				}
				defer tx.Rollback(e.ctx)
				q := db.New(tx)
				if err := q.LockWorkflow(e.ctx, single); err != nil {
					return s, err
				}
				n, err := q.CountRunningRuns(e.ctx, single)
				if err != nil {
					return s, err
				}
				s.status = "running"
				if n.Running > 0 {
					s.status = "queued"
				}
				r, err := e.tryRun(q, as(s.status))
				if err != nil {
					return s, err
				}
				s.id = r.id
				time.Sleep(300 * time.Millisecond) // long enough for the other to be waiting
				return s, tx.Commit(e.ctx)
			}))
		}
		s1, s2 := must(finish(starts[0])), must(finish(starts[1]))
		if s1.status == "queued" {
			s1, s2 = s2, s1
		}
		e.check("one runs, the other queues", s1.status == "running" && s2.status == "queued", s1, s2)
		limited := must(e.q.InsertWorkflowVersion(e.ctx, db.InsertWorkflowVersionParams{
			WorkflowID: single, Column2: []byte(`{"concurrency": {"limit": 1}}`), Sha256: "sha-l", Column4: []byte(`{}`), Column5: e.user,
		}))
		done(e.q.SetCurrentVersion(e.ctx, db.SetCurrentVersionParams{ID: single, CurrentVersionID: int8(limited.ID)}))
		both := []pgtype.UUID{s1.id, s2.id}
		n := must(e.q.CountRunningRuns(e.ctx, single))
		e.check("a queued run is counted apart", n == db.CountRunningRunsRow{Running: 1, Queued: 1}, n)
		e.check("no queue has room while the limit is reached", len(must(e.q.QueuesWithRoom(e.ctx, 10))) == 0)
		e.check("only a run that is over is returned to those that wait", len(must(e.q.FinishedRuns(e.ctx, both))) == 0)
		end := func(id pgtype.UUID, status string) *string {
			return maybe(e.q.FinishRun(e.ctx, db.FinishRunParams{ID: id, Status: status, Output: []byte(`{"n": 1}`)}))
		}
		e.check("a queued run cannot succeed or fail", end(s2.id, "success") == nil && end(s2.id, "failed") == nil)
		end(s1.id, "success")
		room := must(e.q.QueuesWithRoom(e.ctx, 10))
		e.check("the end of a run makes room", slices.Equal(room, []string{single}), room)
		over := must(e.q.FinishedRuns(e.ctx, both))
		e.check("and its output can be read", len(over) == 1 && over[0].ID == s1.id && over[0].Status == "success" && sameJSON(over[0].Output, `{"n": 1}`), over)
		tx, q := e.begin(a)
		done(q.LockWorkflow(e.ctx, single))
		next := must(q.NextQueuedRun(e.ctx, single))
		stricter := must(q.InsertPolicyVersion(e.ctx, db.InsertPolicyVersionParams{Version: 2, Document: []byte(`{"require_approval": {"remote.exec": "always"}}`), CreatedBy: e.user}))
		moved := maybe(q.StartQueuedRun(e.ctx, db.StartQueuedRunParams{ID: next, PolicyVersionID: stricter}))
		done(tx.Commit(e.ctx))
		e.check("when the first finishes, the queued run starts", next == s2.id && moved != nil &&
			val[string](e, e.conn, `SELECT status FROM runs WHERE id = $1`, s2.id) == "running")
		first := must(e.q.GetPolicy(e.ctx, e.policy))
		e.check("it follows the policy of now, and runs that had started keep theirs",
			must(e.q.ReadRun(e.ctx, s2.id)).PolicyVersionID == stricter && must(e.q.LockRun(e.ctx, s1.id)).PolicyVersionID == e.policy &&
				must(e.q.CurrentPolicy(e.ctx)).ID == stricter && first.Version == 1 && sameJSON(first.Document, `{}`), first)
		skipped := must(e.tryRun(e.q, as("skipped")))
		e.check("a skipped run is recorded as finished",
			val[bool](e, e.conn, `SELECT finished_at IS NOT NULL FROM runs WHERE id = $1`, skipped.id))
		failed := must(e.tryRun(e.q, as("failed"), func(p *db.CreateRunParams) { p.Error = []byte(`{"code": "concurrency_limit"}`) }))
		e.check("a run that the limit fails is finished, never started, and has its error", val[bool](e, e.conn,
			`SELECT finished_at IS NOT NULL AND started_at IS NULL AND error->>'code' = 'concurrency_limit' FROM runs WHERE id = $1`, failed.id))
		waits := must(e.tryRun(e.q, as("queued")))
		tx, q = e.begin(a)
		must(q.LockRun(e.ctx, waits.id))
		must(q.RequestCancel(e.ctx, waits.id))
		ended := maybe(q.FinishRun(e.ctx, db.FinishRunParams{ID: waits.id, Status: "canceled"}))
		done(tx.Commit(e.ctx))
		e.check("a queued run that is cancelled ends at once and never starts", ended != nil && maybe(e.q.StartQueuedRun(e.ctx, db.StartQueuedRunParams{ID: waits.id, PolicyVersionID: e.policy})) == nil &&
			val[bool](e, e.conn, `SELECT started_at IS NULL FROM runs WHERE id = $1`, waits.id))
	})
}

// Version numbers under concurrent saves.
func TestVersions(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		const id = "versioned"
		done(e.q.UpsertWorkflow(e.ctx, id))
		var saves []<-chan result[int32]
		for i := range 5 {
			c, _ := e.engine()
			saves = append(saves, start(func() (int32, error) {
				tx, err := c.Begin(e.ctx)
				if err != nil {
					return 0, err
				}
				defer tx.Rollback(e.ctx)
				q := db.New(tx)
				if err := q.LockWorkflow(e.ctx, id); err != nil {
					return 0, err
				}
				v, err := q.InsertWorkflowVersion(e.ctx, db.InsertWorkflowVersionParams{
					WorkflowID: id, Column2: fmt.Appendf(nil, `{"n": %d}`, i), Sha256: fmt.Sprintf("sha-%d", i), Column4: []byte(`{}`), Column5: e.user,
				})
				if err != nil {
					return 0, err
				}
				if err := q.SetCurrentVersion(e.ctx, db.SetCurrentVersionParams{ID: id, CurrentVersionID: int8(v.ID)}); err != nil {
					return 0, err
				}
				return v.Version, tx.Commit(e.ctx)
			}))
		}
		var got []int32
		for _, s := range saves {
			got = append(got, must(finish(s)))
		}
		slices.Sort(got)
		e.check("five concurrent saves get versions 1 to 5", slices.Equal(got, []int32{1, 2, 3, 4, 5}), got)
	})
}

// Cancelling a run.
func TestCancel(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		running := e.step(e.q, r.top, "running_one")
		c := e.claim("w")
		queued := e.step(e.q, r.top, "queued_one")
		waits := e.step(e.q, r.top, "pending_one", pending)
		gated := e.step(e.q, r.top, "gated_one", pending)
		ask := e.hold(e.q, gated, r, []byte(`{}`))
		// What is over before the cancel must stay as it is.
		over := e.step(e.q, r.top, "denied_one", pending)
		denied := e.hold(e.q, over, r, []byte(`{}`))
		must(e.q.DecideApproval(e.ctx, db.DecideApprovalParams{ID: denied, Status: "denied", DecidedBy: e.user}))
		e.reject(over, "denied", "denied by admin")
		loop := e.step(e.q, r.top, "loop", kind("loop"), pending)
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: loop}))
		round := e.scope(e.q, r, loop, "loop[0]", nil)
		must(e.q.FinishScope(e.ctx, db.FinishScopeParams{ID: round.id, Status: "success"}))
		must(e.q.FinishWaitingStep(e.ctx, db.FinishWaitingStepParams{ID: loop, WaitingFor: text("children"), Status: "success"}))
		beat := e.heartbeat(c, "w")
		e.check("heartbeat before the request: no cancel flag", beat != nil && !*beat)
		tx, q := e.begin(e.conn)
		requested := maybe(q.RequestCancel(e.ctx, r.id))
		gone := map[pgtype.UUID]bool{}
		for _, s := range must(q.CancelOpenSteps(e.ctx, r.id)) {
			gone[s.ID] = true
		}
		shut := must(q.CancelPendingApprovals(e.ctx, r.id))
		must(q.CancelOpenScopes(e.ctx, r.id))
		done(tx.Commit(e.ctx))
		e.check("everything not yet started is cancelled at once",
			requested != nil && len(gone) == 3 && gone[queued] && gone[waits] && gone[gated], gone)
		e.check("the pending approval is closed and can no longer be approved",
			slices.Equal(shut, []db.CancelPendingApprovalsRow{{ID: ask, StepID: gated, ScopeID: r.top.id, Path: "gated_one"}}) &&
				e.approvalStatus(ask) == "canceled" && e.decide(ask, "approved", e.user) == nil, shut)
		e.check("a decided approval and a finished scope stay as they are",
			val[string](e, e.conn, `SELECT status FROM approvals WHERE id = $1`, denied) == "denied" &&
				val[string](e, e.conn, `SELECT status FROM scopes WHERE id = $1`, round.id) == "success")
		e.check("a second cancel request returns no row", maybe(e.q.RequestCancel(e.ctx, r.id)) == nil)
		beat = e.heartbeat(c, "w")
		e.check("the running step is told at its next heartbeat",
			beat != nil && *beat && must(e.q.CountRunningSteps(e.ctx, r.id)) == 1)
		stopped := maybe(e.q.CancelStep(e.ctx, db.CancelStepParams{ID: running, WorkerID: text("w"), Attempt: c.Attempt}))
		e.check("the worker reports it stopped", stopped != nil && e.stepStatus(running) == "canceled")
		e.check("nothing from the run can be claimed", e.claim("w") == nil)
		e.check("with no step left running, the run is finished as canceled",
			must(e.q.CountRunningSteps(e.ctx, r.id)) == 0 &&
				maybe(e.q.FinishRun(e.ctx, db.FinishRunParams{ID: r.id, Status: "canceled"})) != nil &&
				val[string](e, e.conn, `SELECT status FROM scopes WHERE id = $1`, r.top.id) == "canceled")
		e.check("IsCancelRequested agrees", must(e.q.IsCancelRequested(e.ctx, r.id)))
		ended := e.run()
		must(e.q.FinishRun(e.ctx, db.FinishRunParams{ID: ended.id, Status: "success"}))
		e.check("a run that has finished cannot be cancelled", maybe(e.q.RequestCancel(e.ctx, ended.id)) == nil)
	})
}

// Agent budget accounting.
func TestAgentUsage(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		number := func(s string) (n pgtype.Numeric) {
			done(n.Scan(s))
			return n
		}
		r := e.run()
		agent := e.step(e.q, r.top, "triage", kind("agent"), pending)
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: agent, ExpectedChildren: count(1)}))
		talk := e.scope(e.q, r, agent, "triage", nil)
		for i, turn := range []struct {
			in, out int64
			cost    string
		}{{1200, 300, "0.004500"}, {1800, 150, "0.005100"}} {
			key := fmt.Sprintf("turn_%d", i+1)
			e.step(e.q, talk, key, path("triage/"+key), kind("model_turn"), rerunSafe)
			p := completion(e.claim("w"), "w", `{"role": "assistant"}`)
			p.TokensIn, p.TokensOut, p.CostUsd = int8(turn.in), int8(turn.out), number(turn.cost)
			must(e.q.CompleteStep(e.ctx, p))
			key = fmt.Sprintf("call_%d_1", i+1)
			e.step(e.q, talk, key, path("triage/"+key), kind("tool_call"))
			e.complete(e.claim("w"), "w", `{"stdout": ""}`)
		}
		u := must(e.q.AgentUsage(e.ctx, talk.id))
		e.check("turns, tool calls, tokens and cost add up",
			reflect.DeepEqual(u, db.AgentUsageRow{Turns: 2, ToolCalls: 2, Tokens: 3450, CostUsd: number("0.009600")}), u)
		var order []string
		for _, s := range must(e.q.ListStepsInScope(e.ctx, talk.id)) {
			order = append(order, s.StepKey)
		}
		e.check("the conversation reads back in order", slices.Equal(order, []string{"turn_1", "call_1_1", "turn_2", "call_2_1"}), order)
		e.check("paths are unique across the whole run",
			code(e.q.InsertStep(e.ctx, newStep(r.top, "dup", path("triage/turn_1"), pending))) == uniqueViolation)
	})
}

// The outbox for pings.
func TestNotifications(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		for i := range 6 {
			done(e.q.InsertNotification(e.ctx, db.InsertNotificationParams{Kind: "worker_lost", Payload: fmt.Appendf(nil, `{"n": %d}`, i)}))
		}
		claim := func(q *db.Queries, n int32, lease time.Duration) (ids []int64, tries []int32) {
			for _, p := range must(q.ClaimNotifications(e.soon(), db.ClaimNotificationsParams{Limit: n, Column2: span(lease)})) {
				ids, tries = append(ids, p.ID), append(tries, p.Attempts)
			}
			slices.Sort(ids)
			return ids, tries
		}
		a, _ := e.engine()
		_, qb := e.engine()
		tx, qa := e.begin(a)
		idsA, _ := claim(qa, 4, time.Minute)
		idsB, _ := claim(qb, 4, time.Minute)
		done(tx.Commit(e.ctx))
		overlap := slices.ContainsFunc(idsA, func(id int64) bool { return slices.Contains(idsB, id) })
		e.check("two senders take different rows", len(idsA) == 4 && len(idsB) == 2 && !overlap, idsA, idsB)
		leased, _ := claim(e.q, 10, time.Minute)
		e.check("claimed rows are not handed out again while leased", len(leased) == 0, leased)
		_, err := e.q.MarkNotificationSent(e.ctx, db.MarkNotificationSentParams{ID: idsA[0], Attempts: 1})
		e.check("a sent ping gives its row", err == nil, err)
		row := func(id int64) string {
			return val[string](e, e.conn, `SELECT n::text FROM notifications n WHERE id = $1`, id)
		}
		report := func(id int64, attempt int32) (sent, failed error) {
			_, sent = e.q.MarkNotificationSent(e.ctx, db.MarkNotificationSentParams{ID: id, Attempts: attempt})
			_, failed = e.q.MarkNotificationFailed(e.ctx, db.MarkNotificationFailedParams{ID: id, LastError: text("late"), Column3: span(0), Column4: 1, Attempts: attempt})
			return sent, failed
		}
		before := row(idsA[0])
		sent, failed := report(idsA[0], 1)
		e.check("a second report on a sent ping changes nothing",
			errors.Is(sent, pgx.ErrNoRows) && errors.Is(failed, pgx.ErrNoRows) && row(idsA[0]) == before, sent, failed, row(idsA[0]))
		second := idsA[1]
		fail := func(attempt int32) string {
			return must(e.q.MarkNotificationFailed(e.ctx, db.MarkNotificationFailedParams{ID: second, LastError: text("discord 503"), Column3: span(0), Column4: 3, Attempts: attempt})).Status
		}
		status := fail(1)
		e.check("a failed attempt that is not the last leaves it pending", status == "pending", status)
		again, tries := claim(e.q, 10, time.Minute)
		e.check("a failed send comes back for another try; a sent one does not",
			slices.Equal(again, []int64{second}) && tries[0] == 2, again, tries)
		before = row(second)
		sent, failed = report(second, 1)
		e.check("a late report from the attempt before changes nothing",
			errors.Is(sent, pgx.ErrNoRows) && errors.Is(failed, pgx.ErrNoRows) && row(second) == before, sent, failed, row(second))
		fail(2)
		claim(e.q, 10, time.Minute)
		last := fail(3)
		before = row(second)
		sent, failed = report(second, 3)
		e.check("a second report on a ping that was given up changes nothing",
			errors.Is(sent, pgx.ErrNoRows) && errors.Is(failed, pgx.ErrNoRows) && row(second) == before, sent, failed, row(second))
		left, _ := claim(e.q, 10, 0)
		e.check("after the last attempt it is marked failed and left alone", last == "failed" &&
			val[string](e, e.conn, `SELECT status FROM notifications WHERE id = $1`, second) == "failed" && len(left) == 0, left)
		e.exec(e.conn, `UPDATE notifications SET next_attempt_at = now() - interval '1 second' WHERE status = 'pending'`)
		due, _ := claim(e.q, 10, time.Minute)
		e.check("a lease that runs out makes the row due again (sender died mid-send)", len(due) == 4, due)
	})
}

// The worker registry.
func TestWorkers(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		const id = "box-1:4242"
		register := func(pid int32, version string, lanes ...string) {
			done(e.q.RegisterWorker(e.ctx, db.RegisterWorkerParams{ID: id, Hostname: "box", Pid: count(pid), EngineVersion: version, Lanes: lanes}))
		}
		register(4242, "0.1.0", "default", "timed")
		register(4243, "0.1.1", "timed")
		done(e.q.WorkerSeen(e.ctx, id))
		e.check("registering again updates the row", val[bool](e, e.conn,
			`SELECT pid = 4243 AND engine_version = '0.1.1' AND lanes = '{timed}' AND stopped_at IS NULL FROM workers WHERE id = $1`, id))
		done(e.q.WorkerStopped(e.ctx, id))
		e.check("a clean stop is recorded", val[bool](e, e.conn, `SELECT stopped_at IS NOT NULL FROM workers WHERE id = $1`, id))
	})
}
