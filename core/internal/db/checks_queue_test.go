package db_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// Dedupe key: one run per schedule slot.
func TestDedupe(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		slot := dedupe("sched:disk_cleanup:nightly:2026-12-18T02:00:00Z")
		a, b := must(e.tryRun(e.q, slot)), must(e.tryRun(e.q, slot))
		e.check("first insert creates the run", a != nil)
		e.check("second insert with the same key returns no row", b == nil)
		e.check("exactly one run has the key",
			val[int](e, e.conn, `SELECT count(*) FROM runs WHERE dedupe_key = 'sched:disk_cleanup:nightly:2026-12-18T02:00:00Z'`) == 1)
		_, q1 := e.engine()
		_, q2 := e.engine()
		hook := dedupe("hook:disk_cleanup:disk_alert:delivery-77")
		first := start(func() (*run, error) { return e.tryRun(q1, hook) })
		second := start(func() (*run, error) { return e.tryRun(q2, hook) })
		r1, r2 := must(finish(first)), must(finish(second))
		e.check("two connections racing on one key: one wins", (r1 == nil) != (r2 == nil))
	})
}

// Claiming: two workers never get the same job.
func TestClaimConcurrent(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		ids := []pgtype.UUID{e.step(e.q, r.top, "a"), e.step(e.q, r.top, "b")}
		c1, _ := e.engine()
		c2, _ := e.engine()
		_, q3 := e.engine()
		claim := func(q *db.Queries, worker string) *db.ClaimStepRow {
			return maybe(q.ClaimStep(e.soon(), db.ClaimStepParams{WorkerID: text(worker), Column2: []string{"default"}}))
		}
		t1, q1 := e.begin(c1)
		got1 := claim(q1, "w1")
		t2, q2 := e.begin(c2)
		began := time.Now()
		got2 := claim(q2, "w2")
		waited := time.Since(began)
		got3 := claim(q3, "w3")
		e.check("worker 1 gets a job", got1 != nil)
		e.check("worker 2 gets the other job while worker 1's claim is still uncommitted",
			got1 != nil && got2 != nil && got1.ID != got2.ID)
		e.check("worker 2 did not wait for worker 1", waited < time.Second, waited)
		e.check("worker 3 finds nothing and does not wait", got3 == nil)
		done(t1.Commit(e.ctx))
		done(t2.Commit(e.ctx))
		e.check("both jobs running, attempt 1",
			val[int](e, e.conn, `SELECT count(*) FROM steps WHERE id = ANY($1::uuid[]) AND status = 'running' AND attempt = 1`, ids) == 2)
	})
}

// Claiming under load: 300 jobs, 6 workers.
func TestClaimStress(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		want := map[pgtype.UUID]bool{}
		for i := range 300 {
			want[e.step(e.q, r.top, fmt.Sprintf("s%d", i))] = true
		}
		var workers []<-chan result[[]pgtype.UUID]
		for n := range 6 {
			_, q := e.engine()
			name := fmt.Sprintf("w%d", n)
			workers = append(workers, start(func() (mine []pgtype.UUID, err error) {
				for {
					c, err := q.ClaimStep(e.ctx, db.ClaimStepParams{WorkerID: text(name), Column2: []string{"default"}})
					if err != nil {
						return mine, ignoreNoRows(err)
					}
					mine = append(mine, c.ID)
					if _, err := q.CompleteStep(e.ctx, completion(&c, name, `{"ok": true}`)); err != nil {
						return mine, err
					}
				}
			}))
		}
		var claims, busy int
		claimed := map[pgtype.UUID]bool{}
		for _, w := range workers {
			mine := must(finish(w))
			claims += len(mine)
			if len(mine) > 0 {
				busy++
			}
			for _, id := range mine {
				claimed[id] = want[id]
			}
		}
		all := len(claimed) == len(want)
		for _, known := range claimed {
			all = all && known
		}
		e.check("every job claimed", all, len(claimed))
		e.check("no job claimed twice", claims == len(claimed), claims)
		e.check("all 300 succeeded with attempt 1",
			val[int](e, e.conn, `SELECT count(*) FROM steps WHERE run_id = $1 AND status = 'success' AND attempt = 1`, r.id) == 300)
		e.check("work was shared between workers", busy >= 2, busy)
	})
}

