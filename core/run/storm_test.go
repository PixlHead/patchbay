package run

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Runs are cancelled at random moments, while eight workers run their steps and a reaper
// takes some of them away. Nothing may be left open, nothing may start after the cancel, and
// no step may have two results.
func TestStormOfCancels(t *testing.T) {
	v := newEnv(t)
	storm(v, weather{runs: 80, canceled: 80, broken: 3, busy: 3}, steps(
		node("a", ""),
		node("b1", `"needs": ["a"], "retry": {"max_attempts": 3}`), node("b2", `"needs": ["a"]`), node("b3", `"needs": ["a"], "node": "t.unsafe"`),
		node("c", `"needs": ["b1", "b2", "b3"], "if": "${steps.b2.output.n != 1}"`), node("d", ""),
	)+onFailure(node("e1", `"needs": []`), node("e2", `"needs": []`)))
}

// The same with containers inside each other, waits, time limits that are over soon and two
// clocks. A step that fails closes what is open beside it while others go up.
func TestStormOfContainers(t *testing.T) {
	v := newEnv(t)
	storm(v, weather{runs: 160, canceled: 25, broken: 1, busy: 2, clocks: 2}, steps(
		node("a", ""),
		choice("s", `"needs": ["a"], "timeout": "60ms", "on_error": "continue"`,
			when("one", "steps.a.output.n == 2",
				node("x1", `"needs": []`), node("x2", `"needs": [], "retry": {"max_attempts": 3}`), wait("w", `"needs": [], "for": "5ms"`),
				choice("deep", `"needs": ["x1"]`, when("two", "true", node("d1", ""), wait("w", `"for": "3ms"`), node("d2", `"node": "t.unsafe"`)))),
			otherwise(node("y", ""), wait("w", `"for": "2ms"`))),
		choice("t", `"needs": ["a"]`, when("one", "true",
			choice("deep", `"needs": []`, when("two", "true", choice("deeper", `"needs": []`, when("three", "true", node("p1", ""), node("p2", ""))), wait("w", `"needs": [], "for": "15ms"`))),
			node("p3", `"needs": []`))),
		node("n", `"needs": ["a"], "retry": {"max_attempts": 2}`),
		// In a quarter of the runs, the step after this wait fails while t is still waiting.
		wait("w", `"needs": ["a"], "for": "10ms"`),
		node("breaks", `"needs": ["w"], "if": "${run.id matches '[0-3]$'}", "with": {"x": "${1 / 0}"}`),
		node("z", `"needs": ["s", "t", "n", "breaks"]`),
	)+onFailure(choice("e", `"needs": []`, when("one", "true", node("e1", ""), wait("w", `"for": "2ms"`))), node("e2", `"needs": []`)))

	nothingAfterTheEnd(v, "^(s|t)/")
	sawAll(v, map[string]string{
		"runs that succeeded":               `SELECT count(*) FROM runs WHERE status = 'success'`,
		"containers past their time limit":  `SELECT count(*) FROM events WHERE type = 'step.failed' AND data->>'path' = 's' AND data->>'code' = 'timeout'`,
		"containers closed by a failure":    `SELECT count(*) FROM events WHERE type = 'step.canceled' AND data->>'path' IN ('s', 't') AND data->>'reason' = 'scope_failed'`,
		"results of steps in closed scopes": resultsInClosedScopes,
	})
}

