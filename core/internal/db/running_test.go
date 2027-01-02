package db_test

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5/pgtype"
)

// The test plan of docs/design/m3-running.patch: what the statements that run a workflow
// guarantee. The numbers are those of the plan. Its part on GetWorkflow is in
// TestGetWorkflow.

func TestGetVersion(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		e.setCurrent(e.addVersion(e.q, workflow, "sha-2").ID)
		old := maybe(e.q.GetVersion(e.ctx, e.version))
		e.check("1: the older version while a newer one is current", old != nil && old.WorkflowID == workflow && old.Version == 1 &&
			sameJSON(old.Definition, `{"schema_version": "v1alpha1", "id": "disk_cleanup", "steps": []}`), old)
		e.check("2: an unknown id gives no row", maybe(e.q.GetVersion(e.ctx, 987654)) == nil)
	})
}

func policyVersion(n int32) db.InsertPolicyVersionParams {
	return db.InsertPolicyVersionParams{Version: n, Document: []byte(`{}`)}
}

func TestCurrentPolicy(t *testing.T) {
	t.Parallel()
	withoutPolicy(t, func(e *env) {
		e.check("1: no policy yet gives no row", maybe(e.q.CurrentPolicy(e.ctx)) == nil)
		must(e.q.InsertPolicyVersion(e.ctx, policyVersion(1)))
		last := must(e.q.InsertPolicyVersion(e.ctx, db.InsertPolicyVersionParams{Version: 10, Document: []byte(`{"n": 10}`), CreatedBy: e.user}))
		must(e.q.InsertPolicyVersion(e.ctx, policyVersion(2)))
		p := must(e.q.CurrentPolicy(e.ctx))
		e.check("2: of versions 1, 2 and 10 it is 10", p.ID == last && p.Version == 10 && sameJSON(p.Document, `{"n": 10}`), p)
	})
}

func TestInsertPolicyVersion(t *testing.T) {
	t.Parallel()
	withoutPolicy(t, func(e *env) {
		c1, _ := e.engine()
		_, q2 := e.engine()
		insert := func(version int32) <-chan result[int64] {
			return start(func() (int64, error) { return q2.InsertPolicyVersion(e.ctx, policyVersion(version)) })
		}

		tx, q := e.begin(c1)
		must(q.InsertPolicyVersion(e.ctx, policyVersion(1)))
		second := insert(1)
		e.check("1: two engines insert version 1 at once: the second waits", waiting(second))
		done(tx.Rollback(e.ctx))
		id, err := finish(second)
		e.check("2: the first rolls back: the second gets the version", err == nil && must(e.q.CurrentPolicy(e.ctx)).ID == id, id, err)

		tx, q = e.begin(c1)
		first := must(q.InsertPolicyVersion(e.ctx, policyVersion(2)))
		second = insert(2)
		waited := waiting(second)
		done(tx.Commit(e.ctx))
		none := maybe(finish(second))
		current := must(q2.CurrentPolicy(e.ctx))
		e.check("3: the first commits: the second gets no row, and finds the first one's", waited && none == nil && current.ID == first, waited, none, current)
		_, err = e.q.InsertPolicyVersion(e.ctx, policyVersion(0))
		e.check("4: version 0 is refused", code(err) == checkViolation, err)
	})
}

