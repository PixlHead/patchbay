package upkeep

import (
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
)

// schedule saves a workflow with a schedule for every minute.
func (e *env) schedule(id, more string) {
	e.Helper()
	_, err := save.Definition(e.Context(), e.conn, []byte(`{"schema_version": "v1alpha1", "id": "`+id+`", "triggers": [{"id": "s", "type": "schedule", "cron": "* * * * *"`+more+`}],
		"steps": [{"id": "a", "type": "node", "node": "t.safe"}]}`), e.Nodes, "tester")
	e.ok(err)
}

const runsOf = `SELECT count(*)::text FROM runs WHERE workflow_id = $1`

// Two clocks wait for the same slot. It starts one run, and not before its time.
func TestTwoClocksOneSlot(t *testing.T) {
	e := newEnv(t)
	e.schedule("flow", "")
	first, second := e.upkeep(nil, nil), e.upkeep(nil, nil)
	for i := range 3 {
		e.exec(`UPDATE trigger_state SET next_fire_at = date_trunc('second', now()) + interval '1 second'`)
		e.until("true", `SELECT (last_fire_at IS NOT NULL AND next_fire_at > now() AND (SELECT count(*) FROM runs) >= $1)::text FROM trigger_state`, i+1)
	}
	time.Sleep(50 * time.Millisecond) // several looks
	// A minute can begin while this runs, and its slot has a run too.
	if got := e.one(`SELECT count(*) - count(DISTINCT scheduled_for) || ' ' || bool_and(started_at >= scheduled_for AND started_at < scheduled_for + interval '10 seconds') || ' ' || (count(*) BETWEEN 3 AND 4) FROM runs`); got != "0 true true" {
		t.Errorf("runs of the same slot, whether each started on time, and whether there are 3, or 4: %s", got)
	}
	if got := first.says() + second.says(); got != "" {
		t.Errorf("said %q", got)
	}
}

// The setting counts for a schedule that does not say it itself. And all is caught up at once,
// not a slot for each look.
func TestCatchUpSetting(t *testing.T) {
	e := newEnv(t)
	e.CatchUp = definition.CatchUp{Max: 3}
	e.schedule("usual", "")
	e.schedule("own", `, "catch_up": 7`)
	e.exec(`UPDATE trigger_state SET next_fire_at = date_trunc('minute', now()) - interval '20 minutes'`)
	e.upkeep(nil, func(t *timing) { t.tick = time.Hour })
	e.until("true", `SELECT bool_and(next_fire_at > now())::text FROM trigger_state`)
	for id, want := range map[string][2]string{"usual": {"3", "4"}, "own": {"7", "8"}} {
		if got := e.one(runsOf, id); got != want[0] && got != want[1] { // a minute can begin while this runs
			t.Errorf("%s: %s runs, want %s", id, got, want[0])
		}
	}
}

// A schedule with a fault does not hold up the others, nor the queues. It is said once, and goes on
// when the fault is gone.
func TestOneScheduleWithAFault(t *testing.T) {
	e := newEnv(t)
	e.CatchUp = definition.DefaultCatchUp
	e.schedule("bad", "")
	e.schedule("good", "")
	waiting := e.queue("queue", 2)[1]
	owner := testdb.Owner(t, e.cfg)
	_, err := owner.Exec(t.Context(), `CREATE FUNCTION break() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no such luck'; END $$;
		CREATE TRIGGER break BEFORE INSERT ON runs FOR EACH ROW WHEN (NEW.workflow_id = 'bad') EXECUTE FUNCTION break()`)
	e.ok(err)
	e.endAll()
	e.exec(`UPDATE trigger_state SET next_fire_at = date_trunc('minute', now()) - CASE workflow_id WHEN 'bad' THEN interval '5 minutes' ELSE interval '0' END`)
	s := e.upkeep(nil, nil)
	e.until("true", `SELECT (count(*) > 0)::text FROM runs WHERE workflow_id = $1`, "good") // though the other one comes first
	e.until("running", statusOfRun, waiting)
	trouble := "could not start the runs of schedules: trigger s of workflow bad: ERROR: no such luck (SQLSTATE P0001)"
	e.hear(s, trouble)
	time.Sleep(100 * time.Millisecond) // several looks
	if got := s.says(); got != trouble {
		t.Errorf("said %q, want %q", got, trouble)
	}
	_, err = owner.Exec(t.Context(), `DROP FUNCTION break() CASCADE`)
	e.ok(err)
	e.until("true", `SELECT (count(*) >= 6)::text FROM runs WHERE workflow_id = $1`, "bad")
	e.hear(s, "could not start the runs of schedules: this is over")
}
