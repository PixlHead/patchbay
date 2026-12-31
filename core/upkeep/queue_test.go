package upkeep

import (
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
)

// queue saves a workflow with a limit of 1 and starts this many runs of it.
func (e *env) queue(id string, runs int) []string {
	e.Helper()
	e.limit(id, `"concurrency": {"limit": 1}, `)
	var list []string
	for range runs {
		s, err := e.engine.Start(e.Context(), e.conn, id, []byte(`{}`), "wf_engine")
		e.ok(err)
		list = append(list, s.ID)
	}
	return list
}

func (e *env) limit(id, concurrency string) {
	e.Helper()
	_, err := save.Definition(e.Context(), e.conn, []byte(`{"schema_version": "v1alpha1", "id": "`+id+`", `+concurrency+`"steps": [{"id": "a", "type": "node", "node": "t.safe"}]}`), e.Nodes, "tester")
	e.ok(err)
}

// endAll ends the running runs, and starts no others.
func (e *env) endAll() {
	e.Helper()
	e.exec(`WITH ended AS (UPDATE steps SET status = 'success', finished_at = now()), over AS (UPDATE scopes SET status = 'success', finished_at = now())
		UPDATE runs SET status = 'success', finished_at = now() WHERE status = 'running'`)
}

const statusOfAll = `SELECT string_agg(status, ' ' ORDER BY created_at) FROM runs`

// The clock starts what nobody else does.
func TestQueues(t *testing.T) {
	e := newEnv(t)
	e.queue("flow", 4)
	s := e.upkeep(nil, func(t *timing) { t.calm = time.Hour })
	time.Sleep(100 * time.Millisecond) // several looks
	if got := e.one(statusOfAll); got != "running queued queued queued" {
		t.Errorf("within the limit: %s", got)
	}
	// The process that ended a run died before it could start the next one.
	e.endAll()
	e.until("success running queued queued", statusOfAll)
	// A save takes the limit away, so no run has to end.
	e.limit("flow", "")
	e.until("success running running running", statusOfAll)
	if got := s.says(); got != "" {
		t.Errorf("said %q", got)
	}
}

// A workflow with a fault does not hold up the others. It is said once, and goes on when the
// fault is gone.
func TestOneQueueWithAFault(t *testing.T) {
	e := newEnv(t)
	bad, good := e.queue("bad", 2), e.queue("good", 2)
	owner := testdb.Owner(t, e.cfg)
	_, err := owner.Exec(t.Context(), `CREATE FUNCTION break() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no such luck'; END $$;
		CREATE TRIGGER break BEFORE INSERT ON scopes FOR EACH ROW WHEN (NEW.run_id = '`+bad[1]+`') EXECUTE FUNCTION break()`)
	e.ok(err)
	e.endAll()
	s := e.upkeep(nil, nil)
	e.until("running", statusOfRun, good[1]) // though the other one comes first
	trouble := "could not start the runs that wait: workflow bad: ERROR: no such luck (SQLSTATE P0001)"
	e.hear(s, trouble)
	time.Sleep(100 * time.Millisecond) // several looks
	if got := s.says(); got != trouble {
		t.Errorf("said %q, want %q", got, trouble)
	}
	if got := e.one(statusOfRun, bad[1]); got != "queued" {
		t.Errorf("the run is %s", got)
	}
	_, err = owner.Exec(t.Context(), `DROP FUNCTION break() CASCADE`)
	e.ok(err)
	e.until("running", statusOfRun, bad[1])
	e.hear(s, "could not start the runs that wait: this is over")
}

// Many workflows with a place at the same moment: the next look comes at once.
func TestManyQueuesAtOnce(t *testing.T) {
	e := newEnv(t)
	e.queue("flow", 1)
	e.exec(`INSERT INTO workflows (id) SELECT 'w' || n FROM generate_series(1, $1) n`, 2*mostQueues+50)
	e.exec(`INSERT INTO workflow_versions (workflow_id, version, definition, sha256, node_versions)
		SELECT w.id, 1, jsonb_set(v.definition, '{id}', to_jsonb(w.id)), 'x', '{}' FROM workflows w, workflow_versions v WHERE w.id <> 'flow'`)
	e.exec(`UPDATE workflows w SET current_version_id = v.id FROM workflow_versions v WHERE v.workflow_id = w.id`)
	e.exec(`INSERT INTO runs (id, workflow_id, version_id, policy_version_id, status, lane, priority, input)
		SELECT gen_random_uuid(), w.id, w.current_version_id, (SELECT policy_version_id FROM runs), 'queued', 'default', 50, '{}' FROM workflows w WHERE w.id <> 'flow'`)
	e.upkeep(nil, func(t *timing) { t.tick = time.Hour })
	e.until("251", `SELECT count(*)::text FROM runs WHERE status = 'running'`)
	if got := e.one(`SELECT string_agg(DISTINCT type, ' ' ORDER BY type) FROM events WHERE run_id IN (SELECT id FROM runs WHERE workflow_id <> 'flow')`); !strings.HasPrefix(got, "run.started scope.opened") {
		t.Errorf("events: %s", got)
	}
}