// Claim order: priority, due time, lanes.
func TestClaimOrder(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		low := e.step(e.q, r.top, "low", priority(10))
		high := e.step(e.q, r.top, "high", priority(90))
		timed := e.step(e.q, r.top, "timed", lane("timed"))
		later := e.step(e.q, r.top, "later", priority(100))
		e.exec(e.conn, `UPDATE steps SET run_at = now() + interval '1 hour' WHERE id = $1`, later)
		is := func(c *db.ClaimStepRow, id pgtype.UUID) bool { return c != nil && c.ID == id }
		e.check("a worker reserved for the timed lane takes only timed work", is(e.claim("reserved", "timed"), timed))
		e.check("and then finds nothing, although other work is queued", e.claim("reserved", "timed") == nil)
		e.check("higher priority first", is(e.claim("w", "default", "timed"), high))
		e.check("then lower priority", is(e.claim("w", "default", "timed"), low))
		e.check("a job scheduled for later is not claimed early, whatever its priority", e.claim("w", "default", "timed") == nil)
		e.step(e.q, r.top, "fifo_a")
		b := e.step(e.q, r.top, "fifo_b")
		e.exec(e.conn, `UPDATE steps SET run_at = now() - interval '5 seconds' WHERE id = $1`, b)
		e.check("same priority: the one due first goes first", is(e.claim("w"), b))
	})
}

// A late result from a presumed-dead worker is dropped.
func TestFencing(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		s := e.step(e.q, r.top, "job", rerunSafe)
		a := e.claim("worker-a")
		e.silence(s)
		lost := must(e.q.ReapLostSteps(e.ctx, reaper))
		e.check("reaper put the job back in the queue", len(lost) == 1 && lost[0].Status == "queued" &&
			lost[0].LostWorker == text("worker-a") && lost[0].Restarts == 1, lost)
		e.check("worker A's heartbeat now returns no row", e.heartbeat(a, "worker-a") == nil)
		b := e.claim("worker-b")
		e.check("worker B claims it as attempt 2", b != nil && b.ID == s && b.Attempt == 2)
		e.check("worker A's late result is rejected", e.complete(a, "worker-a", `{"from": "a"}`) == nil)
		e.check("job still running under worker B",
			val[string](e, e.conn, `SELECT status || ':' || worker_id FROM steps WHERE id = $1`, s) == "running:worker-b")
		e.check("worker B's result is accepted", e.complete(b, "worker-b", `{"from": "b"}`) != nil)
		e.check("stored output is worker B's",
			sameJSON(val[[]byte](e, e.conn, `SELECT output FROM steps WHERE id = $1`, s), `{"from": "b"}`))

		// The reaper and a result arriving at the same instant
		s3 := e.step(e.q, r.top, "job3", rerunSafe)
		d := e.claim("worker-d")
		e.silence(s3)
		reaperConn, reaperQ := e.engine()
		workerConn, workerQ := e.engine()
		tx, q := e.begin(reaperConn)
		lost = must(q.ReapLostSteps(e.ctx, reaper))
		late := start(func() (db.CompleteStepRow, error) {
			return workerQ.CompleteStep(e.ctx, completion(d, "worker-d", `{"late": true}`))
		})
		blocked := waiting(late)
		done(tx.Commit(e.ctx))
		row := maybe(finish(late))
		e.check("reaper first, result a moment later: the result waits, then is rejected",
			len(lost) == 1 && blocked && row == nil && e.stepStatus(s3) == "queued", len(lost), blocked, row)
		d2 := e.claim("worker-d2")
		e.silence(s3)
		tx, q = e.begin(workerConn)
		row = maybe(q.CompleteStep(e.ctx, completion(d2, "worker-d2", `{"in_time": true}`)))
		lost = must(reaperQ.ReapLostSteps(e.soon(), reaper))
		done(tx.Commit(e.ctx))
		e.check("result first, reaper a moment later: the reaper skips the step and the result stands",
			row != nil && len(lost) == 0 && e.stepStatus(s3) == "success", row, len(lost))

		// The same worker id, but an older attempt
		s2 := e.step(e.q, r.top, "job2", rerunSafe)
		c1 := e.claim("worker-c")
		e.silence(s2)
		must(e.q.ReapLostSteps(e.ctx, reaper))
		c2 := e.claim("worker-c")
		e.check("same worker id but an older attempt number is rejected too",
			e.complete(c1, "worker-c", `{"stale": true}`) == nil && c2 != nil && c2.Attempt == 2)
	})
}

