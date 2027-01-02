package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// limited saves a workflow with this limit. Its steps are one node, unless body has others.
func (v *env) limited(id string, limit int, onLimit string, body ...string) {
	v.t.Helper()
	if body == nil {
		body = []string{steps(node("a", ""))}
	}
	v.save(id, fmt.Sprintf(`"concurrency": {"limit": %d, "on_limit": %q}, %s`, limit, onLimit, body[0]))
}

// startAs starts a run and checks what the limit leaves it.
func (v *env) startAs(workflow, status string) string {
	v.t.Helper()
	s, err := v.e.Start(v.t.Context(), v.conn, workflow, []byte(`{}`), "wf_engine")
	v.ok(err)
	if s.Status != status {
		v.t.Fatalf("the run is %s, want %s", s.Status, status)
	}
	v.wantStatus(s.ID, status)
	return s.ID
}

func (v *env) wantStatus(run, want string) {
	v.t.Helper()
	if got := v.one(`SELECT status FROM runs WHERE id = $1`, run); got != want {
		v.t.Errorf("the run is %s, want %s", got, want)
	}
}

// fill does once what the upkeep does for the queues, and returns how many runs it started.
func (v *env) fill() (started int) {
	v.t.Helper()
	list, err := ListRoom(v.t.Context(), v.conn, 100)
	v.ok(err)
	for _, workflow := range list {
		more, err := v.e.StartNext(v.t.Context(), v.conn, workflow)
		v.ok(err)
		if more {
			started++
		}
	}
	return started
}

// A run that waited follows the policy of its start. One that has started keeps its own.
func TestPolicyOfARunThatWaited(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 1, "queue")
	first := v.startAs("flow", "running")
	second := v.startAs("flow", "queued")
	third := v.startAs("flow", "queued")
	_, err := v.conn.Exec(t.Context(), `INSERT INTO policy_versions (version, document) VALUES (2, '{"approval_timeout": "1h"}')`)
	v.ok(err)
	v.complete(v.claim("a"), `{}`) // this starts the second one
	v.wantStatus(second, "running")
	for run, want := range map[string]string{first: "1", second: "2", third: "1"} {
		if got := v.one(`SELECT p.version::text FROM runs r JOIN policy_versions p ON p.id = r.policy_version_id WHERE r.id = $1`, run); got != want {
			t.Errorf("the run %s follows version %s, want %s", run, got, want)
		}
	}
}

// The sequences in the section "Events" of docs/design/m5-triggers.md.

func TestEventsOfARunThatWaits(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 1, "queue")
	first := v.startAs("flow", "running")
	second := v.startAs("flow", "queued")
	third := v.startAs("flow", "queued")
	v.wantEvents(second, "run.created")
	v.wantSteps(second, "null")
	if n := v.fill(); n != 0 {
		t.Errorf("%d runs started over the limit", n)
	}

	if running, err := v.e.Cancel(t.Context(), v.conn, third, "wf_engine"); running != 0 || err != nil {
		t.Errorf("cancel: %d running, %v", running, err)
	}
	v.wantEvents(third, "run.created", "run.cancel_requested", "run.canceled")
	if got := v.one(`SELECT status || ' ' || (started_at IS NULL) || ' ' || (finished_at IS NOT NULL) FROM runs WHERE id = $1`, third); got != "canceled true true" {
		t.Errorf("the cancelled run: %s", got)
	}
	if _, err := v.e.Cancel(t.Context(), v.conn, third, "wf_engine"); err == nil || err.Error() != "run "+third+" is over already: canceled" {
		t.Errorf("a second cancel: %v", err)
	}
	v.wantStatus(second, "queued") // the end of one that waits makes no room

	v.complete(v.claim("a"), `{}`)
	v.wantRun(first, "success", "null", "null")
	v.complete(v.claim("a"), `{}`)
	v.wantEvents(second, "run.created", "run.started", "scope.opened", "step.queued a", "step.claimed a", "step.succeeded a", "scope.succeeded", "run.succeeded")
	v.wantRun(second, "success", "null", "null")
	if got := v.one(`SELECT (started_at > created_at)::text FROM runs WHERE id = $1`, second); got != "true" {
		t.Error("the run that waited has the wrong start")
	}
	v.idle()
	v.wantPings()

	h := v.history(second)
	if h[0].data["status"] != "queued" || h[1].ActorType != "engine" || len(h[1].data) != 0 {
		t.Errorf("run.created says %v, run.started is by %s and says %v", h[0].data, h[1].ActorType, h[1].data)
	}
}

