package worker

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// The database goes away for each worker again and again, at any moment: in a claim, in a
// heartbeat, in a report. Runs are cancelled meanwhile, and a reaper takes the steps that
// count as lost. Every run must end, and no unsafe step may run twice.
func TestStormOfOutages(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	unsafe := map[string]int{} // how often each one ran
	work := func(ctx context.Context, call safeCall) (object, error) {
		call.Log.Printf("working")
		if !sleep(ctx, time.Duration(rand.IntN(15))*time.Millisecond) {
			return nil, ctx.Err()
		}
		if rand.IntN(5) == 0 {
			return nil, sdk.Retry("busy", "not now")
		}
		return object{"ok": true}, nil
	}
	for _, path := range []string{"a", "b", "c", "e"} {
		e.does[path] = work
	}
	e.does["d"] = func(ctx context.Context, call safeCall) (object, error) {
		mu.Lock()
		unsafe[call.Key]++
		mu.Unlock()
		return work(ctx, call)
	}
	const retry = `"retry": {"max_attempts": 3, "initial_delay": "5ms"}`
	body := steps(node("a", retry), node("b", retry+`, "needs": ["a"]`), node("c", retry+`, "needs": ["a"]`),
		node("d", `"needs": ["a"], "node": "t.unsafe"`), node("e", `"needs": ["b", "c", "d"]`))

	var workers []*started
	for range 3 {
		workers = append(workers, e.worker(4, func(t *timing) {
			t.poll, t.silence, t.grace, t.answer = 20*time.Millisecond, 200*time.Millisecond, 100*time.Millisecond, time.Second
		}))
	}
	// A worker that cannot reach the database at its start gives up, as it should.
	e.until("3", `SELECT count(*)::text FROM events WHERE type = 'worker.started'`)
	ctx, end := context.WithCancel(t.Context())
	var others sync.WaitGroup
	for _, w := range workers {
		others.Go(func() {
			for sleep(ctx, time.Duration(rand.IntN(150))*time.Millisecond) {
				w.line.cut()
				sleep(ctx, time.Duration(rand.IntN(60))*time.Millisecond)
				w.line.mend()
			}
			w.line.mend()
		})
	}
	reaper := testdb.Engine(t, e.cfg)
	others.Go(func() { // as session 4 of M3 will do it
		for sleep(ctx, 20*time.Millisecond) {
			err := pgx.BeginFunc(t.Context(), reaper, func(tx pgx.Tx) error {
				lost, err := db.New(tx).ReapLostSteps(t.Context(), db.ReapLostStepsParams{Column1: pgtype.Interval{Microseconds: 500_000, Valid: true}, Column2: 3})
				if err != nil {
					return err
				}
				return e.engine.Lost(t.Context(), tx, lost)
			})
			if err != nil {
				t.Logf("the reaper: %v", err) // a deadlock. It tries again
			}
		}
	})
	for i := range 60 {
		id := e.start(body)
		time.Sleep(time.Duration(rand.IntN(40)) * time.Millisecond)
		if i%3 == 0 {
			_, _ = e.engine.Cancel(t.Context(), e.conn, id, "wf_engine") // it may be over already
		}
	}
	e.until("0", `SELECT count(*)::text FROM runs WHERE finished_at IS NULL`)
	end()
	others.Wait()
	for _, w := range workers {
		w.stop()
		if err := <-w.end; err != nil {
			t.Errorf("a worker ended with %v", err)
		}
	}

	for what, sql := range map[string]string{
		"steps that are open": `SELECT count(*) FROM steps WHERE finished_at IS NULL`,
		"steps without exactly one end": `SELECT count(*) FROM steps s
			WHERE 1 <> (SELECT count(*) FROM events e WHERE e.step_id = s.id AND e.type IN ('step.succeeded', 'step.failed', 'step.skipped', 'step.canceled'))`,
		"steps with other claims than attempts": `SELECT count(*) FROM steps s
			WHERE attempt <> (SELECT count(*) FROM events e WHERE e.step_id = s.id AND e.type = 'step.claimed')`,
		"cancelled runs that ended otherwise": `SELECT count(*) FROM runs WHERE (cancel_requested_at IS NOT NULL) <> (status = 'canceled')`,
	} {
		if n := e.one(`SELECT (` + sql + `)::text`); n != "0" {
			t.Errorf("%s: %s", what, n)
		}
	}
	for step, times := range unsafe {
		if times != 1 {
			t.Errorf("the unsafe step %s ran %d times", step, times)
		}
	}
	t.Logf("runs: %s; steps lost: %s; unsafe steps: %d", e.one(`SELECT string_agg(status || ' ' || n, ', ') FROM (SELECT status, count(*) n FROM runs GROUP BY 1) x`),
		e.one(`SELECT count(*)::text FROM events WHERE type = 'worker.lost'`), len(unsafe))
}