func TestReadRun(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		slot := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
		r := must(e.tryRun(e.q, func(p *db.CreateRunParams) {
			p.Input, p.TriggerID, p.ScheduledFor, p.Lane, p.Priority = []byte(`{"n": 1}`), text("nightly"), at(slot), "timed", 70
		}))
		got := must(e.q.ReadRun(e.ctx, r.id))
		e.check("1: it returns what an expression needs", sameJSON(got.Input, `{"n": 1}`) && got.TriggerID == text("nightly") &&
			got.ScheduledFor.Time.Equal(slot) && got.StartedAt.Valid && got.WorkflowID == workflow && got.VersionID == e.version &&
			got.Status == "running" && got.Lane == "timed" && got.Priority == 70 && !got.CancelRequested, got)

		c1, _ := e.engine()
		c2, _ := e.engine()
		_, q3 := e.engine()
		tx1, q1 := e.begin(c1)
		began := val[time.Time](e, tx1, `SELECT now()`)
		e.exec(tx1, `SELECT pg_sleep(0.2)`)
		got = must(q1.ReadRun(e.ctx, r.id))
		e.check("2: db_now is now() of the transaction, also after a pause",
			got.DbNow.Time.Equal(began) && val[time.Time](e, tx1, `SELECT clock_timestamp()`).Sub(began) >= 200*time.Millisecond, got.DbNow, began)
		e.check("3: an unknown run gives no row", maybe(e.q.ReadRun(e.ctx, uuid())) == nil)

		tx2, q2 := e.begin(c2)
		_, err := q2.ReadRun(e.soon(), r.id)
		e.check("4: two transactions hold it at once, without waiting", err == nil, err)
		lock := start(func() (db.LockRunRow, error) { return q3.LockRun(e.ctx, r.id) })
		waited := waiting(lock)
		_, err = q1.FinishRun(e.soon(), db.FinishRunParams{ID: r.id, Status: "success"})
		e.check("5: one that holds it can finish the run while another holds it and LockRun waits", waited && err == nil, waited, err)
		done(tx1.Commit(e.ctx))
		done(tx2.Commit(e.ctx))
		must(finish(lock))

		r = e.run()
		tx1, q1 = e.begin(c1)
		must(q1.LockRun(e.ctx, r.id))
		must(q1.RequestCancel(e.ctx, r.id))
		read := start(func() (db.ReadRunRow, error) { return q3.ReadRun(e.ctx, r.id) })
		waited = waiting(read)
		done(tx1.Commit(e.ctx))
		after, err := finish(read)
		e.check("6: after waiting for a cancel, it says that one was requested", waited && err == nil && after.CancelRequested, waited, err, after)
	})
}

// cancelRun does what engine cancel will do. Without lock it does so as before LockRun.
func cancelRun(ctx context.Context, q *db.Queries, run pgtype.UUID, lock bool) error {
	if lock {
		if _, err := q.LockRun(ctx, run); err != nil {
			return err
		}
	}
	if _, err := q.RequestCancel(ctx, run); err != nil {
		return err
	}
	if _, err := q.CancelOpenSteps(ctx, run); err != nil {
		return err
	}
	if _, err := q.CancelPendingApprovals(ctx, run); err != nil {
		return err
	}
	_, err := q.CancelOpenScopes(ctx, run)
	return err
}

