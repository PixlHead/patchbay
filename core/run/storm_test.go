package run

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk"
)

// Runs are cancelled at random moments, while eight workers run their steps and a reaper
// takes some of them away. Nothing may be left open, nothing may start after the cancel, and
// no step may have two results.
func TestStormOfCancels(t *testing.T) {
	v := newEnv(t)
	const runs, workers = 80, 8
	v.save("storm", steps(
		node("a", ""),
		node("b1", `"needs": ["a"], "retry": {"max_attempts": 3}`), node("b2", `"needs": ["a"]`), node("b3", `"needs": ["a"], "node": "t.unsafe"`),
		node("c", `"needs": ["b1", "b2", "b3"], "if": "${steps.b2.output.n != 1}"`), node("d", ""),
	)+onFailure(node("e1", `"needs": []`), node("e2", `"needs": []`)))

	ctx, stop := context.WithTimeout(t.Context(), 50*time.Second)
	defer stop()
	var started, active atomic.Int32
	active.Store(1)
	var others sync.WaitGroup
	check := func(what string, err error) {
		if err != nil && ctx.Err() == nil {
			t.Errorf("%s: %v", what, err)
		}
	}

	// The workers. Each has its own engine, as in its own process.
	for w := range workers {
		conn, e := testdb.Engine(t, v.cfg), New(v.e.nodes)
		name := string(rune('A' + w))
		random := rand.New(rand.NewPCG(uint64(w), 1))
		others.Go(func() {
			for ctx.Err() == nil {
				a, path, err := claim(ctx, conn, name)
				check("claim", err)
				if path == "" {
					if active.Load() == 0 {
						return
					}
					time.Sleep(time.Millisecond)
					continue
				}
				time.Sleep(time.Duration(random.IntN(3000)) * time.Microsecond)
				var canceling *bool // null when the step was taken away
				check("heartbeat", conn.QueryRow(ctx, `SELECT (SELECT r.cancel_requested_at IS NOT NULL FROM steps s JOIN runs r ON r.id = s.run_id
					WHERE s.id = $1 AND s.worker_id = $2 AND s.attempt = $3 AND s.status = 'running')`, a.Step, a.Worker, a.Number).Scan(&canceling))
				switch n := random.IntN(20); {
				case canceling != nil && *canceling && n < 16:
					err = e.Canceled(ctx, conn, a)
				case n < 3:
					err = e.fail(ctx, conn, a, &sdk.Error{Code: "broken", Message: "no"}, after(0))
				case n < 6:
					err = e.fail(ctx, conn, a, &sdk.Error{Code: "busy", Message: "no", Retryable: true}, after(0))
				case n == 6:
					err = e.Complete(ctx, conn, a, []byte(`{"n": 1}`))
				default:
					err = e.Complete(ctx, conn, a, []byte(`{"n": 2}`))
				}
				if !errors.Is(err, ErrNotYours) {
					check("report "+path, err)
				}
			}
		})
	}
	// The reaper takes steps from workers that are only slow.
	reaper := testdb.Engine(t, v.cfg)
	others.Go(func() {
		for ctx.Err() == nil && active.Load() != 0 {
			_, err := v.e.Reap(ctx, reaper, 2500*time.Microsecond)
			check("reap", err)
			time.Sleep(3 * time.Millisecond)
		}
	})
	// After every commit, a run that is not over has a step that a worker or the reaper picks up.
	watcher := testdb.Engine(t, v.cfg)
	looks := 0
	others.Go(func() {
		for ; ctx.Err() == nil && active.Load() != 0; looks++ {
			var stuck int
			check("watch", watcher.QueryRow(ctx, `SELECT count(*) FROM runs r WHERE status = 'running'
				AND NOT EXISTS (SELECT 1 FROM steps s WHERE s.run_id = r.id AND s.status IN ('queued', 'running'))`).Scan(&stuck))
			if stuck > 0 {
				t.Errorf("%d runs have nothing that would move them along", stuck)
				return
			}
		}
	})
	// And those who start the runs and cancel most of them.
	var canceled atomic.Int32
	var starters sync.WaitGroup
	for s := range 4 {
		conn := testdb.Engine(t, v.cfg)
		random := rand.New(rand.NewPCG(uint64(s), 2))
		starters.Go(func() {
			for started.Add(1) <= runs && ctx.Err() == nil {
				id, err := v.e.Start(ctx, conn, "storm", []byte(`{}`), "wf_engine")
				check("start", err)
				if random.IntN(5) == 0 {
					continue
				}
				time.Sleep(time.Duration(random.IntN(40)) * time.Millisecond)
				_, err = v.e.Cancel(ctx, conn, id, "wf_engine")
				if _, over := errors.AsType[*Refused](err); over {
					continue
				}
				check("cancel", err)
				canceled.Add(1)
			}
		})
	}
	starters.Wait()
	// The workers go on until every run is over.
	for ctx.Err() == nil && v.one(`SELECT count(*)::text FROM runs WHERE status = 'running'`) != "0" {
		time.Sleep(5 * time.Millisecond)
	}
	active.Store(0)
	others.Wait()
	if ctx.Err() != nil {
		t.Error("the storm did not end in time")
	}

	for what, sql := range map[string]string{
		"runs that are open":                  `SELECT count(*) FROM runs WHERE finished_at IS NULL OR status NOT IN ('success', 'failed', 'canceled')`,
		"scopes that are open":                `SELECT count(*) FROM scopes WHERE finished_at IS NULL OR status = 'running'`,
		"steps that are open":                 `SELECT count(*) FROM steps WHERE finished_at IS NULL OR status NOT IN ('success', 'failed', 'skipped', 'canceled')`,
		"cancelled runs that ended otherwise": `SELECT count(*) FROM runs WHERE (cancel_requested_at IS NOT NULL) <> (status = 'canceled')`,
		// A claim that comes just before the cancel can have the higher id of the two.
		"steps queued after the cancel": `SELECT count(*) FROM events c JOIN events e ON e.run_id = c.run_id AND e.id > c.id
			WHERE c.type = 'run.cancel_requested' AND e.type IN ('step.queued', 'scope.opened')`,
		"runs without exactly one end": `SELECT count(*) FROM runs r WHERE 1 <> (SELECT count(*) FROM events e WHERE e.run_id = r.id AND e.type IN ('run.succeeded', 'run.failed', 'run.canceled'))`,
		"runs whose end is not the last event": `SELECT count(*) FROM runs r WHERE (SELECT type FROM events e WHERE e.run_id = r.id ORDER BY id DESC LIMIT 1)
			<> CASE status WHEN 'success' THEN 'run.succeeded' ELSE 'run.' || status END`,
		"steps whose events disagree with their state": `SELECT count(*) FROM steps s
			WHERE 1 <> (SELECT count(*) FROM events e WHERE e.step_id = s.id AND e.type IN ('step.succeeded', 'step.failed', 'step.skipped', 'step.canceled'))
			   OR (SELECT type FROM events e WHERE e.step_id = s.id ORDER BY id DESC LIMIT 1) <> CASE status WHEN 'success' THEN 'step.succeeded' ELSE 'step.' || status END
			   OR attempt <> (SELECT count(*) FROM events e WHERE e.step_id = s.id AND e.type = 'step.claimed')`,
		"scopes whose events disagree with their state": `SELECT count(*) FROM scopes s
			WHERE (SELECT string_agg(type, ',' ORDER BY id) FROM events e WHERE e.scope_id = s.id AND e.type LIKE 'scope.%')
			   <> 'scope.opened,' || CASE status WHEN 'success' THEN 'scope.succeeded' ELSE 'scope.' || status END`,
		"losses without exactly one ping": `SELECT count(*) FROM events e WHERE type = 'worker.lost' AND 1 <> (SELECT count(*) FROM notifications n
			WHERE n.kind = 'worker_lost' AND n.run_id = e.run_id AND n.payload->>'step' = e.data->>'path' AND n.payload->'attempt' = e.data->'attempt')`,
		"runs without the ping they should have": `SELECT count(*) FROM runs r WHERE (status = 'failed')::int <> (SELECT count(*) FROM notifications n WHERE n.kind = 'run_failed' AND n.run_id = r.id)`,
		"unsafe steps that ran twice":            `SELECT count(*) FROM steps WHERE node = 't.unsafe' AND attempt > 1`,
	} {
		if n := v.one(`SELECT (` + sql + `)::text`); n != "0" {
			t.Errorf("%s: %s", what, n)
		}
	}
	// Otherwise the storm was none.
	if total := v.one(`SELECT count(*)::text FROM runs`); total != "80" {
		t.Errorf("%s runs", total)
	}
	lost := v.one(`SELECT count(*)::text FROM events WHERE type = 'worker.lost'`)
	if canceled.Load() < runs/4 || lost == "0" || looks < 10 {
		t.Errorf("only %d runs were cancelled, %s steps lost, and %d looks taken", canceled.Load(), lost, looks)
	}
	t.Logf("%d of %d runs cancelled, %s steps lost, %d looks", canceled.Load(), runs, lost, looks)
}