func TestEventsOfARunThatIsSkippedOrFailed(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 2, "skip")
	v.startAs("flow", "running")
	v.startAs("flow", "running")
	run := v.startAs("flow", "skipped")
	v.wantEvents(run, "run.created", "run.skipped")
	v.wantRun(run, "skipped", "null", "null")
	h := v.history(run)
	wantJSON(t, "run.created", string(h[0].Data), `{"workflow_id": "flow", "version": 1, "status": "skipped"}`)
	wantJSON(t, "run.skipped", string(h[1].Data), `{"limit": 2}`)
	v.wantPings()

	v.limited("flow", 1, "fail", steps(node("a", ""))+onFailure(node("tell", "")))
	run = v.startAs("flow", "failed")
	v.wantEvents(run, "run.created", "run.failed")
	const message = "the limit on runs at once, 1, is reached"
	v.wantRun(run, "failed", "null", `{"code": "concurrency_limit", "message": "`+message+`", "step": null}`)
	wantJSON(t, "run.failed", string(v.history(run)[1].Data), `{"code": "concurrency_limit", "failed_step": null}`)
	v.wantPings(fmt.Sprintf(`run_failed {"workflow": "flow", "run": %q, "code": "concurrency_limit", "message": %q}`, run, message))
	if got := v.one(`SELECT count(*)::text FROM runs WHERE started_at IS NULL AND finished_at IS NOT NULL`); got != "2" {
		t.Errorf("%s runs are over and never started, want 2", got)
	}
	if got := v.one(`SELECT count(*)::text FROM scopes`); got != "2" {
		t.Errorf("%s scopes: on_failure may not run, because no step has", got)
	}
}

// Whoever ends a run starts the next one, whatever the end was.
func TestWhoStartsTheNextRun(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		end  func(v *env, run string)
	}{
		"a result":  {steps(node("a", "")), func(v *env, _ string) { v.complete(v.claim("a"), `{}`) }},
		"a failure": {steps(node("a", "")), func(v *env, _ string) { v.fail(v.claim("a"), "busy") }},
		"a cancel, with nothing running": {steps(node("a", "")), func(v *env, run string) {
			_, err := v.e.Cancel(v.t.Context(), v.conn, run, "wf_engine")
			v.ok(err)
		}},
		"the last step of a cancelled run": {steps(node("a", "")), func(v *env, run string) {
			a := v.claim("a")
			_, err := v.e.Cancel(v.t.Context(), v.conn, run, "wf_engine")
			v.ok(err)
			if n := v.one(`SELECT count(*)::text FROM runs WHERE status = 'queued'`); n != "1" {
				v.t.Error("the next run started before this one was over")
			}
			v.ok(v.e.Canceled(v.t.Context(), v.conn, a))
		}},
		"a lost worker": {steps(node("a", `"node": "t.unsafe"`)), func(v *env, _ string) { v.reap(v.claim("a")) }},
		"a worker that did not report a time limit": {steps(node("a", `"timeout": "1s"`)), func(v *env, _ string) {
			a := v.claim("a")
			_, err := v.conn.Exec(v.t.Context(), `UPDATE steps SET timeout_at = now() - interval '1 hour' WHERE id = $1`, a.Step)
			v.ok(err)
			_, err = v.e.Expire(v.t.Context(), v.conn, time.Minute)
			v.ok(err)
		}},
		"the clock, after a wait":       {steps(wait("a", `"for": "1h"`)), func(v *env, run string) { v.wake(run, "a") }},
		"the clock, after a time limit": {steps(choice("a", `"timeout": "1h"`, when("yes", "true", wait("w", `"for": "2h"`)))), func(v *env, run string) { v.late(run, "a") }},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t)
			v.limited("flow", 1, "queue", tc.body)
			first, second := v.startAs("flow", "running"), v.startAs("flow", "queued")
			tc.end(v, first)
			if got := v.one(`SELECT (finished_at IS NOT NULL)::text FROM runs WHERE id = $1`, first); got != "true" {
				t.Error("the first run is not over")
			}
			v.wantStatus(second, "running")
		})
	}
}

