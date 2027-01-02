package upkeep

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
)

// run starts a run of these steps and claims none.
func (e *env) run(id, steps string) string {
	e.Helper()
	_, err := save.Definition(e.Context(), e.conn, []byte(`{"schema_version": "v1alpha1", "id": "`+id+`", "steps": [`+steps+`]}`), e.Nodes, "tester")
	e.ok(err)
	run, err := e.engine.Start(e.Context(), e.conn, id, []byte(`{}`), "wf_engine")
	e.ok(err)
	return run.ID
}

const (
	statusOfRun = `SELECT status FROM runs WHERE id = $1`
	aWait       = `{"id": "w", "type": "wait", "for": "50ms"}`
)

// The clock does not wait for the database to be calm, as the reaper does.
func TestClock(t *testing.T) {
	e := newEnv(t)
	s := e.upkeep(nil, func(t *timing) { t.calm = time.Hour })
	id := e.run("waits", aWait)
	e.until("success", statusOfRun, id)
	if got := e.one(`SELECT (finished_at >= run_at)::text FROM steps WHERE run_id = $1`, id); got != "true" {
		t.Error("the wait ended too early")
	}
	id = e.run("late", `{"id": "s", "type": "switch", "timeout": "50ms", "cases": [{"id": "one", "when": "${true}", "steps": [{"id": "w", "type": "wait", "for": "1h"}]}]}`)
	e.until("failed", statusOfRun, id)
	want := "step " + id + "/s: its time limit was reached, and the step failed"
	e.hear(s, want)
	if got := s.says(); got != want {
		t.Errorf("said %q, want %q", got, want)
	}
}

// A request that nobody answers fails its step, and one that was answered does not.
func TestClockOfRequests(t *testing.T) {
	e := newEnv(t)
	s := e.upkeep(nil, nil)
	id := e.run("asks", `{"id": "yes", "type": "approval", "message": "?", "timeout": "1h"}, {"id": "late", "type": "approval", "message": "?", "timeout": "50ms"}`)
	e.ok(e.engine.Decide(t.Context(), e.conn, e.one(`SELECT id::text FROM approvals`), run.Answer{Approve: true}))
	e.until("failed", statusOfRun, id)
	if got := e.one(`SELECT string_agg(a.status || ' ' || s.status || ' ' || (a.decided_at >= a.expires_at), ', ' ORDER BY s.seq) FROM approvals a JOIN steps s ON s.id = a.step_id`); got != "approved success false, timed_out failed true" {
		t.Errorf("requests and their steps: %s", got)
	}
	want := "step " + id + "/late: nobody answered its request for approval in time, and the step failed"
	e.hear(s, want)
	if got := s.says(); got != want {
		t.Errorf("said %q, want %q", got, want)
	}
}

// More timers than one look takes: the next look comes at once.
func TestManyTimersAtOnce(t *testing.T) {
	e := newEnv(t)
	var waits []string
	for i := range 2*mostDue + 50 {
		waits = append(waits, fmt.Sprintf(`{"id": "w%d", "type": "wait", "needs": [], "until": "2020-01-31T09:00:00Z"}`, i))
	}
	id := e.run("waits", strings.Join(waits, ", "))
	e.upkeep(nil, func(t *timing) { t.tick = time.Hour })
	e.until("success", statusOfRun, id)
}

// A run with a fault does not hold up the others, and it goes on when the fault is gone.
func TestOneRunWithAFault(t *testing.T) {
	e := newEnv(t)
	const past = `{"id": "w", "type": "wait", "until": "2020-01-31T09:00:00Z"}`
	bad := e.run("bad", past) // the first in the list
	good := e.run("good", past)
	owner := testdb.Owner(t, e.cfg)
	_, err := owner.Exec(t.Context(), `CREATE FUNCTION break() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no such luck'; END $$;
		CREATE TRIGGER break BEFORE UPDATE ON steps FOR EACH ROW WHEN (NEW.run_id = '`+bad+`') EXECUTE FUNCTION break()`)
	e.ok(err)
	s := e.upkeep(nil, nil)
	e.until("success", statusOfRun, good)
	trouble := "could not move on what waits for a time: step " + bad + "/w: ERROR: no such luck (SQLSTATE P0001)"
	e.hear(s, trouble)
	time.Sleep(100 * time.Millisecond) // several looks
	if got := s.says(); got != trouble {
		t.Errorf("said %q, want %q", got, trouble)
	}
	_, err = owner.Exec(t.Context(), `DROP FUNCTION break() CASCADE`)
	e.ok(err)
	e.until("success", statusOfRun, bad)
	e.hear(s, "could not move on what waits for a time: this is over")
}