// The same with all four types: a foreach with items that fail, loops with and without a delay,
// and one with so many iterations that the clock has to go on with it, up to four deep.
func TestStormOfAllTypes(t *testing.T) {
	v := newEnv(t)
	storm(v, weather{runs: 100, canceled: 25, broken: 1, busy: 2, clocks: 2}, steps(
		node("a", ""),
		foreach("f", `"needs": ["a"], "items": "${0..6}", "concurrency": 3, "timeout": "150ms", "on_error": "continue"`,
			node("x", `"if": "${item != 2}", "retry": {"max_attempts": 3}`),
			choice("s", "", when("odd", "index % 2 == 1", loop("l", `"max_iterations": 3, "delay": "2ms", "until": "${steps.y.output.n == 1}", "on_exhausted": "continue"`, node("y", ""))),
				otherwise(node("y", `"node": "t.unsafe"`), wait("w", `"for": "1ms"`)))),
		foreach("g", `"needs": ["a"], "items": [1, 2, 3, 4], "concurrency": 2, "on_item_error": "continue"`,
			node("x", `"retry": {"max_attempts": 2}`), node("y", "")),
		loop("l", `"needs": ["a"], "max_iterations": 4, "until": "${steps.in.output[0].n == 1}", "on_exhausted": "continue"`,
			foreach("in", `"items": [1, 2], "concurrency": 2`, node("x", ""))),
		// Its iterations have nothing to do, so one transaction cannot open them all.
		loop("many", `"needs": ["a"], "if": "${run.id matches '[4-b]$'}", "max_iterations": 130`, node("x", `"if": "${false}"`)),
		// In a quarter of the runs, the step after this wait fails while the rest is going on.
		wait("w", `"needs": ["a"], "for": "25ms"`),
		node("breaks", `"needs": ["w"], "if": "${run.id matches '[0-3]$'}", "with": {"x": "${1 / 0}"}`),
		node("z", `"needs": ["f", "g", "l", "many", "breaks"]`),
	)+onFailure(foreach("e", `"items": [1, 2, 3], "concurrency": 2, "on_item_error": "continue"`, node("x", ""), wait("w", `"for": "2ms"`))))

	nothingAfterTheEnd(v, `^(f|g|l|many)\[`)
	none(v, map[string]string{
		"a foreach had more scopes open than it may": `SELECT count(*) FROM (
			SELECT s.path, sum(CASE e.type WHEN 'scope.opened' THEN 1 ELSE -1 END) OVER (PARTITION BY s.id ORDER BY e.id) AS open
			FROM events e JOIN scopes c ON c.id = e.scope_id JOIN steps s ON s.id = c.parent_step_id WHERE s.kind = 'foreach' AND e.type LIKE 'scope.%') t
			WHERE open > CASE path WHEN 'f' THEN 3 ELSE 2 END`,
		"a loop had two iterations open": `SELECT count(*) FROM (
			SELECT sum(CASE e.type WHEN 'scope.opened' THEN 1 ELSE -1 END) OVER (PARTITION BY s.id ORDER BY e.id) AS open
			FROM events e JOIN scopes c ON c.id = e.scope_id JOIN steps s ON s.id = c.parent_step_id WHERE s.kind = 'loop' AND e.type LIKE 'scope.%') t WHERE open > 1`,
		"containers whose scopes are not numbered from 0 on": `SELECT count(*) FROM steps s JOIN LATERAL (
			SELECT count(*) AS n, max(substring(path FROM '\[(\d+)\]$')::int) AS last FROM scopes WHERE parent_step_id = s.id) c ON true
			WHERE s.kind IN ('foreach', 'loop') AND c.n > 0 AND c.last <> c.n - 1`,
		"a foreach succeeded without all its items": `SELECT count(*) FROM steps WHERE kind = 'foreach' AND status = 'success'
			AND (done_children <> expected_children OR jsonb_array_length(output) <> expected_children)`,
		"loops that ended too early or too late": `SELECT count(*) FROM steps WHERE status = 'success' AND (path = 'many' AND done_children <> 130 OR path = 'l' AND output->0->>'n' <> '1')
			OR kind = 'loop' AND status = 'failed' AND error->>'code' = 'exhausted' AND done_children <> CASE path WHEN 'l' THEN 4 ELSE 3 END`,
	})
	sawAll(v, map[string]string{
		"runs that succeeded":                `SELECT count(*) FROM runs WHERE status = 'success'`,
		"a foreach past its time limit":      `SELECT count(*) FROM events WHERE type = 'step.failed' AND data->>'path' = 'f' AND data->>'code' = 'timeout'`,
		"a foreach closed by one of its own": `SELECT count(*) FROM steps WHERE path = 'f' AND status = 'failed' AND error->>'step' LIKE 'f[%'`,
		"items that were allowed to fail":    `SELECT count(*) FROM steps WHERE path = 'g' AND status = 'success' AND failed_children > 0`,
		"loops that ran out":                 `SELECT count(*) FROM events WHERE type = 'step.failed' AND data->>'code' = 'exhausted'`,
		"loops closed by a failure":          `SELECT count(*) FROM events WHERE type = 'step.canceled' AND data->>'path' IN ('l', 'many') AND data->>'reason' = 'scope_failed'`,
		"loops that the clock went on with":  `SELECT count(*) FROM events WHERE type = 'step.waiting' AND data->>'path' = 'many' AND data->>'for' = 'timer'`,
		"results of steps in closed scopes":  resultsInClosedScopes,
	})
}