// A run that has nothing to do is over when it has started, so the one after it starts too.
func TestManyRunsStartAfterOne(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 1, "queue", steps(node("a", `"if": "${input.go == true}"`)))
	s, err := v.e.Start(t.Context(), v.conn, "flow", []byte(`{"go": true}`), "wf_engine")
	v.ok(err)
	for range 5 {
		v.startAs("flow", "queued")
	}
	v.complete(v.claim("a"), `{}`)
	v.wantStatus(s.ID, "success")
	if got := v.one(`SELECT string_agg(DISTINCT status, ',') || ' ' || count(*) FROM runs`); got != "success 6" {
		t.Errorf("runs: %s", got)
	}
}

// One reaper can end the runs of several workflows at once.
func TestAReaperThatEndsSeveralRuns(t *testing.T) {
	v := newEnv(t)
	var waiting []string
	for _, workflow := range []string{"one", "two"} {
		v.limited(workflow, 1, "queue", steps(node("a", `"node": "t.unsafe"`)))
		v.startAs(workflow, "running")
		waiting = append(waiting, v.startAs(workflow, "queued"))
	}
	v.claim("a")
	v.claim("a")
	_, err := v.conn.Exec(t.Context(), `UPDATE steps SET last_ping = now() - interval '1 hour'`)
	v.ok(err)
	lost, err := v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts)
	v.ok(err)
	if len(lost) != 2 {
		t.Fatalf("%d steps lost", len(lost))
	}
	for _, run := range waiting {
		v.wantStatus(run, "running")
	}
}

// By priority, then by age, and each with the version it was made with.
func TestOrderOfTheQueue(t *testing.T) {
	v := newEnv(t)
	flow := func(priority int, step string) { // each is a version of its own
		v.limited("flow", 1, "queue", fmt.Sprintf(`"priority": %d, `, priority)+steps(node(step, "")))
	}
	flow(50, "first")
	v.startAs("flow", "running")
	flow(50, "b1")
	v.startAs("flow", "queued")
	flow(50, "b2")
	v.startAs("flow", "queued")
	flow(90, "urgent")
	v.startAs("flow", "queued")
	for _, step := range []string{"first", "urgent", "b1", "b2"} {
		v.complete(v.claim(step), `{}`)
	}
	v.idle()
}

// The limit is that of the current version, for the runs of all versions.
func TestALimitThatChanges(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 1, "queue")
	v.startAs("flow", "running")
	for range 4 {
		v.startAs("flow", "queued")
	}
	status := func() string {
		return v.one(`SELECT string_agg(status, ' ' ORDER BY created_at) FROM runs`)
	}

	// Raised: nobody has ended a run, so only the clock can see it. A new one does not overtake.
	v.limited("flow", 3, "queue")
	v.startAs("flow", "queued")
	if n := v.fill(); n != 1 || status() != "running running queued queued queued queued" {
		t.Errorf("%d started at once: %s", n, status())
	}
	if n := v.fill() + v.fill(); n != 1 || status() != "running running running queued queued queued" {
		t.Errorf("%d started: %s", n, status())
	}
	// Lowered: those that run go on, and the next one waits until there is a place again.
	v.limited("flow", 2, "queue")
	v.complete(v.claim("a"), `{}`)
	if status() != "success running running queued queued queued" {
		t.Error(status())
	}
	v.complete(v.claim("a"), `{}`)
	if status() != "success success running running queued queued" {
		t.Error(status())
	}
	// Switched off: they wait until it is on again.
	enable := func(on bool) {
		_, err := v.conn.Exec(t.Context(), `UPDATE workflows SET enabled = $1`, on)
		v.ok(err)
	}
	enable(false)
	v.complete(v.claim("a"), `{}`)
	if n := v.fill(); n != 0 || status() != "success success success running queued queued" {
		t.Errorf("%d started: %s", n, status())
	}
	enable(true)
	// Taken away: all of them.
	v.save("flow", steps(node("a", "")))
	v.startAs("flow", "running")
	for v.fill() > 0 {
	}
	if status() != "success success success running running running running" {
		t.Error(status())
	}
}

