package worker

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk"
)

// The database goes away for each worker again and again, at any moment: in a claim, in a
// heartbeat, in a report. Runs are cancelled meanwhile, and a reaper takes the steps that
// count as lost. Every run must end once the database stays, and no unsafe step may run twice.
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
	outages, calm := context.WithCancel(ctx)
	var others, cutting sync.WaitGroup
	for _, w := range workers {
		cutting.Go(func() {
			for sleep(outages, time.Duration(rand.IntN(150))*time.Millisecond) {
				w.line.cut()
				sleep(outages, time.Duration(rand.IntN(60))*time.Millisecond)
				w.line.mend()
			}
			w.line.mend()
		})
	}
	reaper := testdb.Engine(t, e.cfg)
	others.Go(func() {
		for sleep(ctx, 20*time.Millisecond) {
			if _, err := e.engine.Reap(t.Context(), reaper, 500*time.Millisecond, run.DefaultRestarts); err != nil {
				t.Errorf("the reaper: %v", err)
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
	// The outages go on while the runs do, but not for ever: on a busy machine nothing gets
	// through between two of them.
	const open = `SELECT count(*)::text FROM runs WHERE finished_at IS NULL`
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && e.one(open) != "0"; {
		time.Sleep(5 * time.Millisecond)
	}
	calm()
	cutting.Wait()
	t.Logf("%s runs were open when the outages stopped", e.one(open))
	e.until("0", open)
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