// The same with three workflows, each with a limit on runs at once that changes all the time and a
// schedule that has to catch up, and with a second reaper that can take steps of the same runs. Before each statement there is a
// pause, now and then a long one, so that the transactions meet in ways they rarely do otherwise.
func TestStormOfLimits(t *testing.T) {
	v := newEnv(t)
	storm(v, weather{runs: 90, canceled: 25, broken: 1, busy: 2, clocks: 2, reapers: 2, limited: 3, slots: 20, pause: time.Millisecond}, steps(
		node("a", ""),
		foreach("f", `"items": [1, 2, 3], "concurrency": 2`, node("x", `"retry": {"max_attempts": 2}`)),
		node("z", ""),
	)+onFailure(node("e", "")))

	none(v, map[string]string{
		"times that a workflow had more runs than its limit ever was": `SELECT count(*) FROM (
			SELECT sum(CASE WHEN e.type = 'run.started' OR e.data->>'status' = 'running' THEN 1 WHEN e.type IN ('run.succeeded', 'run.failed', 'run.canceled') THEN -1 ELSE 0 END)
				OVER (PARTITION BY r.workflow_id ORDER BY e.id) AS running
			FROM events e JOIN runs r ON r.id = e.run_id WHERE e.type LIKE 'run.%' AND r.started_at IS NOT NULL) t WHERE running > 2`,
		"runs whose events disagree on how they began": `SELECT count(*) FROM runs r WHERE (started_at IS NOT NULL) <> EXISTS (
			SELECT 1 FROM events e WHERE e.run_id = r.id AND (e.type = 'run.started' OR e.type = 'run.created' AND e.data->>'status' = 'running'))`,
		"slots that a clock wanted to handle again": `SELECT count(*) FROM events WHERE type = 'trigger.slots_skipped'`,
		"runs that never started and have a scope":  `SELECT count(*) FROM runs r WHERE started_at IS NULL AND EXISTS (SELECT 1 FROM scopes s WHERE s.run_id = r.id)`,
	})
	sawAll(v, map[string]string{
		"runs that succeeded":              `SELECT count(*) FROM runs WHERE status = 'success'`,
		"runs that waited and started":     `SELECT count(*) FROM events WHERE type = 'run.started'`,
		"runs cancelled before they began": `SELECT count(*) FROM runs WHERE status = 'canceled' AND started_at IS NULL`,
		"runs that the limit skipped":      `SELECT count(*) FROM runs WHERE status = 'skipped'`,
		"runs that the limit failed":       `SELECT count(*) FROM runs WHERE error->>'code' = 'concurrency_limit'`,
	})
}

