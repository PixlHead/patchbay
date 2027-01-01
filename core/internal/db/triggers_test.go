package db_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// The test plan of docs/design/m5-triggers.patch: what the statements for the limit on runs and
// for schedules guarantee. The numbers are those of the plan. Its part on FinishedRuns is in
// TestConcurrencySlot.

func (e *env) runAs(status string, change ...func(*db.CreateRunParams)) pgtype.UUID {
	r := must(e.tryRun(e.q, append(change, func(p *db.CreateRunParams) { p.Status = status })...))
	return r.id
}

// limit gives the workflow a new version with this limit, or without one.
func (e *env) limit(sha, concurrency string) {
	v := must(e.q.InsertWorkflowVersion(e.ctx, db.InsertWorkflowVersionParams{
		WorkflowID: workflow, Column2: []byte(`{` + concurrency + `}`), Sha256: sha, Column4: []byte(`{}`),
	}))
	e.setCurrent(v.ID)
}

func (e *env) end(q *db.Queries, run pgtype.UUID, status string) bool {
	return maybe(q.FinishRun(e.ctx, db.FinishRunParams{ID: run, Status: status})) != nil
}

func TestCreateRunThatIsOver(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		state := func(id pgtype.UUID) string {
			return val[string](e, e.conn, `SELECT status || ' ' || (started_at IS NOT NULL) || ' ' || (finished_at IS NOT NULL) || ' ' || coalesce(error->>'code', '-') FROM runs WHERE id = $1`, id)
		}
		failed := e.runAs("failed", func(p *db.CreateRunParams) { p.Error = []byte(`{"code": "concurrency_limit"}`) })
		e.check("1: failed: finished, never started, with its error", state(failed) == "failed false true concurrency_limit", state(failed))
		skipped := e.runAs("skipped", dedupe("key"))
		e.check("2: skipped: finished, never started", state(skipped) == "skipped false true -", state(skipped))
		e.check("2: a key that is taken gives no row", must(e.tryRun(e.q, dedupe("key"))) == nil)
		found := must(e.q.FindRun(e.ctx, text("key")))
		e.check("FindRun 1: the run of a key, with its status", found == db.FindRunRow{ID: skipped, Status: "skipped"}, found)
		e.check("FindRun: a key that nobody has gives no row", maybe(e.q.FindRun(e.ctx, text("other"))) == nil)
	})
}

func TestQueuesWithRoom(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		has := func(q *db.Queries) bool {
			list := must(q.QueuesWithRoom(e.ctx, 10))
			return slices.Equal(list, []string{workflow})
		}
		e.limit("one", `"concurrency": {"limit": 1}`)
		running := e.runAs("running")
		first := e.runAs("queued")
		n := must(e.q.CountRunningRuns(e.ctx, workflow))
		e.check("CountRunningRuns 1: a queued run is counted apart", n == db.CountRunningRunsRow{Running: 1, Queued: 1}, n)
		e.check("1: not while the limit is reached", !has(e.q))
		e.check("FinishRun 1: a queued run cannot succeed or fail", !e.end(e.q, first, "success") && !e.end(e.q, first, "failed"))
		e.end(e.q, running, "success")
		n = must(e.q.CountRunningRuns(e.ctx, workflow))
		e.check("CountRunningRuns 1: a finished run is not counted", n == db.CountRunningRunsRow{Queued: 1}, n)
		e.check("1: once a run has ended", has(e.q))
		must(e.q.StartQueuedRun(e.ctx, db.StartQueuedRunParams{ID: first, PolicyVersionID: e.policy}))
		second := e.runAs("queued")
		e.check("1: not when the next one has taken the place", !has(e.q))
		e.limit("two", `"concurrency": {"limit": 2}`)
		e.check("2: when the limit was raised", has(e.q))
		e.limit("none", ``)
		e.check("2: a current version without a limit", has(e.q))
		e.exec(e.conn, `UPDATE workflows SET enabled = false`)
		e.check("3: not a workflow that is switched off", len(must(e.q.QueuesWithRoom(e.ctx, 10))) == 0)
		e.exec(e.conn, `UPDATE workflows SET enabled = true`)

		// A cancel holds the run and may still be rolled back.
		third := e.runAs("queued")
		c, _ := e.engine()
		tx, q := e.begin(c)
		must(q.LockRun(e.ctx, second))
		next := must(e.q.NextQueuedRun(e.soon(), workflow))
		e.check("NextQueuedRun 1: a run that another transaction holds is passed over", next == third)
		must(q.RequestCancel(e.ctx, second))
		ended := e.end(q, second, "canceled")
		done(tx.Commit(e.ctx))
		e.check("FinishRun 1: a queued run can be cancelled, and never gets a started_at", ended && val[bool](e, e.conn,
			`SELECT status = 'canceled' AND started_at IS NULL AND finished_at IS NOT NULL FROM runs WHERE id = $1`, second))
		e.check("FinishRun 2: StartQueuedRun after that gives no row", maybe(e.q.StartQueuedRun(e.ctx, db.StartQueuedRunParams{ID: second, PolicyVersionID: e.policy})) == nil)
	})
}