// An error while the next run starts does not touch the result that made room for it.
func TestTheNextRunCannotStart(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 1, "queue")
	first, second := v.startAs("flow", "running"), v.startAs("flow", "queued")
	owner := testdb.Owner(t, v.cfg)
	_, err := owner.Exec(t.Context(), `CREATE FUNCTION break() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no such luck'; END $$;
		CREATE TRIGGER break BEFORE INSERT ON scopes FOR EACH ROW EXECUTE FUNCTION break()`)
	v.ok(err)
	v.complete(v.claim("a"), `{}`)
	v.wantRun(first, "success", "null", "null")
	v.wantStatus(second, "queued")
	v.wantEvents(second, "run.created")
	if started, err := v.e.StartNext(t.Context(), v.conn, "flow"); started || err == nil || !strings.Contains(err.Error(), "no such luck") {
		t.Errorf("the clock: %v, %v", started, err)
	}
	_, err = owner.Exec(t.Context(), `DROP FUNCTION break() CASCADE`)
	v.ok(err)
	if n := v.fill(); n != 1 {
		t.Errorf("%d started", n)
	}
	v.wantStatus(second, "running")
}

// The build that starts a run from the queue can be another one than the build that put it there.
func TestAQueuedRunInAnotherBuild(t *testing.T) {
	for name, tc := range map[string]struct{ definition, message string }{
		"that cannot read it": {`{"steps": 5}`, "version 1 of workflow flow cannot be read by this build of the engine: "},
		"that cannot ask for approval": {`{` + steps(node("a", `"require_approval": true`)) + `, "priority": 50}`,
			"a: require_approval: this version of the engine cannot ask for approval"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t)
			v.limited("flow", 1, "queue", steps(node("b", "")))
			v.startAs("flow", "running")
			v.limited("flow", 1, "queue")
			bad := v.startAs("flow", "queued")
			var id int64
			fmt.Sscan(v.one(`SELECT version_id::text FROM runs WHERE id = $1`, bad), &id)
			v.limited("flow", 1, "queue", steps(node("b", "")))
			good := v.startAs("flow", "queued")
			v.e.versions[id] = readVersion("flow", 1, []byte(tc.definition))
			v.complete(v.claim("b"), `{}`)
			v.wantEvents(bad, "run.created", "run.started", "run.failed")
			if got := v.one(`SELECT error->>'code' || ' ' || (error->>'message') FROM runs WHERE id = $1`, bad); !strings.HasPrefix(got, "cannot_start "+tc.message) {
				t.Error(got)
			}
			if n := len(v.pings()); n != 1 {
				t.Errorf("%d pings", n)
			}
			v.wantStatus(good, "running")
		})
	}
}

// Without the current version nobody knows the limit, so nothing starts.
func TestALimitThatCannotBeRead(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 1, "queue")
	first, second := v.startAs("flow", "running"), v.startAs("flow", "queued")
	_, err := v.conn.Exec(t.Context(), `WITH v AS (INSERT INTO workflow_versions (workflow_id, version, definition, sha256, node_versions) VALUES ('flow', 2, '{"steps": 5}', 'x', '{}') RETURNING id)
		UPDATE workflows SET current_version_id = v.id FROM v`)
	v.ok(err)
	v.complete(v.claim("a"), `{}`)
	v.wantStatus(first, "success")
	v.wantStatus(second, "queued")
	if _, err := v.e.StartNext(t.Context(), v.conn, "flow"); err == nil || !strings.HasPrefix(err.Error(), "version 2 of workflow flow cannot be read by this build of the engine: ") {
		t.Error(err)
	}
}

// A run that is being cancelled is not waited for.
func TestACancelHoldsTheQueuedRun(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 1, "queue")
	v.startAs("flow", "running")
	second, third := v.startAs("flow", "queued"), v.startAs("flow", "queued")
	tx, err := testdb.Engine(t, v.cfg).Begin(t.Context())
	v.ok(err)
	defer tx.Rollback(context.Background())
	var id pgtype.UUID
	v.ok(id.Scan(second))
	_, err = db.New(tx).LockRun(t.Context(), id)
	v.ok(err)
	v.complete(v.claim("a"), `{}`)
	v.wantStatus(second, "queued")
	v.wantStatus(third, "running")
	// It is the only one that waits now, and there is a place for it. Nobody spins.
	v.complete(v.claim("a"), `{}`)
	if n := v.fill(); n != 0 {
		t.Errorf("%d started", n)
	}
	v.ok(tx.Rollback(t.Context())) // the cancel did not go through
	if n := v.fill(); n != 1 {
		t.Errorf("%d started after the cancel was given up", n)
	}
	v.wantStatus(second, "running")
}