// Reaper: what happens to jobs whose worker died.
func TestReaper(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		safe := e.step(e.q, r.top, "safe", rerunSafe)
		unsafe := e.step(e.q, r.top, "unsafe")
		alive := e.step(e.q, r.top, "alive", rerunSafe)
		worn := e.step(e.q, r.top, "worn", rerunSafe)
		for range 4 {
			e.claim("doomed")
		}
		e.exec(e.conn, `UPDATE steps SET restarts = 3 WHERE id = $1`, worn)
		e.silence(safe, unsafe, worn)
		touched := map[pgtype.UUID]bool{}
		for _, s := range must(e.q.ReapLostSteps(e.ctx, reaper)) {
			touched[s.ID] = true
		}
		e.check("only the silent jobs are touched",
			len(touched) == 3 && touched[safe] && touched[unsafe] && touched[worn], touched)
		e.check("safe node: back in the queue, restart counted", val[bool](e, e.conn,
			`SELECT status = 'queued' AND restarts = 1 AND worker_id IS NULL FROM steps WHERE id = $1`, safe))
		e.check("unsafe node: failed with code worker_lost, not run again", val[bool](e, e.conn,
			`SELECT status = 'failed' AND error->>'code' = 'worker_lost' AND finished_at IS NOT NULL FROM steps WHERE id = $1`, unsafe))
		e.check("safe node that already hit the restart limit: failed", e.stepStatus(worn) == "failed")
		e.check("job with a fresh heartbeat: untouched", e.stepStatus(alive) == "running")
		e.check("running it again finds nothing new", len(must(e.q.ReapLostSteps(e.ctx, reaper))) == 0)
	})
}