func TestLockRun(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		c1, _ := e.engine()
		c2, _ := e.engine()
		c3, _ := e.engine()
		r := e.run()
		tx1, q1 := e.begin(c1)
		tx2, q2 := e.begin(c2)
		tx3, q3 := e.begin(c3)
		must(q1.ReadRun(e.soon(), r.id))
		must(q2.ReadRun(e.soon(), r.id))
		lock := start(func() (db.LockRunRow, error) { return q3.LockRun(e.ctx, r.id) })
		e.check("1: it waits for the transactions that hold ReadRun", waiting(lock))
		done(tx1.Commit(e.ctx))
		e.check("2: and still waits when only one of two has ended", waiting(lock))
		must(q2.FinishRun(e.soon(), db.FinishRunParams{ID: r.id, Status: "success"}))
		done(tx2.Commit(e.ctx))
		now, err := finish(lock)
		e.check("3: then it returns the run as it is now", err == nil && now.Status == "success", err, now)
		_, other := e.engine()
		read := start(func() (db.ReadRunRow, error) { return other.ReadRun(e.ctx, r.id) })
		waited := waiting(read)
		done(tx3.Commit(e.ctx))
		_, err = finish(read)
		e.check("4: it keeps ReadRun out until commit", waited && err == nil, waited, err)

		// A step fails and its transaction opens on_failure, while someone cancels the run.
		race := func(lock bool) *db.ClaimStepRow {
			r := e.run()
			e.step(e.q, r.top, "fails")
			c := e.claim("w")
			tx, q := e.begin(c1)
			if lock {
				must(q.ReadRun(e.ctx, r.id))
			}
			must(q.FailStep(e.ctx, db.FailStepParams{ID: c.ID, WorkerID: text("w"), Attempt: c.Attempt, Error: []byte(`{"code": "x"}`), Column6: span(0)}))
			must(q.LockScope(e.ctx, r.top.id))
			must(q.FinishScope(e.ctx, db.FinishScopeParams{ID: r.top.id, Status: "failed"}))
			e.step(q, e.scope(q, r, pgtype.UUID{}, "@on_failure", nil), "tell")
			cancel := start(func() (any, error) {
				tx, err := c2.Begin(e.ctx)
				if err != nil {
					return nil, err
				}
				defer tx.Rollback(e.ctx)
				if err := cancelRun(e.ctx, db.New(tx), r.id, lock); err != nil {
					return nil, err
				}
				return nil, tx.Commit(e.ctx)
			})
			waiting(cancel) // so that it has got as far as it can
			done(tx.Commit(e.ctx))
			must(finish(cancel))
			return e.claim("w")
		}
		left := race(true)
		e.check("5: a step fails and opens on_failure during a cancel: nothing is left to claim", left == nil, left)
		left = race(false)
		e.check("6: without the two locks, a step can be claimed after the cancel", left != nil && left.Path == "tell", left)

		// Two workers stop the last two steps of a cancelled run at the same moment.
		stop := func(lock bool) (first, second int64) {
			r := e.run()
			e.step(e.q, r.top, "a")
			e.step(e.q, r.top, "b")
			a, b := e.claim("w"), e.claim("w")
			done(cancelRun(e.ctx, e.q, r.id, false))
			report := func(q *db.Queries, c *db.ClaimStepRow) (int64, error) {
				if lock {
					if _, err := q.LockRun(e.ctx, r.id); err != nil {
						return 0, err
					}
				}
				if _, err := q.CancelStep(e.ctx, db.CancelStepParams{ID: c.ID, WorkerID: text("w"), Attempt: c.Attempt}); err != nil {
					return 0, err
				}
				return q.CountRunningSteps(e.ctx, r.id)
			}
			tx1, q1 := e.begin(c1)
			tx2, q2 := e.begin(c2)
			first = must(report(q1, a))
			other := start(func() (int64, error) { return report(q2, b) })
			waiting(other)
			done(tx1.Commit(e.ctx))
			second = must(finish(other))
			done(tx2.Commit(e.ctx))
			return first, second
		}
		first, second := stop(true)
		e.check("7: two workers stop the last two steps at once: the second counts 0", first == 1 && second == 0, first, second)
		first, second = stop(false)
		e.check("8: without LockRun each counts 1, and nobody finishes the run", first == 1 && second == 1, first, second)
	})
}

// RequestCancel on a run that has finished is the last check of TestCancel.