// Several people start runs at the same moment, and each run ends at once.
func TestStartsAtOnce(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 2, "queue")
	const people, each = 6, 5
	done := make(chan error, people)
	for range people {
		conn, e := testdb.Engine(t, v.cfg), New(v.e.nodes)
		go func() {
			for range each {
				if _, err := e.Start(t.Context(), conn, "flow", []byte(`{}`), "wf_engine"); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
	}
	for range people {
		v.ok(<-done)
	}
	if got := v.one(`SELECT string_agg(status || n, ' ' ORDER BY status) FROM (SELECT status, count(*) AS n FROM runs GROUP BY status) t`); got != "queued28 running2" {
		t.Errorf("runs: %s", got)
	}
	for range people * each {
		v.complete(v.claim("a"), `{}`)
	}
	if got := v.one(`SELECT string_agg(DISTINCT status, ' ') FROM runs`); got != "success" {
		t.Errorf("runs: %s", got)
	}
}

// waitsForALock waits until a connection waits for one.
func (v *env) waitsForALock(conn *pgx.Conn) {
	v.t.Helper()
	pid := conn.PgConn().PID()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if v.one(`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND NOT granted)::text`, pid) == "true" {
			return
		}
	}
	v.t.Fatal("the connection waits for no lock")
}

// The input is checked before the workflow is locked. So a save can come in between, and then the
// check begins again with the new version.
func TestASaveWhileTheInputIsChecked(t *testing.T) {
	v := newEnv(t)
	const wantsN = `"input": {"type": "object", "required": ["n"]}, `
	v.save("flow", wantsN+steps(node("a", "")))
	newer := v.one(`SELECT current_version_id::text FROM workflows`)
	v.save("flow", steps(node("a", "")))

	holder := testdb.Engine(t, v.cfg)
	tx, err := holder.Begin(t.Context())
	v.ok(err)
	defer tx.Rollback(context.Background())
	v.ok(db.New(tx).LockWorkflow(t.Context(), "flow"))

	// A wrong input is refused while somebody holds the workflow.
	soon, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn := testdb.Engine(t, v.cfg)
	if _, err := v.e.Start(soon, conn, "flow", []byte(`[]`), "wf_engine"); err == nil || err.Error() != "input: schema: must be a JSON object" {
		t.Errorf("a wrong input: %v", err)
	}

	started := make(chan error, 1)
	go func() {
		_, err := v.e.Start(t.Context(), conn, "flow", []byte(`{}`), "wf_engine")
		started <- err
	}()
	v.waitsForALock(conn)
	_, err = tx.Exec(t.Context(), `UPDATE workflows SET current_version_id = $1::text::bigint`, newer)
	v.ok(err)
	v.ok(tx.Commit(t.Context()))
	err = <-started
	if _, wrong := errors.AsType[definition.Problems](err); !wrong || err.Error() != `input: schema: "n" is missing` {
		t.Errorf("%T %v", err, err)
	}
	if n := v.one(`SELECT count(*)::text FROM runs`); n != "0" {
		t.Errorf("%s runs", n)
	}
}

// Nobody who holds a run waits for its workflow: a result is stored while a save goes on. One that
// does not end the run never asks for the workflow at all.
func TestAResultDoesNotWaitForTheWorkflow(t *testing.T) {
	v := newEnv(t)
	v.limited("flow", 1, "queue", steps(node("a", ""), node("b", "")))
	first, second := v.startAs("flow", "running"), v.startAs("flow", "queued")
	a := v.claim("a")
	tx, err := testdb.Engine(t, v.cfg).Begin(t.Context())
	v.ok(err)
	defer tx.Rollback(context.Background())
	v.ok(db.New(tx).LockWorkflow(t.Context(), "flow"))
	soon, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	v.ok(v.e.Complete(soon, testdb.Engine(t, v.cfg), a, []byte(`{}`)))
	if soon.Err() != nil {
		t.Error("a result in the middle of a run waited for the workflow")
	}

	b := v.claim("b")
	conn, done := testdb.Engine(t, v.cfg), make(chan error, 1)
	go func() { done <- v.e.Complete(t.Context(), conn, b, []byte(`{}`)) }()
	v.waitsForALock(conn)
	v.wantStatus(first, "success") // for everyone to see
	v.wantStatus(second, "queued")
	v.ok(tx.Rollback(t.Context()))
	v.ok(<-done)
	v.wantStatus(second, "running")
}