func TestLockSchedule(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		past := time.Now().Add(-time.Hour).Truncate(time.Second)
		nightly := db.LockScheduleParams{WorkflowID: workflow, TriggerID: "nightly"}
		e.schedule(e.q, workflow, "nightly", past)
		a, _ := e.engine()
		b, _ := e.engine()
		// take is what a clock does first with a schedule that is due.
		take := func(ctx context.Context, q *db.Queries) (pgtype.Timestamptz, error) {
			if err := q.LockWorkflow(ctx, workflow); err != nil {
				return pgtype.Timestamptz{}, err
			}
			return q.LockSchedule(ctx, nightly)
		}
		advance := func(q *db.Queries, next time.Time, last pgtype.Timestamptz) {
			done(q.AdvanceSchedule(e.ctx, db.AdvanceScheduleParams{WorkflowID: workflow, TriggerID: "nightly", NextFireAt: at(next), LastFireAt: last}))
		}

		tx, q := e.begin(a)
		must(take(e.ctx, q))
		later, lq := e.begin(b)
		second := start(func() (pgtype.Timestamptz, error) { return take(e.ctx, lq) })
		waited := waiting(second)
		advance(q, time.Now().Add(time.Hour), at(past))
		done(tx.Commit(e.ctx))
		e.check("1: a second clock waits for the first at LockWorkflow, and then gets no row", waited && maybe(finish(second)) == nil, waited)
		done(later.Commit(e.ctx))

		// Without LockWorkflow, to see the lock of the row alone.
		advance(e.q, past, pgtype.Timestamptz{})
		e.check("AdvanceSchedule 1: with no slot that was run, last_fire_at stays",
			val[bool](e, e.conn, `SELECT last_fire_at = $1 AND next_fire_at = $1 FROM trigger_state`, past))
		tx, q = e.begin(a)
		must(q.ListTriggers(e.ctx, workflow))
		newer := past.Add(time.Minute)
		e.schedule(q, workflow, "nightly", newer)
		listed := must(db.New(b).DueSchedules(e.soon(), 10))
		e.check("DueSchedules 1: one that a save holds is still listed, with its old slot", len(listed) == 1 && listed[0].NextFireAt.Time.Equal(past), listed)
		locked := start(func() (pgtype.Timestamptz, error) { return db.New(b).LockSchedule(e.ctx, nightly) })
		waited = waiting(locked)
		done(tx.Commit(e.ctx))
		slot := must(finish(locked))
		e.check("2: while a save holds the row it waits, and then has the new slot", waited && slot.Time.Equal(newer), waited, slot)

		// A save and a clock, again and again at the same moment.
		turns := func(c *pgx.Conn, f func(*db.Queries) error) <-chan result[int] {
			return start(func() (int, error) {
				for i := range 50 {
					if err := pgx.BeginFunc(e.ctx, c, func(tx pgx.Tx) error { return f(db.New(tx)) }); err != nil {
						return i, err
					}
				}
				return 50, nil
			})
		}
		saves := turns(a, func(q *db.Queries) error {
			if err := q.LockWorkflow(e.ctx, workflow); err != nil {
				return err
			}
			_, err := q.ListTriggers(e.ctx, workflow)
			return err
		})
		clocks := turns(b, func(q *db.Queries) error {
			_, err := take(e.ctx, q)
			return err
		})
		_, saveErr := finish(saves)
		_, clockErr := finish(clocks)
		e.check("3: a clock and a save that both lock the workflow first take turns, without a deadlock", saveErr == nil && clockErr == nil, saveErr, clockErr)

		e.exec(e.conn, `UPDATE workflows SET enabled = false`)
		e.check("4: a workflow that is switched off gives no row", maybe(e.q.LockSchedule(e.ctx, nightly)) == nil)
		e.exec(e.conn, `UPDATE workflows SET enabled = true`)
		e.exec(e.conn, `UPDATE trigger_state SET enabled = false`)
		e.check("4: nor does a trigger that is switched off", maybe(e.q.LockSchedule(e.ctx, nightly)) == nil)
	})
}