// The same with steps that wait for a person, with and without a reaper: gates of the policy and of the
// workflow, approval steps, in and beside containers and in on_failure. Three people say yes and no
// while many requests run out of time. Without a reaper nobody takes a step before its run, so then
// there is no deadlock at all.
func TestStormOfApprovals(t *testing.T) {
	for _, calm := range []bool{false, true} {
		t.Run(map[bool]string{false: "with a reaper", true: "without one"}[calm], func(t *testing.T) {
			v := newEnv(t)
			v.policy(`{"require_approval": {"external.delete": "always"}, "approval_timeout": "80ms"}`)
			deadlocks := storm(v, weather{runs: 120, canceled: 25, broken: 1, busy: 2, clocks: 2, people: 3, calm: calm}, steps(
				node("a", ""),
				node("g1", `"needs": ["a"], "node": "t.delete", "retry": {"max_attempts": 3}, "on_error": "continue"`),
				node("g2", `"needs": ["a"], "node": "t.unsafe", "require_approval": true, "on_error": "continue"`),
				approval("ask", `"needs": ["a"], "timeout": "50ms", "on_error": "continue"`),
				foreach("f", `"needs": ["a"], "items": [1, 2, 3, 4], "concurrency": 2, "timeout": "300ms", "on_error": "continue"`,
					node("g", `"node": "t.delete", "if": "${item != 2}"`), wait("w", `"for": "2ms"`), approval("ask", `"timeout": "40ms", "on_error": "continue"`)),
				choice("s", `"needs": ["a"]`, when("one", "steps.a.output.n == 2",
					approval("ask", `"needs": [], "on_error": "continue"`), node("g", `"needs": [], "node": "t.delete", "on_error": "continue"`), node("y", `"needs": ["ask", "g"]`)),
					otherwise(node("y", ""))),
				// In a quarter of the runs, the step after this wait fails while the rest is going on.
				wait("w", `"needs": ["a"], "for": "30ms"`),
				node("breaks", `"needs": ["w"], "if": "${run.id matches '[0-3]$'}", "with": {"x": "${1 / 0}"}`),
				node("z", `"needs": ["g1", "g2", "ask", "f", "s", "breaks"]`),
			)+onFailure(approval("ask", `"timeout": "30ms", "on_error": "continue"`), node("g", `"node": "t.delete"`)))
			if calm && deadlocks > 0 {
				t.Errorf("%d deadlocks without a reaper", deadlocks)
			}

			nothingAfterTheEnd(v, `^(f\[|s/)`)
			const gated = `(s.node = 't.delete' OR s.step_key = 'g2')`
			none(v, map[string]string{
				"gated steps that ran without a yes": `SELECT count(*) FROM steps s WHERE ` + gated + ` AND attempt > 0 AND NOT EXISTS (SELECT 1 FROM approvals a WHERE a.step_id = s.id AND a.status = 'approved')`,
				"gated steps that were in the queue before the yes": `SELECT count(*) FROM steps s JOIN events q ON q.step_id = s.id AND q.type IN ('step.queued', 'step.claimed') WHERE ` + gated + `
					AND NOT EXISTS (SELECT 1 FROM events d WHERE d.step_id = s.id AND d.id < q.id AND d.type = 'approval.decided' AND d.data->>'decision' = 'approved')`,
				"approval steps that succeeded without a yes": `SELECT count(*) FROM steps s WHERE kind = 'approval' AND status = 'success' AND NOT EXISTS (SELECT 1 FROM approvals a WHERE a.step_id = s.id AND a.status = 'approved')`,
				"approval steps that a worker had":            `SELECT count(*) FROM steps WHERE kind = 'approval' AND attempt > 0`,
				"requests of steps that need none":            `SELECT count(*) FROM approvals a JOIN steps s ON s.id = a.step_id WHERE kind <> 'approval' AND NOT ` + gated,
			})
			sawAll(v, map[string]string{
				"runs that succeeded":                        `SELECT count(*) FROM runs WHERE status = 'success'`,
				"requests that were approved":                `SELECT count(*) FROM approvals WHERE status = 'approved'`,
				"requests that were denied":                  `SELECT count(*) FROM approvals WHERE status = 'denied'`,
				"requests that nobody answered":              `SELECT count(*) FROM approvals WHERE status = 'timed_out'`,
				"requests closed by a cancel":                `SELECT count(*) FROM approvals a JOIN runs r ON r.id = a.run_id WHERE a.status = 'canceled' AND r.status = 'canceled'`,
				"requests closed by a step beside them":      `SELECT count(*) FROM events e JOIN approvals a ON a.step_id = e.step_id WHERE e.type = 'step.canceled' AND e.data->>'reason' = 'scope_failed'`,
				"requests closed with their container":       `SELECT count(*) FROM events e JOIN approvals a ON a.step_id = e.step_id WHERE e.type = 'step.canceled' AND e.data->>'reason' = 'scope_closed'`,
				"approved steps that were stopped or failed": `SELECT count(*) FROM approvals a JOIN steps s ON s.id = a.step_id WHERE a.status = 'approved' AND s.status <> 'success'`,
			})
		})
	}
}

const resultsInClosedScopes = `SELECT count(*) FROM events c JOIN events e ON e.scope_id = c.scope_id AND e.id > c.id WHERE c.type = 'scope.canceled' AND e.type IN ('step.succeeded', 'step.failed')`