// Retries and backoff.
func TestRetry(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		const busy = `{"code": "http_503", "message": "busy", "retryable": true}`
		s := e.step(e.q, r.top, "flaky", attempts(3), rerunSafe)
		f := e.fail(e.claim("w"), "w", busy, true, 30*time.Second)
		e.check("first failure goes back to the queue", f != nil && f.Status == "queued")
		e.check("not claimable before the backoff has passed", e.claim("w") == nil)
		e.exec(e.conn, `UPDATE steps SET run_at = now() WHERE id = $1`, s)
		c := e.claim("w")
		e.check("claimable after it, as attempt 2", c != nil && c.Attempt == 2)
		// Lose this attempt to a dead worker: it must not use up the retry budget.
		e.silence(s)
		must(e.q.ReapLostSteps(e.ctx, reaper))
		c = e.claim("w")
		f = e.fail(c, "w", busy, true, 0)
		e.check("an attempt lost to a dead worker does not count against max_attempts",
			c.Attempt == 3 && f != nil && f.Status == "queued")
		c = e.claim("w")
		f = e.fail(c, "w", busy, true, 0)
		e.check("third real failure is final", c.Attempt == 4 && f != nil && f.Status == "failed")
		e.step(e.q, r.top, "fatal", attempts(5), rerunSafe)
		f = e.fail(e.claim("w"), "w", `{"code": "bad_input", "retryable": false}`, false, 0)
		e.check("an error marked not retryable fails at once, whatever attempts remain", f != nil && f.Status == "failed")

		// Unsafe nodes run once
		e.check("a step whose node is unsafe cannot be stored with retries",
			code(e.q.InsertStep(e.ctx, newStep(r.top, "unsafe_retry", attempts(3)))) == checkViolation)
		// The original asks this before any unsafe step exists. Here there is one to refuse.
		once := e.step(e.q, r.top, "unsafe_once")
		e.check("nor given retries afterwards",
			e.raises(e.conn, `UPDATE steps SET max_attempts = 3 WHERE id = $1`, once) == checkViolation &&
				val[int](e, e.conn, `SELECT count(*) FROM steps WHERE NOT rerun_safe AND max_attempts > 1`) == 0)
		c = e.claim("w")
		f = e.fail(c, "w", busy, true, 0)
		e.check("an unsafe step that reports a retryable error still fails at once",
			c.ID == once && f != nil && f.Status == "failed")
		e.check("and is not handed out again", e.claim("w") == nil)
		e.check("the rule is one named constraint, so relaxing it later is one line",
			val[int](e, e.conn, `SELECT count(*) FROM pg_constraint WHERE conname = 'steps_unsafe_runs_once'`) == 1)
	})
}

// Time limits.
func TestOverdue(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		s := e.step(e.q, r.top, "slow", limit(30*time.Second))
		c := e.claim("w")
		now := val[time.Time](e, e.conn, `SELECT now()`)
		off := c.TimeoutAt.Time.Sub(now) - 30*time.Second
		e.check("claim sets the deadline from the step's time limit", c.TimeoutAt.Valid && off.Abs() < 2*time.Second, off)
		container := e.step(e.q, r.top, "big_loop", kind("loop"), pending, limit(5*time.Minute))
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: container}))
		grace := span(10 * time.Second)
		e.check("nothing overdue yet", len(must(e.q.ExpireOverdueSteps(e.ctx, grace))) == 0)
		both := []pgtype.UUID{s, container}
		e.exec(e.conn, `UPDATE steps SET timeout_at = now() - interval '1 minute' WHERE id = ANY($1::uuid[])`, both)
		var expired []pgtype.UUID
		for _, x := range must(e.q.ExpireOverdueSteps(e.ctx, grace)) {
			expired = append(expired, x.ID)
		}
		e.check("an overdue container is left to OverdueContainers", slices.Equal(expired, []pgtype.UUID{s}), expired)
		for _, x := range must(e.q.OverdueContainers(e.ctx, 50)) {
			expired = append(expired, x.ID)
			must(e.q.FinishWaitingStep(e.ctx, db.FinishWaitingStepParams{ID: x.ID, WaitingFor: x.WaitingFor, Status: "failed", Error: []byte(`{"code": "timeout"}`)}))
		}
		e.check("overdue attempt and overdue container both fail with code timeout",
			len(expired) == 2 && slices.Contains(expired, s) && slices.Contains(expired, container) &&
				val[int](e, e.conn, `SELECT count(*) FROM steps WHERE id = ANY($1::uuid[]) AND status = 'failed'
					AND error->>'code' = 'timeout' AND waiting_for IS NULL`, both) == 2, expired)
		e.check("the worker's late success is rejected", e.complete(c, "w", `{}`) == nil)
		e.check("and so are its late failure, its report that it stopped and its heartbeat",
			e.fail(c, "w", `{"code": "late"}`, true, 0) == nil &&
				maybe(e.q.CancelStep(e.ctx, db.CancelStepParams{ID: s, WorkerID: text("w"), Attempt: c.Attempt})) == nil &&
				e.heartbeat(c, "w") == nil && e.stepError(s) == "timeout")
		free := e.step(e.q, r.top, "nolimit")
		c = e.claim("w")
		e.check("a step without a time limit gets no deadline", c != nil && c.ID == free && !c.TimeoutAt.Valid)
	})
}