func TestFindScope(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r, other := e.run(), e.run()
		must(e.q.FinishScope(e.ctx, db.FinishScopeParams{ID: r.top.id, Status: "failed", Error: []byte(`{"code": "x"}`)}))
		after := e.scope(e.q, r, pgtype.UUID{}, "@on_failure", nil)
		loop := e.step(e.q, other.top, "loop", kind("loop"), pending)
		e.scope(e.q, other, loop, "loop[0]", []byte(`{"iteration": 1}`))
		scope := func(r *run, path string) *db.FindScopeRow {
			return maybe(e.q.FindScope(e.ctx, db.FindScopeParams{RunID: r.id, Path: path}))
		}
		top := scope(r, "")
		e.check("1: the top scope, with its error", top != nil && top.ID == r.top.id && top.Status == "failed" && sameJSON(top.Error, `{"code": "x"}`), top)
		failure := scope(r, "@on_failure")
		e.check("2: the on_failure scope", failure != nil && failure.ID == after.id && failure.Status == "running" && failure.Error == nil, failure)
		e.check("3: an unknown path gives no row", scope(r, "loop[0]") == nil)
		same, round := scope(other, ""), scope(other, "loop[0]")
		e.check("4: the same path in another run is that run's scope", same != nil && same.ID == other.top.id && same.Status == "running", same)
		e.check("and a scope's variables come with it", round != nil && sameJSON(round.Vars, `{"iteration": 1}`), round)
	})
}

func TestFailPendingStep(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		fail := func(id pgtype.UUID) *pgtype.UUID {
			return maybe(e.q.FailPendingStep(e.ctx, db.FailPendingStepParams{ID: id, Error: []byte(`{"code": "bad_params"}`)}))
		}
		wrong := e.step(e.q, r.top, "wrong", pending)
		id := fail(wrong)
		e.check("1: a pending step has failed, with the error, a finish time, attempt 0 and no input",
			id != nil && *id == wrong && e.stepError(wrong) == "bad_params" && val[bool](e, e.conn,
				`SELECT status = 'failed' AND finished_at IS NOT NULL AND attempt = 0 AND input IS NULL FROM steps WHERE id = $1`, wrong))
		e.check("2: a second time gives no row", fail(wrong) == nil)
		running := e.step(e.q, r.top, "running")
		e.claim("w")
		queued := e.step(e.q, r.top, "queued")
		e.check("3: a queued or a running step gives no row, and is left alone",
			fail(queued) == nil && fail(running) == nil && e.stepStatus(queued) == "queued" && e.stepStatus(running) == "running")
	})
}

func TestStopQueuedSteps(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		lost := e.step(e.q, r.top, "lost", rerunSafe)
		e.claim("w")
		e.silence(lost)
		must(e.q.ReapLostSteps(e.ctx, reaper))
		e.exec(e.conn, `UPDATE steps SET run_at = now() + interval '1 hour' WHERE id = $1`, lost)
		again := e.step(e.q, r.top, "again", rerunSafe, attempts(3))
		e.fail(e.claim("w"), "w", `{"code": "busy", "retryable": true}`, true, time.Hour)
		running := e.step(e.q, r.top, "running")
		e.claim("w")
		never := e.step(e.q, r.top, "never")
		waits := e.step(e.q, r.top, "waits", pending)
		elsewhere := e.step(e.q, e.scope(e.q, r, pgtype.UUID{}, "@on_failure", nil), "elsewhere")

		got := map[pgtype.UUID]db.StopQueuedStepsRow{}
		for _, s := range must(e.q.StopQueuedSteps(e.ctx, r.top.id)) {
			got[s.ID] = s
		}
		over := func(id pgtype.UUID) bool {
			return val[bool](e, e.conn, `SELECT finished_at IS NOT NULL FROM steps WHERE id = $1`, id)
		}
		e.check("1: a step that never ran is skipped", e.stepStatus(never) == "skipped" && over(never) &&
			reflect.DeepEqual(got[never], db.StopQueuedStepsRow{ID: never, Path: "never", Status: "skipped"}), got[never])
		e.check("2: one that waits for another attempt has failed, with its last error", e.stepStatus(again) == "failed" && over(again) &&
			got[again].Status == "failed" && got[again].Attempt == 1 && got[again].Path == "again" && errorCode(got[again].Error) == "busy" && e.stepError(again) == "busy", got[again])
		e.check("3: one whose worker was lost has failed, with worker_lost",
			e.stepStatus(lost) == "failed" && got[lost].Status == "failed" && errorCode(got[lost].Error) == "worker_lost", got[lost])
		e.check("4: running and pending steps, and queued ones of another scope, are left alone",
			len(got) == 3 && e.stepStatus(running) == "running" && e.stepStatus(waits) == "pending" && e.stepStatus(elsewhere) == "queued", got)
		e.check("5: a second time gives no rows", len(must(e.q.StopQueuedSteps(e.ctx, r.top.id))) == 0)

		r = e.run()
		taken := e.step(e.q, r.top, "taken", priority(90))
		c1, _ := e.engine()
		_, q2 := e.engine()
		tx, q := e.begin(c1)
		c := must(q.ClaimStep(e.ctx, db.ClaimStepParams{WorkerID: text("w"), Column2: []string{"default"}}))
		stop := start(func() ([]db.StopQueuedStepsRow, error) { return q2.StopQueuedSteps(e.ctx, r.top.id) })
		waited := waiting(stop)
		done(tx.Commit(e.ctx))
		rows, err := finish(stop)
		e.check("6: for a step that a worker is claiming it waits, then leaves it running",
			c.ID == taken && waited && err == nil && len(rows) == 0 && e.stepStatus(taken) == "running", waited, err, rows)
	})
}