// nothingAfterTheEnd checks that what comes after a container waits for everything inside it.
// The step z comes after the containers, and inside is how the paths in them begin.
func nothingAfterTheEnd(v *env, inside string) {
	none(v, map[string]string{
		"steps that began while others inside a container before them still ran": `SELECT count(*) FROM events q JOIN events e ON e.run_id = q.run_id AND e.id > q.id
			WHERE q.type IN ('step.queued', 'step.skipped') AND q.data->>'path' = 'z' AND q.data->>'reason' IS NULL
			  AND e.type LIKE 'step.%' AND e.data->>'path' ~ '` + inside + `'`,
		"runs that went on to on_failure while others still ran": `SELECT count(*) FROM events o JOIN events e ON e.run_id = o.run_id AND e.id > o.id
			WHERE o.type = 'scope.opened' AND o.data->>'path' = '@on_failure' AND e.type LIKE 'step.%' AND NOT starts_with(e.data->>'path', '@on_failure/')`,
		"steps that started in a scope after its end": `SELECT count(*) FROM events c JOIN events e ON e.scope_id = c.scope_id AND e.id > c.id
			WHERE c.type IN ('scope.succeeded', 'scope.failed', 'scope.canceled') AND e.type IN ('step.queued', 'step.waiting')`,
	})
}

// none checks that each of these counts nothing.
func none(v *env, counts map[string]string) {
	v.t.Helper()
	for what, sql := range counts {
		if n := v.one(`SELECT (` + sql + `)::text`); n != "0" {
			v.t.Errorf("%s: %s", what, n)
		}
	}
}

// sawAll checks that each of these counts something. Otherwise the storm did not try what it
// is for.
func sawAll(v *env, counts map[string]string) {
	v.t.Helper()
	for what, sql := range counts {
		n := v.one(`SELECT (` + sql + `)::text`)
		if n == "0" {
			v.t.Errorf("no %s", what)
		}
		v.t.Logf("%s: %s", what, n)
	}
}

type weather struct {
	runs         int
	canceled     int // of 100 runs
	broken, busy int // of 20 attempts: those that fail, and those that may be tried again
	clocks       int
	reapers      int           // one if it is not set
	calm         bool          // no reaper at all
	people       int           // who answer requests for approval
	slots        int           // that the schedule of each of these workflows has missed. All are caught up
	limited      int           // workflows with a limit that changes between 1 and 2. If it is 0, there is one without
	pause        time.Duration // before each statement, at most. One in 50 is 20 times as long
}

// slowly makes a connection wait before each statement.
type slowly struct{ most time.Duration }

func (s slowly) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if s.most > 0 {
		pause := rand.N(s.most)
		if rand.IntN(50) == 0 {
			pause *= 20
		}
		time.Sleep(pause)
	}
	return ctx
}