// Workers are woken when a job is queued.
func TestNotify(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		listener, _ := e.engine()
		e.exec(listener, `LISTEN step_queued`)
		var got []string
		// hear collects what arrives until n notifications are in, then listens a
		// little longer for any that should not have come.
		hear := func(n int) []string {
			deadline := time.Now().Add(3 * time.Second)
			for {
				wait := 300 * time.Millisecond
				if len(got) < n {
					wait = time.Until(deadline)
				}
				ctx, cancel := context.WithTimeout(e.ctx, wait)
				note, err := listener.WaitForNotification(ctx)
				cancel()
				if errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
					return got
				}
				got = append(got, must(note, err).Payload)
			}
		}
		r := e.run()
		e.step(e.q, r.top, "n1", lane("timed"))
		p := e.step(e.q, r.top, "n2", pending)
		e.check("inserting a queued step notifies, with its lane", slices.Equal(hear(1), []string{"timed"}), got)
		must(e.q.QueueStep(e.ctx, db.QueueStepParams{ID: p, Input: []byte(`{}`)}))
		e.check("moving a step to queued notifies", slices.Equal(hear(2), []string{"timed", "default"}), got)
		c := e.claim("w")
		e.heartbeat(c, "w")
		e.check("claims and heartbeats do not notify", len(hear(2)) == 2, got)
		tx, q := e.begin(e.conn)
		e.step(q, r.top, "n3")
		done(tx.Rollback(e.ctx))
		e.check("a rolled-back insert does not notify", len(hear(2)) == 2, got)
	})
}

// Queue speed with a large history behind it. Not parallel, because it measures time.
func TestScale(t *testing.T) {
	scenario(t, func(e *env) {
		owner := testdb.Owner(t, e.cfg)
		r := e.run()
		began := time.Now()
		e.exec(owner, `INSERT INTO steps (id, scope_id, run_id, step_key, path, kind, node, status, worker_id, attempt,
				started_at, finished_at, output)
			SELECT gen_random_uuid(), $1, $2, 'h' || g, 'h' || g, 'node', 'ssh.exec', 'success', 'w', 1, now(), now(),
				'{"stdout": "ok"}' FROM generate_series(1, 300000) g`, r.top.id, r.id)
		loaded := time.Since(began)
		for i := range 400 {
			e.step(e.q, r.top, fmt.Sprintf("q%d", i), priority(int16(10+i%5*20)))
		}
		e.exec(owner, `ANALYZE steps`)
		claim := db.ClaimStepParams{WorkerID: text("w"), Column2: []string{"default"}}
		plan := val[string](e, e.conn, `EXPLAIN (FORMAT JSON) `+db.ClaimStepSQL, claim.WorkerID, claim.Column2)
		e.check("300,000 finished steps loaded as history",
			val[int](e, e.conn, `SELECT count(*) FROM steps WHERE run_id = $1 AND status = 'success'`, r.id) == 300000, loaded)
		e.check("the claim uses the small queue index, not a scan of the table",
			strings.Contains(plan, "steps_queue") && !strings.Contains(plan, "Seq Scan"), plan)
		began = time.Now()
		var n int
		for e.claim("w") != nil {
			n++
		}
		each := time.Since(began) / time.Duration(max(n, 1))
		t.Logf("%v per claim", each)
		e.check("400 claims, each fast, from one connection", n == 400 && each < 20*time.Millisecond, n, each)
		e.exec(e.conn, `UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE status = 'running' AND run_id = $1`, r.id)
		plan = val[string](e, e.conn, `EXPLAIN (FORMAT JSON) `+db.ReapLostStepsSQL, reaper.Column1, reaper.Column2)
		e.check("the reaper uses its own small index",
			strings.Contains(plan, "steps_running") && !strings.Contains(plan, "Seq Scan"), plan)
	})
}