func TestClaimReturnsTheTimeLimit(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		same := true
		var got []pgtype.Interval
		for _, d := range []time.Duration{1500 * time.Millisecond, 90 * time.Second, 72 * time.Hour} {
			e.step(e.q, r.top, d.String(), limit(d))
			c := e.claim("w")
			got = append(got, c.Timeout)
			same = same && c.Timeout == span(d)
		}
		e.check("1: limits of 1.5 seconds, 90 seconds and 72 hours come back as they were given", same, got)
		e.step(e.q, r.top, "none")
		e.check("2: a step without a limit gives NULL", !e.claim("w").Timeout.Valid)
	})
}

func TestLostAndOverdueReturnTheAttempt(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		s := e.step(e.q, r.top, "s", rerunSafe)
		var attempts []int32
		for range 2 {
			e.claim("w")
			e.silence(s)
			for _, x := range must(e.q.ReapLostSteps(e.ctx, reaper)) {
				attempts = append(attempts, x.Attempt)
			}
		}
		e.check("ReapLostSteps 1: it returns the attempt that was lost", slices.Equal(attempts, []int32{1, 2}), attempts)
		e.claim("w")
		e.exec(e.conn, `UPDATE steps SET timeout_at = now() - interval '1 minute' WHERE id = $1`, s)
		late := must(e.q.ExpireOverdueSteps(e.ctx, span(time.Second)))
		e.check("ExpireOverdueSteps 1: it returns the attempt that ran out of time", len(late) == 1 && late[0].Attempt == 3, late)
	})
}

func TestCancelOpenScopes(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r, other := e.run(), e.run()
		loop := e.step(e.q, r.top, "loop", kind("loop"), pending)
		over := e.scope(e.q, r, loop, "loop[0]", nil)
		must(e.q.FinishScope(e.ctx, db.FinishScopeParams{ID: over.id, Status: "success"}))
		open := e.scope(e.q, r, loop, "loop[1]", nil)
		got := map[db.CancelOpenScopesRow]bool{}
		for _, s := range must(e.q.CancelOpenScopes(e.ctx, r.id)) {
			got[s] = true
		}
		again := must(e.q.CancelOpenScopes(e.ctx, r.id))
		e.check("1: it returns the scopes it closed, and none the second time", len(got) == 2 && len(again) == 0 &&
			got[db.CancelOpenScopesRow{ID: r.top.id}] && got[db.CancelOpenScopesRow{ID: open.id, Path: "loop[1]"}], got, again)
		e.check("and leaves another run's alone", must(e.q.LockScope(e.ctx, other.top.id)).Status == "running")
	})
}