func (slowly) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// storm runs a workflow many times and checks what is left. It returns how many deadlocks there were.
func storm(v *env, w weather, body string) int {
	t := v.t
	const workers = 8
	names := []string{"storm"}
	// Every minute of an hour that is over, so that no new slot comes during the storm.
	missed := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	limits := func(name string, limit int, onLimit string) string {
		body := body
		if w.slots > 0 {
			body = fmt.Sprintf(`"triggers": [{"id": "often", "type": "schedule", "cron": "* %d * * *", "catch_up": "unlimited"}], `, missed.Hour()) + body
		}
		return fmt.Sprintf(`{"schema_version": "v1alpha1", "id": %q, "concurrency": {"limit": %d, "on_limit": %q}, %s}`, name, limit, onLimit, body)
	}
	if w.limited == 0 {
		v.save("storm", body)
	} else {
		names = nil
		for i := range w.limited {
			names = append(names, fmt.Sprintf("storm%d", i))
			_, err := save.Definition(t.Context(), v.conn, []byte(limits(names[i], 1, "queue")), v.e.nodes, "tester")
			v.ok(err)
		}
		_, err := v.conn.Exec(t.Context(), `UPDATE trigger_state SET next_fire_at = $1`, missed.Add(time.Duration(60-w.slots)*time.Minute))
		v.ok(err)
	}
	// Everyone in the storm has such a connection. Deadlocks are normal, because the reaper takes
	// steps before their runs. But none may go through the lock of a workflow.
	var deadlocks, ofWorkflows atomic.Int32
	connect := func() *pgx.Conn {
		config, err := pgx.ParseConfig(v.cfg.URL(migrate.EngineUser, v.cfg.EnginePassword, v.cfg.Database))
		v.ok(err)
		config.Tracer = slowly{w.pause}
		config.OnPgError = func(_ *pgconn.PgConn, err *pgconn.PgError) bool {
			if err.Code == "40P01" {
				deadlocks.Add(1)
				if strings.Contains(err.Detail, "advisory") {
					ofWorkflows.Add(1)
					t.Logf("a deadlock with the lock of a workflow: %s", err.Detail)
				}
			}
			return true
		}
		conn, err := pgx.ConnectConfig(t.Context(), config)
		v.ok(err)
		t.Cleanup(func() { conn.Close(context.Background()) })
		return conn
	}

	// Only a storm that hangs takes this long. On a busy machine one can take a minute.
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Minute)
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
	for i := range workers {
		conn, e := connect(), New(v.e.nodes)
		name := string(rune('A' + i))
		random := rand.New(rand.NewPCG(uint64(i), 1))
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
				case n < w.broken:
					err = e.fail(ctx, conn, a, &sdk.Error{Code: "broken", Message: "no"}, after(0))
				case n < w.broken+w.busy:
					err = e.fail(ctx, conn, a, &sdk.Error{Code: "busy", Message: "no", Retryable: true}, after(0))
				case n == w.broken+w.busy:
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
	reapers := max(w.reapers, 1)
	if w.calm {
		reapers = 0
	}
	for range reapers {
		conn, e := connect(), New(v.e.nodes)
		others.Go(func() {
			for ctx.Err() == nil && active.Load() != 0 {
				_, err := e.Reap(ctx, conn, 2500*time.Microsecond, DefaultRestarts)
				check("reap", err)
				time.Sleep(3 * time.Millisecond)
			}
		})
	}
	for range w.clocks {
		conn, e := connect(), New(v.e.nodes)
		others.Go(func() {
			for ctx.Err() == nil && active.Load() != 0 {
				due, err := ListDue(ctx, conn, 100)
				check("look at the clock", err)
				for _, d := range due {
					_, err := e.Wake(ctx, conn, d)
					check("wake "+d.Path, err)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	// Three of four say yes.
	for i := range w.people {
		conn, e, random := connect(), New(v.e.nodes), rand.New(rand.NewPCG(uint64(i), 4))
		others.Go(func() {
			for ctx.Err() == nil && active.Load() != 0 {
				list, err := ListApprovals(ctx, conn, 20)
				check("look at the requests", err)
				if len(list) > 0 {
					err := e.Decide(ctx, conn, list[random.IntN(len(list))].ID, Answer{Approve: random.IntN(4) > 0, Comment: "why not", Via: "test"})
					if _, late := errors.AsType[*Refused](err); !late {
						check("answer", err)
					}
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	// Two clocks for the queues and the schedules, and someone who changes the limits.
	if w.limited > 0 {
		for range 2 {
			conn, e := connect(), New(v.e.nodes)
			others.Go(func() {
				for ctx.Err() == nil && active.Load() != 0 {
					due, err := ListSchedules(ctx, conn, 100)
					check("look at the schedules", err)
					for _, d := range due {
						_, err := e.Fire(ctx, conn, d, definition.CatchUp{})
						check("fire", err)
					}
					time.Sleep(20 * time.Millisecond)
				}
			})
		}
		for range 2 {
			conn, e := connect(), New(v.e.nodes)
			others.Go(func() {
				for ctx.Err() == nil && active.Load() != 0 {
					list, err := ListRoom(ctx, conn, 100)
					check("look at the queues", err)
					for _, workflow := range list {
						_, err := e.StartNext(ctx, conn, workflow)
						check("start the next run", err)
					}
					time.Sleep(20 * time.Millisecond)
				}
			})
		}
		conn, random := connect(), rand.New(rand.NewPCG(1, 3))
		others.Go(func() {
			for ctx.Err() == nil && active.Load() != 0 {
				i := random.IntN(w.limited)
				onLimit := "queue"
				if i == w.limited-1 {
					onLimit = []string{"queue", "skip", "fail"}[random.IntN(3)]
				}
				_, err := save.Definition(ctx, conn, []byte(limits(names[i], 1+random.IntN(2), onLimit)), v.e.nodes, "tester")
				check("save", err)
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
	// After every commit, a run that is not over has a step that a worker, the reaper or the
	// clock picks up, or an open request. And a request and its step agree.
	watcher := testdb.Engine(t, v.cfg)
	looks := 0
	others.Go(func() {
		for ; ctx.Err() == nil && active.Load() != 0; looks++ {
			var stuck int
			check("watch", watcher.QueryRow(ctx, `SELECT count(*) FROM runs r WHERE status = 'running'
				AND NOT EXISTS (SELECT 1 FROM steps s WHERE s.run_id = r.id AND (s.status IN ('queued', 'running') OR s.waiting_for = 'timer'))
				AND NOT EXISTS (SELECT 1 FROM approvals a WHERE a.run_id = r.id AND a.status = 'pending')`).Scan(&stuck))
			if stuck > 0 {
				t.Errorf("%d runs have nothing that would move them along", stuck)
				return
			}
			if w.people > 0 {
				var disagree int
				check("watch", watcher.QueryRow(ctx, `SELECT count(*) FROM steps s LEFT JOIN approvals a ON a.step_id = s.id WHERE (s.waiting_for = 'approval') IS DISTINCT FROM (a.status = 'pending')
					AND (s.waiting_for = 'approval' OR a.status = 'pending') OR NOT CASE a.status
					WHEN 'approved' THEN s.status NOT IN ('pending', 'waiting') AND COALESCE(s.error->>'code', '') NOT IN ('denied', 'timed_out')
					WHEN 'denied' THEN s.status = 'failed' AND s.error->>'code' = 'denied'
					WHEN 'timed_out' THEN s.status = 'failed' AND s.error->>'code' = 'timed_out'
					WHEN 'canceled' THEN s.status = 'canceled' ELSE true END`).Scan(&disagree))
				if disagree > 0 {
					t.Errorf("%d requests disagree with their steps", disagree)
					return
				}
			}
			if w.limited > 0 {
				var most int
				check("watch", watcher.QueryRow(ctx, `SELECT coalesce(max(n), 0) FROM (SELECT count(*) AS n FROM runs WHERE status = 'running' GROUP BY workflow_id) t`).Scan(&most))
				if most > 2 {
					t.Errorf("%d runs of a workflow at once", most)
					return
				}
			}
		}
	})
	// And those who start the runs and cancel most of them.
	var canceled atomic.Int32
	var starters sync.WaitGroup
	for s := range 4 {
		conn := connect()
		random := rand.New(rand.NewPCG(uint64(s), 2))
		starters.Go(func() {
			for started.Add(1) <= int32(w.runs) && ctx.Err() == nil {
				s, err := v.e.Start(ctx, conn, names[random.IntN(len(names))], []byte(`{}`), "wf_engine")
				check("start", err)
				if random.IntN(100) >= w.canceled {
					continue
				}
				time.Sleep(time.Duration(random.IntN(40)) * time.Millisecond)
				_, err = v.e.Cancel(ctx, conn, s.ID, "wf_engine")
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
	for ctx.Err() == nil && v.one(`SELECT ((SELECT count(*) FROM runs WHERE status IN ('queued', 'running')) + (SELECT count(*) FROM trigger_state WHERE next_fire_at <= now()))::text`) != "0" {
		time.Sleep(5 * time.Millisecond)
	}
	active.Store(0)
	others.Wait()
	if ctx.Err() != nil {
		t.Error("the storm did not end in time")
	}

	none(v, map[string]string{
		"runs that are open":                  `SELECT count(*) FROM runs WHERE finished_at IS NULL OR status NOT IN ('success', 'failed', 'canceled', 'skipped')`,
		"scopes that are open":                `SELECT count(*) FROM scopes WHERE finished_at IS NULL OR status = 'running'`,
		"steps that are open":                 `SELECT count(*) FROM steps WHERE finished_at IS NULL OR status NOT IN ('success', 'failed', 'skipped', 'canceled')`,
		"cancelled runs that ended otherwise": `SELECT count(*) FROM runs WHERE (cancel_requested_at IS NOT NULL) <> (status = 'canceled')`,
		// A claim that comes just before the cancel can have the higher id of the two.
		"steps queued after the cancel": `SELECT count(*) FROM events c JOIN events e ON e.run_id = c.run_id AND e.id > c.id
			WHERE c.type = 'run.cancel_requested' AND e.type IN ('step.queued', 'scope.opened')`,
		"runs without exactly one end": `SELECT count(*) FROM runs r WHERE 1 <> (SELECT count(*) FROM events e WHERE e.run_id = r.id AND e.type IN ('run.succeeded', 'run.failed', 'run.canceled', 'run.skipped'))`,
		"runs whose end is not the last event": `SELECT count(*) FROM runs r WHERE (SELECT type FROM events e WHERE e.run_id = r.id ORDER BY id DESC LIMIT 1)
			<> CASE status WHEN 'success' THEN 'run.succeeded' ELSE 'run.' || status END`,
		"steps whose events disagree with their state": `SELECT count(*) FROM steps s
			WHERE 1 <> (SELECT count(*) FROM events e WHERE e.run_id = s.run_id AND e.step_id = s.id AND e.type IN ('step.succeeded', 'step.failed', 'step.skipped', 'step.canceled'))
			   OR (SELECT type FROM events e WHERE e.run_id = s.run_id AND e.step_id = s.id AND e.type LIKE 'step.%' ORDER BY id DESC LIMIT 1) <> CASE status WHEN 'success' THEN 'step.succeeded' ELSE 'step.' || status END
			   OR attempt <> (SELECT count(*) FROM events e WHERE e.run_id = s.run_id AND e.step_id = s.id AND e.type = 'step.claimed')`,
		"scopes whose events disagree with their state": `SELECT count(*) FROM scopes s
			WHERE (SELECT string_agg(type, ',' ORDER BY id) FROM events e WHERE e.run_id = s.run_id AND e.scope_id = s.id AND e.type LIKE 'scope.%')
			   <> 'scope.opened,' || CASE status WHEN 'success' THEN 'scope.succeeded' ELSE 'scope.' || status END`,
		"losses without exactly one ping": `SELECT count(*) FROM events e WHERE type = 'worker.lost' AND 1 <> (SELECT count(*) FROM notifications n
			WHERE n.kind = 'worker_lost' AND n.run_id = e.run_id AND n.payload->>'step' = e.data->>'path' AND n.payload->'attempt' = e.data->'attempt')`,
		"runs without the ping they should have": `SELECT count(*) FROM runs r WHERE (status = 'failed')::int <> (SELECT count(*) FROM notifications n WHERE n.kind = 'run_failed' AND n.run_id = r.id)`,
		"requests that are open":                 `SELECT count(*) FROM approvals WHERE status = 'pending'`,
		"requests whose events disagree with them": `SELECT count(*) FROM approvals a WHERE (SELECT string_agg(type, ',' ORDER BY id) FROM events e WHERE e.run_id = a.run_id AND e.step_id = a.step_id AND e.type LIKE 'approval.%')
			<> 'approval.requested,approval.' || CASE WHEN status IN ('approved', 'denied') THEN 'decided' ELSE status END`,
		"answers whose event says something else": `SELECT count(*) FROM events e JOIN approvals a ON a.id::text = e.data->>'approval_id' WHERE e.type = 'approval.decided' AND (e.data->>'decision' <> a.status OR e.actor_id <> a.decided_by::text)`,
		"requests without exactly one ping":       `SELECT count(*) FROM approvals a WHERE 1 <> (SELECT count(*) FROM notifications n WHERE n.kind = 'approval_requested' AND n.approval_id = a.id)`,
		"unsafe steps that ran twice":             `SELECT count(*) FROM steps WHERE node = 't.unsafe' AND attempt > 1`,
	})
	if n := ofWorkflows.Load(); n > 0 {
		t.Errorf("%d deadlocks with the lock of a workflow", n)
	}
	// Otherwise the storm was none.
	if total := v.one(`SELECT count(*)::text FROM runs WHERE trigger_id IS NULL`); total != strconv.Itoa(w.runs) {
		t.Errorf("%s runs", total)
	}
	if got, want := v.one(`SELECT count(*) || ' ' || count(DISTINCT (workflow_id, scheduled_for)) FROM runs WHERE trigger_id = 'often'`), fmt.Sprint(w.limited*w.slots, w.limited*w.slots); got != want {
		t.Errorf("runs of schedules, and their slots: %s, want %s", got, want)
	}
	lost := v.one(`SELECT count(*)::text FROM events WHERE type = 'worker.lost'`)
	if int(canceled.Load()) < w.runs*w.canceled/400 || lost == "0" != w.calm || looks < 10 {
		t.Errorf("only %d runs were cancelled, %s steps lost, and %d looks taken", canceled.Load(), lost, looks)
	}
	t.Logf("%d of %d runs cancelled, %s steps lost, %d looks, %d deadlocks", canceled.Load(), w.runs, lost, looks, deadlocks.Load())
	return int(deadlocks.Load())
}
