package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// The nodes of the tests are never run: a test plays the worker and says what came out.
const manifestOfNodes = `{
  "manifest_version": "v1alpha1", "module": "t", "version": "1.2.3", "title": "Test",
  "nodes": [
    {"name": "safe", "title": "Safe", "description": "Takes anything.", "params": {"type": "object"}, "capabilities": [], "idempotency": "safe"},
    {"name": "keyed", "title": "Keyed", "description": "Has a time limit.", "params": {"type": "object"}, "capabilities": [], "idempotency": "keyed", "default_timeout": "90s"},
    {"name": "unsafe", "title": "Unsafe", "description": "Runs once.", "params": {"type": "object"}, "capabilities": [], "idempotency": "unsafe"},
    {"name": "delete", "title": "Delete", "description": "Has one capability.", "params": {"type": "object"}, "capabilities": ["external.delete"], "idempotency": "safe"},
    {"name": "spend", "title": "Spend", "description": "Has two, and a default.", "capabilities": ["net.outbound", "spend"], "idempotency": "safe",
     "params": {"type": "object", "properties": {"limit": {"type": "integer", "default": 5}}}},
    {"name": "typed", "title": "Typed", "description": "Has a default.", "capabilities": [], "idempotency": "safe",
     "params": {"type": "object", "additionalProperties": false, "properties": {"n": {"type": "integer"}, "port": {"type": "integer", "default": 22}}}}
  ]
}`

func nodes(t testing.TB) *catalog.Catalog {
	idle := testnodes.Idle[sdk.None]()
	return testnodes.Catalog(t, sdk.Module{Manifest: []byte(manifestOfNodes), Nodes: map[string]sdk.Node{"safe": idle, "keyed": idle, "unsafe": idle, "delete": idle, "spend": idle, "typed": idle}})
}

// env is a database with an engine and one worker, which the test plays.
type env struct {
	t    *testing.T
	cfg  migrate.Config
	conn *pgx.Conn
	q    *db.Queries
	e    *Engine
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	cfg := testdb.New(t)
	conn := testdb.Engine(t, cfg)
	return &env{t, cfg, conn, db.New(conn), New(nodes(t))}
}

func (v *env) ok(err error) {
	v.t.Helper()
	if err != nil {
		v.t.Fatal(err)
	}
}

func (v *env) save(id, body string) {
	v.t.Helper()
	_, err := save.Definition(v.t.Context(), v.conn, []byte(`{"schema_version": "v1alpha1", "id": "`+id+`", `+body+`}`), v.e.nodes, "tester")
	v.ok(err)
}

func (v *env) start(workflow, input string) string {
	v.t.Helper()
	s, err := v.e.Start(v.t.Context(), v.conn, workflow, []byte(input), "wf_engine")
	v.ok(err)
	return s.ID
}

// run saves a workflow with this body and starts it.
func (v *env) run(body string) string {
	v.t.Helper()
	v.save("flow", body)
	return v.start("flow", `{}`)
}

// claim does what a worker will do, and checks that it is the step the test expects.
func (v *env) claim(path string) Attempt {
	v.t.Helper()
	a, got, err := claim(v.t.Context(), v.conn, "w1")
	v.ok(err)
	if got != path {
		v.t.Fatalf("claimed %q, want %q", got, path)
	}
	return a
}

// claim returns an empty path when there is nothing to do.
func claim(ctx context.Context, conn Database, worker string) (a Attempt, path string, err error) {
	c, err := Claim(ctx, conn, worker, []string{"default", "timed"})
	if err != nil || c == nil {
		return Attempt{}, "", err
	}
	return c.Attempt, c.Path, nil
}

// after makes a step wait this long, whatever its definition says.
func after(d time.Duration) func(*move) time.Duration { return func(*move) time.Duration { return d } }

func (v *env) idle() {
	v.t.Helper()
	if _, path, err := claim(v.t.Context(), v.conn, "w1"); err != nil || path != "" {
		v.t.Errorf("claimed %q, error %v, want nothing to do", path, err)
	}
}

func (v *env) complete(a Attempt, output string) {
	v.t.Helper()
	v.ok(v.e.Complete(v.t.Context(), v.conn, a, []byte(output)))
}

func (v *env) fail(a Attempt, code string) {
	v.t.Helper()
	v.ok(v.e.Fail(v.t.Context(), v.conn, a, &sdk.Error{Code: code, Message: code + " happened"}))
}

func (v *env) retry(a Attempt, code string, delay time.Duration) {
	v.t.Helper()
	v.ok(v.e.fail(v.t.Context(), v.conn, a, &sdk.Error{Code: code, Message: code + " happened", Retryable: true}, after(delay)))
}

// reap plays the reaper, after making the worker of a step silent.
func (v *env) reap(a Attempt) {
	v.t.Helper()
	_, err := v.conn.Exec(v.t.Context(), `UPDATE steps SET last_ping = now() - interval '1 hour' WHERE id = $1`, a.Step)
	v.ok(err)
	steps, err := v.e.Reap(v.t.Context(), v.conn, time.Minute, DefaultRestarts)
	v.ok(err)
	if len(steps) != 1 {
		v.t.Fatalf("reaped %d steps", len(steps))
	}
}

// events are the types in a run's history. A step's has the path of the step.
func (v *env) events(run string) []string {
	v.t.Helper()
	var list []string
	for _, h := range v.history(run) {
		kind := h.Type
		if h.StepID.Valid {
			kind += " " + h.data["path"].(string)
		}
		list = append(list, kind)
	}
	return list
}

type entry struct {
	db.RunHistoryRow
	data map[string]any
}

func (v *env) history(run string) []entry {
	v.t.Helper()
	var id pgtype.UUID
	v.ok(id.Scan(run))
	rows, err := v.q.RunHistory(v.t.Context(), id)
	v.ok(err)
	list := make([]entry, len(rows))
	for i, r := range rows {
		list[i].RunHistoryRow = r
		v.ok(json.Unmarshal(r.Data, &list[i].data))
	}
	return list
}

func (v *env) wantEvents(run string, want ...string) {
	v.t.Helper()
	if got := v.events(run); !reflect.DeepEqual(got, want) {
		v.t.Errorf("events:\n got %s\nwant %s", strings.Join(got, ", "), strings.Join(want, ", "))
	}
}

// one reads a single text, such as a status or some JSON.
func (v *env) one(sql string, args ...any) string {
	v.t.Helper()
	var s *string
	v.ok(v.conn.QueryRow(v.t.Context(), sql, args...).Scan(&s))
	if s == nil {
		return "null"
	}
	return *s
}

// wantRun checks how a run ended. output and failure are JSON.
func (v *env) wantRun(run, status, output, failure string) {
	v.t.Helper()
	got := v.one(`SELECT jsonb_build_object('status', status, 'output', output, 'error', error, 'over', finished_at IS NOT NULL)::text FROM runs WHERE id = $1`, run)
	wantJSON(v.t, "the run", got, fmt.Sprintf(`{"status": %q, "output": %s, "error": %s, "over": %v}`, status, output, failure, status != "running"))
}

// wantSteps checks the status of every step, in the order they were stored, as in "a success, b failed".
func (v *env) wantSteps(run, want string) {
	v.t.Helper()
	if got := v.one(`SELECT string_agg(path || ' ' || status, ', ' ORDER BY seq) FROM steps WHERE run_id = $1`, run); got != want {
		v.t.Errorf("steps: got %s, want %s", got, want)
	}
}

func (v *env) stepInput(run, path string) string {
	v.t.Helper()
	return v.one(`SELECT input::text FROM steps WHERE run_id = $1 AND path = $2`, run, path)
}

func (v *env) stepError(run, path string) string {
	v.t.Helper()
	return v.one(`SELECT error::text FROM steps WHERE run_id = $1 AND path = $2`, run, path)
}

func wantJSON(t testing.TB, what, got, want string) {
	t.Helper()
	var g, w any
	if err := errors.Join(json.Unmarshal([]byte(got), &g), json.Unmarshal([]byte(want), &w)); err != nil || !reflect.DeepEqual(g, w) {
		t.Errorf("%s: got %s, want %s (%v)", what, got, want, err)
	}
}

// node is a step in a definition.
func node(id, more string) string {
	if more != "" {
		more = ", " + more
	}
	node := `"t.safe"`
	if strings.Contains(more, `"node":`) {
		return `{"id": "` + id + `", "type": "node"` + more + `}`
	}
	return `{"id": "` + id + `", "type": "node", "node": ` + node + more + `}`
}

// agent is a step that this version cannot run.
func agent(id string) string {
	return `{"id": "` + id + `", "type": "agent", "model": {"provider": "p", "name": "m"}, "prompt": "?", "budget": {"max_turns": 1}}`
}

func steps(list ...string) string     { return `"steps": [` + strings.Join(list, ", ") + `]` }
func onFailure(list ...string) string { return `, "on_failure": [` + strings.Join(list, ", ") + `]` }

// The sequences in the section "Events" of docs/design/m3-running.md.

func TestEventsOfOneStep(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", "")))
	v.complete(v.claim("a"), `{}`)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "step.succeeded a", "scope.succeeded", "run.succeeded")
	v.wantRun(run, "success", "null", "null")
	v.idle()
}

func TestEventsOfAFailure(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""), node("b", "")) + onFailure(node("tell", "")))
	v.fail(v.claim("a"), "busy")
	v.complete(v.claim("@on_failure/tell"), `{}`)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "step.failed a", "step.skipped b", "scope.failed",
		"scope.opened", "step.queued @on_failure/tell", "step.claimed @on_failure/tell", "step.succeeded @on_failure/tell", "scope.succeeded", "run.failed")
	v.wantRun(run, "failed", "null", `{"code": "busy", "message": "busy happened", "step": "a"}`)
	v.idle()
}

func TestEventsOfALostWorker(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", "")))
	lost := v.claim("a")
	v.reap(lost)
	v.complete(v.claim("a"), `{}`)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "worker.lost a", "step.requeued a", "step.claimed a", "step.succeeded a", "scope.succeeded", "run.succeeded")

	run = v.run(steps(node("a", `"node": "t.unsafe"`)))
	lost = v.claim("a")
	v.reap(lost)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "worker.lost a", "step.failed a", "scope.failed", "run.failed")
	v.wantRun(run, "failed", "null", `{"code": "worker_lost", "message": "worker w1 stopped responding", "step": "a"}`)

	// The worker was not dead after all.
	if err := v.e.Complete(t.Context(), v.conn, lost, []byte(`{}`)); !errors.Is(err, ErrNotYours) {
		t.Errorf("a late result: %v", err)
	}
	v.wantSteps(run, "a failed")
	v.idle()
}

func TestEventsOfACancel(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""), node("b", "")) + onFailure(node("tell", "")))
	a := v.claim("a")
	if running, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine"); running != 1 || err != nil {
		t.Errorf("cancel: %d running, %v", running, err)
	}
	v.wantRun(run, "running", "null", "null")
	v.ok(v.e.Canceled(t.Context(), v.conn, a))
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "run.cancel_requested", "step.canceled b", "scope.canceled", "step.canceled a", "run.canceled")
	v.wantRun(run, "canceled", "null", "null")
	v.idle()
}

// What the events say, and who they name.
func TestWhatEventsSay(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(
		node("skips", `"needs": [], "if": "${1 > 2}"`),
		node("tries", `"needs": ["skips"], "retry": {"max_attempts": 2}`),
		node("last", "")) + onFailure(node("tell", "")))
	v.retry(v.claim("tries"), "busy", 0)
	v.reap(v.claim("tries"))
	v.retry(v.claim("tries"), "secret_in_message", 0)
	tell := v.claim("@on_failure/tell")
	_, err := v.e.Cancel(t.Context(), v.conn, run, "some_role")
	v.ok(err)
	v.ok(v.e.Canceled(t.Context(), v.conn, tell))

	var got []string
	for _, h := range v.history(run) {
		b, _ := json.Marshal(h.data)
		who := h.ActorType
		if h.ActorID.Valid {
			who += " " + h.ActorID.String
		}
		got = append(got, fmt.Sprintf("%s | %s | %s", h.Type, who, b))
		hasScope, hasStep := strings.HasPrefix(h.Type, "scope.") || h.StepID.Valid, strings.HasPrefix(h.Type, "step.") || h.Type == "worker.lost"
		if h.ScopeID.Valid != hasScope || h.StepID.Valid != hasStep {
			t.Errorf("%s names the scope %v and the step %v", h.Type, h.ScopeID, h.StepID)
		}
	}
	want := []string{
		`run.created | operator wf_engine | {"status":"running","version":1,"workflow_id":"flow"}`,
		`scope.opened | engine | {"path":"","steps":["skips","tries","last"]}`,
		`step.skipped | engine | {"path":"skips","reason":"condition"}`,
		`step.queued | engine | {"path":"tries"}`,
		`step.claimed | worker w1 | {"attempt":1,"path":"tries"}`,
		`step.requeued | worker w1 | {"attempt":1,"code":"busy","delay_ms":0,"path":"tries"}`,
		`step.claimed | worker w1 | {"attempt":2,"path":"tries"}`,
		`worker.lost | engine | {"attempt":2,"path":"tries","worker":"w1"}`,
		`step.requeued | engine | {"attempt":2,"code":"worker_lost","delay_ms":0,"path":"tries"}`,
		`step.claimed | worker w1 | {"attempt":3,"path":"tries"}`,
		`step.failed | worker w1 | {"attempt":3,"code":"secret_in_message","path":"tries"}`,
		`step.skipped | engine | {"path":"last","reason":"scope_failed"}`,
		`scope.failed | engine | {"path":""}`,
		`scope.opened | engine | {"path":"@on_failure","steps":["tell"]}`,
		`step.queued | engine | {"path":"@on_failure/tell"}`,
		`step.claimed | worker w1 | {"attempt":1,"path":"@on_failure/tell"}`,
		`run.cancel_requested | operator some_role | {}`,
		`scope.canceled | engine | {"path":"@on_failure"}`,
		`step.canceled | worker w1 | {"attempt":1,"path":"@on_failure/tell"}`,
		`run.canceled | engine | {}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	run = v.run(steps(node("a", "")))
	v.fail(v.claim("a"), "busy")
	h := v.history(run)
	if last := h[len(h)-1]; last.Type != "run.failed" || !reflect.DeepEqual(last.data, map[string]any{"failed_step": "a", "code": "busy"}) {
		t.Errorf("%s %v", last.Type, last.data)
	}
	if n := v.one(`SELECT count(*)::text FROM events WHERE data::text LIKE '%happened%'`); n != "0" {
		t.Errorf("%s events hold the message of an error", n)
	}
}

// What a step gets from its definition, its node and the steps before it.
func TestInputOfAStep(t *testing.T) {
	v := newEnv(t)
	v.save("flow", `"input": {"type": "object", "properties": {"n": {"type": "integer", "default": 7}, "to": {"type": "string"}}}, `+steps(
		node("first", `"node": "t.typed", "with": {"n": "${input.n}"}`),
		node("fails", `"on_error": "continue"`),
		`{"id": "post", "type": "node", "node": "discord.send_message", "credentials": {"webhook": "ops"}, "with": {"content": "<${input.to}> ${steps.first.output.x} ${steps.fails.error.code} ${run.id} ${trigger.type}"}}`,
		node("skipped", `"if": "${steps.fails.status == 'success'}"`),
		node("end", `"with": {"skipped": "${steps.skipped.output}", "same": "${now() >= run.started_at}"}`),
	)+`, "output": {"x": "${steps.first.output.x}", "to": "${input.to}", "all": ["${steps.skipped.status}"]}`)
	run := v.start("flow", `{"to": "you & me"}`)
	wantJSON(t, "the input of the run", v.one(`SELECT input::text FROM runs WHERE id = $1`, run), `{"n": 7, "to": "you & me"}`)
	wantJSON(t, "first", v.stepInput(run, "first"), `{"with": {"n": 7, "port": 22}}`)
	v.complete(v.claim("first"), `{"x": 9007199254740993}`)
	v.fail(v.claim("fails"), "busy")
	if s := v.stepInput(run, "post"); !strings.Contains(s, `"content": "<you & me> 9007199254740993 busy `+run+` manual"`) || !strings.Contains(s, `"credentials": {"webhook": "ops"}`) {
		t.Errorf("post: %s", s)
	}
	v.complete(v.claim("post"), `{}`)
	wantJSON(t, "end", v.stepInput(run, "end"), `{"with": {"skipped": null, "same": true}}`)
	v.complete(v.claim("end"), `{}`)
	if s := v.one(`SELECT output::text FROM runs WHERE id = $1`, run); !strings.Contains(s, "9007199254740993") {
		t.Errorf("a digit was lost: %s", s)
	}
	v.wantRun(run, "success", `{"x": 9007199254740993, "to": "you & me", "all": ["skipped"]}`, "null")
	v.wantSteps(run, "first success, fails failed, post success, skipped skipped, end success")
	wantJSON(t, "an input that is given", v.one(`SELECT input::text FROM runs WHERE id = $1`, v.start("flow", `{"n": 8}`)), `{"n": 8}`)
}

// Steps whose needs are met are queued together, in any shape of graph, and a skipped step
// makes the ones after it ready at once.
func TestOrder(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(
		node("join", `"needs": ["b", "c"]`), // written first, runs last
		node("a", `"needs": []`), node("b", `"needs": ["a"]`), node("c", `"needs": ["a"]`),
		node("s3", `"needs": ["s2"]`), node("s2", `"needs": ["s1"], "if": "${steps.s1.status != 'skipped'}"`), node("s1", `"needs": [], "if": "${false}"`)))
	v.wantSteps(run, "join pending, a queued, b pending, c pending, s3 queued, s2 skipped, s1 skipped")
	v.complete(v.claim("a"), `{}`)
	s3, b, c := v.claim("s3"), v.claim("b"), v.claim("c")
	v.complete(c, `{}`)
	v.wantSteps(run, "join pending, a success, b running, c success, s3 running, s2 skipped, s1 skipped")
	v.complete(b, `{}`)
	v.complete(v.claim("join"), `{}`)
	v.wantRun(run, "running", "null", "null")
	v.complete(s3, `{}`)
	v.wantRun(run, "success", "null", "null")
}

func TestRunWithNothingToDo(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"if": "${input.go == true}"`)) + `, "output": "${steps.a.status}"`)
	v.wantEvents(run, "run.created", "scope.opened", "step.skipped a", "scope.succeeded", "run.succeeded")
	v.wantRun(run, "success", `"skipped"`, "null")
}

// Running steps finish and keep their output. Queued ones do not start.
func TestAFailureBesideOtherSteps(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(
		node("again", `"needs": [], "retry": {"max_attempts": 5}`), node("slow", `"needs": []`), node("breaks", `"needs": []`), node("never", `"needs": []`),
		node("tries", `"needs": [], "retry": {"max_attempts": 5}`), node("after", `"needs": ["slow"]`)) + onFailure(node("tell", `"with": {"slow": "${steps.slow.output.x}", "step": "${run.failed_step}"}`)))
	again, slow, breaks := v.claim("again"), v.claim("slow"), v.claim("breaks")
	v.retry(again, "later", time.Hour)
	v.fail(breaks, "bad")
	v.wantSteps(run, "again failed, slow running, breaks failed, never skipped, tries skipped, after skipped")
	v.wantRun(run, "running", "null", "null")
	v.idle()
	v.complete(slow, `{"x": 1}`)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued again", "step.queued slow", "step.queued breaks", "step.queued never", "step.queued tries",
		"step.claimed again", "step.claimed slow", "step.claimed breaks", "step.requeued again", "step.failed breaks", "step.skipped after", "step.failed again", "step.skipped never", "step.skipped tries",
		"step.succeeded slow", "scope.failed", "scope.opened", "step.queued @on_failure/tell")
	// The run names the step that caused the failure, and not the one that it stopped.
	wantJSON(t, "tell", v.stepInput(run, "@on_failure/tell"), `{"with": {"slow": 1, "step": "breaks"}}`)
	v.complete(v.claim("@on_failure/tell"), `{}`)
	v.wantRun(run, "failed", "null", `{"code": "bad", "message": "bad happened", "step": "breaks"}`)

	// Of two that failed by themselves it is the one that failed first. One that may fail does not count.
	run = v.run(steps(node("second", `"needs": []`), node("may", `"needs": [], "on_error": "continue"`), node("first", `"needs": []`), node("third", `"needs": []`)))
	second, may, first, third := v.claim("second"), v.claim("may"), v.claim("first"), v.claim("third")
	v.fail(may, "allowed")
	v.fail(first, "one")
	v.fail(second, "two")
	v.fail(third, "three")
	v.wantRun(run, "failed", "null", `{"code": "one", "message": "one happened", "step": "first"}`)

	// A step that would be tried again fails for good when its scope has failed in the meantime.
	run = v.run(steps(node("breaks", `"needs": []`), node("tries", `"needs": [], "retry": {"max_attempts": 5}`)))
	breaks, tries := v.claim("breaks"), v.claim("tries")
	v.fail(breaks, "bad")
	v.retry(tries, "later", 0)
	v.wantSteps(run, "breaks failed, tries failed")
	v.wantEvents(run, "run.created", "scope.opened", "step.queued breaks", "step.queued tries", "step.claimed breaks", "step.claimed tries",
		"step.failed breaks", "step.requeued tries", "step.failed tries", "scope.failed", "run.failed")
	v.idle()
}

// A worker claims a step while another step takes the scope down. The scope waits for it.
func TestAFailureDuringAClaim(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"needs": []`), node("b", `"needs": []`)))
	a := v.claim("a")
	tx, err := testdb.Engine(t, v.cfg).Begin(t.Context())
	v.ok(err)
	b, err := db.New(tx).ClaimStep(t.Context(), db.ClaimStepParams{WorkerID: text("w2"), Column2: []string{"default"}})
	v.ok(err)
	other := testdb.Engine(t, v.cfg)
	failed := make(chan error)
	go func() { failed <- v.e.Fail(t.Context(), other, a, &sdk.Error{Code: "bad", Message: "no"}) }()
	for v.one(`SELECT count(*)::text FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == "0" {
		select {
		case err := <-failed:
			t.Fatalf("it did not wait for the claim: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	v.ok(tx.Commit(t.Context()))
	v.ok(<-failed)
	v.wantSteps(run, "a failed, b running")
	v.wantRun(run, "running", "null", "null")
	v.complete(Attempt{Run: b.RunID, Step: b.ID, Path: b.Path, Worker: "w2", Number: b.Attempt}, `{}`)
	v.wantSteps(run, "a failed, b success")
	v.wantRun(run, "failed", "null", `{"code": "bad", "message": "no", "step": "a"}`)
}

func TestOnFailure(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("ok", ""), node("kept", ""), node("breaks", "")) + onFailure(
		node("tell", `"with": {"step": "${run.failed_step}", "code": "${run.error.code}", "message": "${run.error.message}", "kept": "${steps.kept.output.x}", "status": "${steps.breaks.status}"}`),
		node("ok", `"with": {"tell": "${steps.tell.output.y}"}`), // hides the step of the same name
		node("last", `"with": {"ok": "${steps.ok.output.x}"}`)))
	v.complete(v.claim("ok"), `{"x": 0}`)
	v.complete(v.claim("kept"), `{"x": 1}`)
	v.fail(v.claim("breaks"), "bad")
	wantJSON(t, "tell", v.stepInput(run, "@on_failure/tell"), `{"with": {"step": "breaks", "code": "bad", "message": "bad happened", "kept": 1, "status": "failed"}}`)
	v.complete(v.claim("@on_failure/tell"), `{"y": 2}`)
	wantJSON(t, "ok", v.stepInput(run, "@on_failure/ok"), `{"with": {"tell": 2}}`)
	v.complete(v.claim("@on_failure/ok"), `{"x": 3}`)
	wantJSON(t, "last", v.stepInput(run, "@on_failure/last"), `{"with": {"ok": 3}}`)
	// The run keeps its first error.
	v.fail(v.claim("@on_failure/last"), "worse")
	v.wantRun(run, "failed", "null", `{"code": "bad", "message": "bad happened", "step": "breaks"}`)
	if e := v.events(run); !reflect.DeepEqual(e[len(e)-2:], []string{"scope.failed", "run.failed"}) {
		t.Errorf("%v", e)
	}
}

// What is wrong with a run becomes a failed step, and never an error of the transaction.
func TestWhatFailsAPendingStep(t *testing.T) {
	v := newEnv(t)
	for _, tc := range []struct{ name, step, code, message string }{
		{"its condition", `"if": "${input.nope}"`, "bad_expression", "if: must give true or false, not null, in ${input.nope}"},
		{"an expression", `"with": {"x": "${1 / 0}"}`, "bad_expression", "with.x: gives a number that is not finite, such as a division by zero, in ${1 / 0}"},
		{"too much work", `"with": {"x": "${reduce(1..40, [#acc, #acc], 1)}"}`, "bad_expression", "with.x: takes too much work, in ${reduce(1..40, [#acc, #acc], 1)}"},
		{"a parameter", `"node": "t.typed", "with": {"n": "${'x'}"}`, "bad_params", "with.n: got string, want integer"},
	} {
		run := v.run(steps(node("a", tc.step), node("b", "")))
		v.wantEvents(run, "run.created", "scope.opened", "step.failed a", "step.skipped b", "scope.failed", "run.failed")
		message, _ := json.Marshal(tc.message)
		v.wantRun(run, "failed", "null", fmt.Sprintf(`{"code": %q, "message": %s, "step": "a"}`, tc.code, message))
		wantJSON(t, tc.name, v.stepError(run, "a"), fmt.Sprintf(`{"code": %q, "message": %s, "retryable": false}`, tc.code, message))
		if h := v.history(run); !reflect.DeepEqual(h[2].data, map[string]any{"path": "a", "attempt": 0.0, "code": tc.code}) {
			t.Errorf("%s: %v", tc.name, h[2].data)
		}
	}

	// Nothing is queued after that, though it waits for nothing.
	run := v.run(steps(node("a", `"with": {"x": "${1 / 0}"}`), node("b", `"needs": []`)))
	v.wantEvents(run, "run.created", "scope.opened", "step.failed a", "step.skipped b", "scope.failed", "run.failed")

	run = v.run(steps(node("a", `"with": {"x": "${1 / 0}"}, "on_error": "continue"`), node("b", `"with": {"was": "${steps.a.error.code}"}`)))
	wantJSON(t, "after one that may fail", v.stepInput(run, "b"), `{"with": {"was": "bad_expression"}}`)
	v.complete(v.claim("b"), `{}`)
	v.wantRun(run, "success", "null", "null")

	// Each step has the whole limit on work, also when one transaction queues several.
	half := `"needs": [], "with": {"x": "${count(1..900000, # % 7 == 3 && # % 5 == 2)}"}`
	// But its if and its with share one. This takes two thirds of it. With "> 0" in place
	// of "!= 0", Expr would stop at the first one it finds.
	const most = `count(1..800000, # % 7 == 3 && # % 5 == 2 && # > 5 || # < 9)`
	run = v.run(steps(node("a", `"needs": [], "if": "${`+most+` != 0}"`), node("b", `"needs": [], "with": {"x": "${`+most+`}"}`)))
	v.wantSteps(run, "a queued, b queued")
	v.complete(v.claim("a"), `{}`)
	v.complete(v.claim("b"), `{}`)
	run = v.run(steps(node("a", `"if": "${`+most+` != 0}", "with": {"x": "${`+most+`}"}`)))
	wantJSON(t, "if and with", v.stepError(run, "a"), `{"code": "bad_expression", "message": "with.x: takes too much work, in ${`+most+`}", "retryable": false}`)
	run = v.run(steps(node("a", half), node("b", half), node("c", half)))
	v.wantSteps(run, "a queued, b queued, c queued")
	v.complete(v.claim("a"), `{}`)
	v.complete(v.claim("b"), `{}`)
	v.complete(v.claim("c"), `{}`)
}

func TestWrongOutput(t *testing.T) {
	v := newEnv(t)
	const body = `, "output": {"x": "${steps.a.output.x.y}"}`
	run := v.run(steps(node("a", "")) + body)
	v.complete(v.claim("a"), `{}`)
	const failure = `{"code": "bad_expression", "message": "output.x: cannot fetch y from <nil>, in ${steps.a.output.x.y}", "step": null}`
	v.wantRun(run, "failed", "null", failure)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "step.succeeded a", "scope.failed", "run.failed")

	run = v.run(steps(node("a", "")) + body + onFailure(node("tell", `"with": {"step": "${run.failed_step}", "code": "${run.error.code}", "a": "${steps.a.status}"}`)))
	v.complete(v.claim("a"), `{}`)
	wantJSON(t, "tell", v.stepInput(run, "@on_failure/tell"), `{"with": {"step": null, "code": "bad_expression", "a": "success"}}`)
	v.complete(v.claim("@on_failure/tell"), `{}`)
	v.wantRun(run, "failed", "null", failure)
}

// An expression may give 5,000 lists inside each other, and the definition can have more
// around it. JSON is written up to 10,000 deep. What is deeper fails the step or the output,
// and not the transaction: the reaper would then fail for all other runs too.
func TestListsNestedTooDeeply(t *testing.T) {
	v := newEnv(t)
	nested := func(n int, in string) string { return strings.Repeat("[", n) + in + strings.Repeat("]", n) }
	given := `{"x": ` + nested(4900, "1") + `}`
	around := func(n int) string { return nested(n, `"${steps.a.output.x}"`) }

	// The object of the input and the one of with count too.
	run := v.run(steps(node("a", ""), node("b", `"with": {"x": `+around(5098)+`}`)) + `, "output": ` + around(5100))
	v.complete(v.claim("a"), given)
	v.complete(v.claim("b"), `{}`)
	v.wantSteps(run, "a success, b success")
	if got := v.one(`SELECT status || ' ' || length(output::text) FROM runs WHERE id = $1`, run); got != "success 20001" {
		t.Errorf("as deep as it can be: %s", got)
	}

	const input = `{"code": "bad_expression", "message": "with: cannot be written as JSON: exceeded max depth", "step": "b"}`
	run = v.run(steps(node("a", ""), node("b", `"with": {"x": `+around(5099)+`}`)))
	v.complete(v.claim("a"), given)
	v.wantRun(run, "failed", "null", input)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "step.succeeded a", "step.failed b", "scope.failed", "run.failed")

	run = v.run(steps(node("a", "")) + `, "output": ` + around(5101) + onFailure(node("tell", `"with": {"code": "${run.error.code}"}`)))
	v.complete(v.claim("a"), given)
	wantJSON(t, "tell", v.stepInput(run, "@on_failure/tell"), `{"with": {"code": "bad_expression"}}`)
	v.complete(v.claim("@on_failure/tell"), `{}`)
	v.wantRun(run, "failed", "null", `{"code": "bad_expression", "message": "output: cannot be written as JSON: exceeded max depth", "step": null}`)

	// The reaper takes the last step that b waits for, and one of another run.
	run = v.run(steps(node("a", ""), node("lost", `"needs": [], "node": "t.unsafe", "on_error": "continue"`), node("b", `"needs": ["a", "lost"], "with": {"x": `+around(5099)+`}`)))
	v.complete(v.claim("a"), given)
	v.claim("lost")
	v.save("other", steps(node("c", "")))
	other := v.start("other", `{}`)
	v.claim("c")
	_, err := v.conn.Exec(t.Context(), `UPDATE steps SET last_ping = now() - interval '1 hour' WHERE status = 'running'`)
	v.ok(err)
	taken, err := v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts)
	if len(taken) != 2 || err != nil {
		t.Errorf("reaped %d steps, error %v", len(taken), err)
	}
	v.wantRun(run, "failed", "null", input)
	v.wantSteps(other, "c queued")
}

// A run outlives the build that started it.
func TestAnotherBuild(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""), node("b", "")))
	other, err := catalog.New(testnodes.Examples()...)
	v.ok(err)
	v.e = New(other)
	v.complete(v.claim("a"), `{}`)
	v.wantRun(run, "failed", "null", `{"code": "unknown_node", "message": "there is no node \"t.safe\" in this build of the engine", "step": "b"}`)

	// And one that cannot read the definition at all.
	for _, last := range []bool{false, true} {
		v.e = New(nodes(t))
		body := steps(node("a", ""), node("b", ""))
		if last {
			body = steps(node("a", ""))
		}
		run = v.run(body)
		a := v.claim("a")
		version := v.one(`SELECT version_id::text FROM runs WHERE id = $1`, run)
		var id int64
		fmt.Sscan(version, &id)
		v.e.versions[id] = readVersion("flow", 1, []byte(`{"steps": 5}`))
		v.complete(a, `{}`)
		if why := v.one(`SELECT concat_ws(' ', status, error->>'code', error->>'message') FROM runs WHERE id = $1`, run); !strings.HasPrefix(why, map[bool]string{
			false: "failed unknown_node this build of the engine cannot read the definition of the step: ",
			true:  "failed bad_expression output: this build of the engine cannot read the definition: "}[last]) {
			t.Error(why)
		}
	}
	v.idle()
}

func TestHowAStepIsStored(t *testing.T) {
	v := newEnv(t)
	run := v.run(`"priority": 70, "defaults": {"retry": {"max_attempts": 4}}, ` + steps(
		node("safe", ""), node("keyed", `"node": "t.keyed", "retry": {"max_attempts": 2}`), node("unsafe", `"node": "t.unsafe"`), node("own", `"node": "t.keyed", "timeout": "5s"`)))
	stored := func() string {
		return v.one(`SELECT string_agg(concat_ws(' ', step_key, kind, node, node_version, rerun_safe, max_attempts, timeout, lane, priority), E'\n' ORDER BY seq) FROM steps WHERE run_id = $1`, run)
	}
	if got, want := stored(), "safe node t.safe 1.2.3 t 4 00:10:00 default 70\nkeyed node t.keyed 1.2.3 t 2 00:01:30 default 70\n"+
		"unsafe node t.unsafe 1.2.3 f 1 00:10:00 default 70\nown node t.keyed 1.2.3 t 4 00:00:05 default 70"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	run = v.run(`"defaults": {"timeout": "2m"}, ` + steps(node("safe", ""), node("keyed", `"node": "t.keyed"`), node("own", `"timeout": "5s"`)))
	if got, want := stored(), "safe node t.safe 1.2.3 t 1 00:02:00 default 50\nkeyed node t.keyed 1.2.3 t 1 00:02:00 default 50\nown node t.safe 1.2.3 t 1 00:00:05 default 50"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

func TestStartRefuses(t *testing.T) {
	v := newEnv(t)
	v.save("later", `"concurrency": {"limit": 1}, `+steps(agent("a"), approval("ask", ""), wait("w", `"for": "1s"`),
		choice("s", "", when("yes", "true", foreach("each", `"items": [1]`, node("x", `"require_approval": true`), loop("l", `"max_iterations": 1`, agent("b")))),
			otherwise(choice("deep", "", otherwise(agent("c")), when("no", "false", node("fine", ""))))))+
		onFailure(agent("d"), node("tell", `"require_approval": true`)))
	v.save("off", steps(node("a", "")))
	_, err := v.conn.Exec(t.Context(), `UPDATE workflows SET enabled = false WHERE id = 'off'`)
	v.ok(err)
	v.save("typed", `"input": {"type": "object", "required": ["steps"], "additionalProperties": false, "properties": {"steps": {"type": "array", "items": {"type": "string"}}, "n": {"type": "integer"}}}, `+steps(node("a", "")))
	v.ok(v.q.UpsertWorkflow(t.Context(), "empty"))
	for _, tc := range []struct{ workflow, input, want string }{
		{"nope", `{}`, `there is no workflow "nope"`},
		{"empty", `{}`, `there is no workflow "empty"`},
		{"off", `{}`, `workflow off is switched off`},
		{"later", `{}`, "a: type: this version of the engine cannot run a step of the type \"agent\"\n" +
			"s/yes/each/l/b: type: this version of the engine cannot run a step of the type \"agent\"\n" +
			"s/default/deep/default/c: type: this version of the engine cannot run a step of the type \"agent\"\n" +
			"@on_failure/d: type: this version of the engine cannot run a step of the type \"agent\""},
		{"typed", `{}`, `input: schema: "steps" is missing`},
		{"typed", `{"steps": ["x", 5], "n": "y", "m": 1}`, "input: schema: \"m\" is not allowed here\ninput: schema: n: got string, want integer\ninput: schema: steps[1]: got number, want string"},
		{"typed", `{"steps": ["\u0000"]}`, `input: storable: steps[0]: contains \u0000, which the database cannot store`},
		{"typed", `{"steps": [], "n": 1e999}`, `input: storable: n: 1e999 is too large: a number must fit in 64 bits`},
		{"typed", `[]`, `input: schema: must be a JSON object`},
		{"typed", `{"n": 1,}`, `input: json: line 1: `},
	} {
		_, err := v.e.Start(t.Context(), v.conn, tc.workflow, []byte(tc.input), "wf_engine")
		_, refused := errors.AsType[*Refused](err)
		_, wrong := errors.AsType[definition.Problems](err)
		if err == nil || refused == wrong || wrong != (tc.workflow == "typed") || err.Error() != tc.want && !(strings.HasSuffix(tc.want, ": ") && strings.HasPrefix(err.Error(), tc.want)) {
			t.Errorf("%s with %s: %T %v", tc.workflow, tc.input, err, err)
		}
	}
	if left := v.one(`SELECT (SELECT count(*) FROM runs) + (SELECT count(*) FROM policy_versions) + (SELECT count(*) FROM events WHERE run_id IS NOT NULL OR type = 'policy.changed') || ''`); left != "0" {
		t.Errorf("a refused start left %s rows", left)
	}
}

// The first run makes the policy with no rule, whoever is first, and only once.
func TestFirstPolicy(t *testing.T) {
	v := newEnv(t)
	v.save("one", steps(node("a", "")))
	v.save("two", steps(node("a", "")))
	started := make(chan error)
	for _, workflow := range []string{"one", "two", "one", "two"} {
		conn := testdb.Engine(t, v.cfg)
		go func() {
			_, err := New(v.e.nodes).Start(t.Context(), conn, workflow, []byte(`{}`), "wf_engine")
			started <- err
		}()
	}
	for range 4 {
		if err := <-started; err != nil {
			t.Error(err)
		}
	}
	if got := v.one(`SELECT string_agg(version || document::text, ',') FROM policy_versions`); got != "1{}" {
		t.Errorf("policies: %s", got)
	}
	if got := v.one(`SELECT count(DISTINCT policy_version_id) || ' ' || count(*) FROM runs`); got != "1 4" {
		t.Errorf("policies and runs: %s", got)
	}
	if got := v.one(`SELECT string_agg(actor_type || data::text, ',') FROM events WHERE type = 'policy.changed' AND run_id IS NULL`); got != `engine{"version": 1, "previous_version": null}` {
		t.Errorf("events: %s", got)
	}
}

func TestCancel(t *testing.T) {
	v := newEnv(t)
	cancel := func(run string) (int, string) {
		running, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine")
		if err == nil {
			return running, ""
		}
		if _, ok := errors.AsType[*Refused](err); !ok {
			t.Errorf("%T: %v", err, err)
		}
		return running, err.Error()
	}
	// Nothing runs: it ends at once, and the steps are closed in the order of their paths.
	run := v.run(steps(node("c", `"needs": []`), node("a", `"needs": []`), node("b", `"needs": ["a"]`)))
	if running, refused := cancel(run); running != 0 || refused != "" {
		t.Errorf("%d running, %s", running, refused)
	}
	v.wantEvents(run, "run.created", "scope.opened", "step.queued c", "step.queued a", "run.cancel_requested", "step.canceled a", "step.canceled b", "step.canceled c", "scope.canceled", "run.canceled")
	v.idle()
	if _, refused := cancel(run); refused != "run "+run+" is over already: canceled" {
		t.Error(refused)
	}
	if _, refused := cancel("x"); refused != `"x" is not the id of a run` {
		t.Error(refused)
	}
	if _, refused := cancel(newID().String()); !strings.HasPrefix(refused, "there is no run ") {
		t.Error(refused)
	}

	// An output counts, an error is not tried again, and a lost step does not come back.
	run = v.run(steps(node("a", `"needs": []`), node("b", `"needs": [], "retry": {"max_attempts": 9}`), node("c", `"needs": []`), node("d", `"needs": []`)) + onFailure(node("tell", "")))
	a, b, c, d := v.claim("a"), v.claim("b"), v.claim("c"), v.claim("d")
	if err := v.e.Canceled(t.Context(), v.conn, a); err == nil {
		t.Error("a step was cancelled in a run that nobody cancelled")
	}
	if running, refused := cancel(run); running != 4 || refused != "" {
		t.Errorf("%d running, %s", running, refused)
	}
	if _, refused := cancel(run); refused != "run "+run+" is being cancelled already" {
		t.Error(refused)
	}
	v.complete(a, `{"x": 1}`)
	v.retry(b, "busy", 0)
	v.reap(c)
	v.wantRun(run, "running", "null", "null")
	v.ok(v.e.Canceled(t.Context(), v.conn, d))
	v.wantSteps(run, "a success, b failed, c canceled, d canceled")
	v.wantRun(run, "canceled", "null", "null")
	if e := v.events(run); !reflect.DeepEqual(e[11:], []string{"scope.canceled", "step.succeeded a", "step.failed b", "worker.lost c", "step.requeued c", "step.canceled c", "step.canceled d", "run.canceled"}) {
		t.Errorf("%v", e)
	}
	v.idle()
	if err := v.e.Canceled(t.Context(), v.conn, d); !errors.Is(err, ErrNotYours) {
		t.Errorf("a second time: %v", err)
	}
}

// The database returns the steps it changed in no fixed order. The events have one.
func TestOrderOfEvents(t *testing.T) {
	v := newEnv(t)
	var list, paths []string
	for i := range 20 {
		id := fmt.Sprintf("s%02d", i*7%20)
		list, paths = append(list, node(id, `"needs": []`)), append(paths, id)
	}
	slices.Sort(paths)
	first := v.run(steps(list...))
	for range list {
		if _, path, err := claim(t.Context(), v.conn, "w1"); err != nil || path == "" {
			t.Fatal(path, err)
		}
	}
	// In the order of the paths backwards, so that the rows are not in order by themselves.
	backwards := func(set string) {
		t.Helper()
		for _, path := range slices.Backward(paths) {
			_, err := v.conn.Exec(t.Context(), `UPDATE steps SET `+set+` WHERE run_id = $1 AND path = $2`, first, path)
			v.ok(err)
		}
	}
	backwards(`last_ping = now() - interval '1 hour'`)
	_, err := v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts)
	v.ok(err)
	backwards(`priority = priority`)
	// An index on the path would hide a missing sort.
	_, err = v.conn.Exec(t.Context(), `SET enable_indexscan = off; SET enable_bitmapscan = off`)
	v.ok(err)
	_, err = v.e.Cancel(t.Context(), v.conn, first, "wf_engine")
	v.ok(err)
	got := map[string][]string{}
	for _, h := range v.history(first) {
		if h.StepID.Valid {
			got[h.Type] = append(got[h.Type], h.data["path"].(string))
		}
	}
	for _, kind := range []string{"worker.lost", "step.requeued", "step.canceled"} {
		if !slices.Equal(got[kind], paths) {
			t.Errorf("%s: %v", kind, got[kind])
		}
	}
}

// Moving a scope along once too often does no harm.
func TestAdvanceTwice(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""), node("b", "")))
	again := func() {
		t.Helper()
		before := v.events(run)
		var id, scope pgtype.UUID
		v.ok(id.Scan(run))
		v.ok(v.conn.QueryRow(t.Context(), `SELECT id FROM scopes WHERE run_id = $1`, id).Scan(&scope))
		v.ok(transact(t.Context(), v.conn, func(q *db.Queries) error {
			m, err := v.e.open(t.Context(), q, id, terms{})
			if err != nil {
				return err
			}
			return m.advance(t.Context(), scope)
		}))
		v.wantEvents(run, before...)
	}
	again()
	a := v.claim("a")
	again()
	v.complete(a, `{}`)
	again()
	v.complete(v.claim("b"), `{}`)
	again()
	v.wantRun(run, "success", "null", "null")
}

// A worker that dies takes all its steps with it. Each one's loss is recorded before
// anything that follows from it.
func TestSeveralLostSteps(t *testing.T) {
	v := newEnv(t)
	silence := func() {
		t.Helper()
		_, err := v.conn.Exec(t.Context(), `UPDATE steps SET last_ping = now() - interval '1 hour' WHERE status = 'running'`)
		v.ok(err)
		_, err = v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts)
		v.ok(err)
	}
	body := steps(node("a", `"needs": [], "node": "t.unsafe"`), node("b", `"needs": []`), node("c", `"needs": [], "node": "t.unsafe"`))
	begun := []string{"run.created", "scope.opened", "step.queued a", "step.queued b", "step.queued c", "step.claimed a", "step.claimed b", "step.claimed c"}
	run := v.run(body)
	v.claim("a")
	v.claim("b")
	v.claim("c")
	silence()
	v.wantEvents(run, append(begun, "worker.lost a", "step.failed a", "worker.lost b", "step.requeued b", "worker.lost c", "step.failed c", "step.failed b", "scope.failed", "run.failed")...)

	run = v.run(body)
	v.claim("a")
	v.claim("b")
	v.claim("c")
	_, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine")
	v.ok(err)
	silence()
	v.wantEvents(run, append(begun, "run.cancel_requested", "scope.canceled", "worker.lost a", "step.failed a", "worker.lost b", "step.requeued b", "worker.lost c", "step.failed c", "step.canceled b", "run.canceled")...)
	v.idle()
}

// A result of an attempt that is no longer the current one changes nothing.
func TestLateResults(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"retry": {"max_attempts": 3}`), node("b", "")))
	first := v.claim("a")
	v.retry(first, "busy", 0)
	second := v.claim("a")
	before := v.events(run)
	stranger := second
	stranger.Worker = "w2"
	gone := second
	gone.Run = newID()
	for _, a := range []Attempt{first, stranger, gone} {
		for name, err := range map[string]error{
			"complete": v.e.Complete(t.Context(), v.conn, a, []byte(`{}`)),
			"fail":     v.e.Fail(t.Context(), v.conn, a, &sdk.Error{Code: "x"}),
		} {
			if !errors.Is(err, ErrNotYours) {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
	v.wantEvents(run, before...)
	v.wantSteps(run, "a running, b pending")
	v.complete(second, `{}`)
	v.wantSteps(run, "a success, b queued")
	h := v.history(run)
	if d := h[4].data; h[4].Type != "step.requeued" || d["delay_ms"] != 0.0 {
		t.Errorf("%v", h[4])
	}
	v.retry(v.claim("b"), "busy", 1500*time.Millisecond) // b has one attempt only
	v.wantRun(run, "failed", "null", `{"code": "busy", "message": "busy happened", "step": "b"}`)
}

func TestRetryDelay(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"retry": {"max_attempts": 2}`)))
	v.retry(v.claim("a"), "busy", 90*time.Minute)
	v.idle()
	h := v.history(run)
	if last := h[len(h)-1]; last.Type != "step.requeued" || last.data["delay_ms"] != 5400000.0 {
		t.Errorf("%s %v", last.Type, last.data)
	}
	if wait := v.one(`SELECT (run_at - now() BETWEEN interval '89 minutes' AND interval '90 minutes')::text FROM steps WHERE run_id = $1`, run); wait != "true" {
		t.Error("the delay was not stored")
	}
}

// Postgres refuses a NUL. The result of a command that has run must be stored all the same.
func TestTextThatPostgresRefuses(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""), node("b", "")))
	v.complete(v.claim("a"), `{"x": "a\u0000b", "y": "a\\u0000b", "z": "\\\u0000", "\u0000": 1, "u": "a`+"\xff"+`b"}`)
	wantJSON(t, "the output", v.one(`SELECT output::text FROM steps WHERE run_id = $1 AND path = 'a'`, run), `{"x": "a�b", "y": "a\\u0000b", "z": "\\�", "�": 1, "u": "a�b"}`)
	v.ok(v.e.Fail(t.Context(), v.conn, v.claim("b"), &sdk.Error{Code: "x", Message: "a\x00b\xffc"}))
	wantJSON(t, "the error", v.stepError(run, "b"), `{"code": "x", "message": "a�b�c", "retryable": false}`)
}

// Some outputs cannot be stored, or not read again. The node has run by then, so the step
// ends, and the run goes on as after any other error.
func TestOutputsThatCannotBeKept(t *testing.T) {
	v := newEnv(t)
	nested := func(n int) string { // n in all, with the object around them
		return `{"x": ` + strings.Repeat("[", n-1) + strings.Repeat("]", n-1) + `}`
	}
	many := func(number string, n int) string {
		return `{"x": [` + strings.Repeat(number+", ", n-1) + number + `]}`
	}
	const refused = "the database cannot store the output: "
	for name, tc := range map[string]struct{ output, message string }{
		"the first half of a surrogate pair":   {`{"x": "\ud800"}`, refused + "invalid input syntax for type json: Unicode low surrogate must follow a high surrogate."},
		"the second half, in a name":           {`{"\udc00": 1}`, refused + "invalid input syntax for type json: Unicode low surrogate must follow a high surrogate."},
		"a number that is too large":           {`{"x": 1e200000}`, refused + "value overflows numeric format"},
		"a number that is too close to 0":      {`{"x": -1e-20000}`, refused + "value overflows numeric format"},
		"an exponent that does not fit an int": {`{"x": 1e99999999999999999999}`, refused + "value overflows numeric format"},
		"an exponent that is only just an int": {`{"x": 1e999999999}`, refused + "value overflows numeric format"},
		"lists that Postgres would store":      {nested(10_001), "the engine cannot read the output: "},
		"lists that it would not":              {nested(100_000), "the engine cannot read the output: "},
		"numbers with too many digits":         {many("1e131071", 9000), "the numbers of the output have more than 268435456 digits together"},
		"the same after the point":             {many("1E-16383", 20_000), "the numbers of the output have more than 268435456 digits together"},
		"no JSON":                              {`{"x": `, "the engine cannot read the output: "},
	} {
		run := v.run(steps(node("a", `"retry": {"max_attempts": 3}, "on_error": "continue"`), node("b", `"with": {"code": "${steps.a.error.code}", "output": "${steps.a.output}"}`)))
		v.complete(v.claim("a"), tc.output)
		v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "step.failed a", "step.queued b")
		var failure sdk.Error
		v.ok(json.Unmarshal([]byte(v.stepError(run, "a")), &failure))
		if failure.Code != "bad_output" || failure.Retryable || !strings.HasPrefix(failure.Message, tc.message) || tc.message == "" {
			t.Errorf("%s: %+v", name, failure)
		}
		wantJSON(t, name, v.stepInput(run, "b"), `{"with": {"code": "bad_output", "output": null}}`)
		v.complete(v.claim("b"), `{}`)
		v.wantRun(run, "success", "null", "null")
	}

	// What is just inside the limits is kept, and later steps can use it.
	for name, output := range map[string]string{
		"nested":  nested(10_000),
		"numbers": many("1e131071", 100),
		"a pair":  `{"x": "\ud83d\ude00"}`,
		"twice":   `{"x": 1, "x": 2}`,
	} {
		run := v.run(steps(node("a", ""), node("b", `"with": {"has": "${steps.a.output.x != nil}"}`)))
		v.complete(v.claim("a"), output)
		wantJSON(t, name, v.stepInput(run, "b"), `{"with": {"has": true}}`)
		v.complete(v.claim("b"), `{}`)
	}

	// A server can be set to hold less than the engine can read.
	admin := testdb.Connect(t, v.cfg, v.cfg.AdminUser, v.cfg.AdminPassword)
	_, err := admin.Exec(t.Context(), `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET max_stack_depth = ''200kB''', current_database()); END $$`)
	v.ok(err)
	small := v.run(steps(node("a", "")))
	v.ok(v.e.Complete(t.Context(), dialer{v}, v.claim("a"), []byte(nested(10_000))))
	v.wantRun(small, "failed", "null", `{"code": "bad_output", "message": "the database cannot store the output: stack depth limit exceeded", "step": "a"}`)

	// In a run that is being cancelled the step ends too, and an output that comes late is dropped.
	run := v.run(steps(node("a", "")))
	a := v.claim("a")
	_, err = v.e.Cancel(t.Context(), v.conn, run, "wf_engine")
	v.ok(err)
	v.complete(a, `{"x": 1e200000}`)
	v.wantSteps(run, "a failed")
	v.wantRun(run, "canceled", "null", "null")
	for _, output := range []string{`{"x": 1e200000}`, nested(10_001)} {
		if err := v.e.Complete(t.Context(), v.conn, a, []byte(output)); !errors.Is(err, ErrNotYours) {
			t.Errorf("a late output: %v", err)
		}
	}
}

// dialer opens a connection for each transaction, so that the next one works after an error
// has closed one, as it does with a pool.
type dialer struct{ *env }

func (d dialer) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	return testdb.Engine(d.t, d.cfg).BeginTx(ctx, o)
}

// Only an output that Postgres refuses is a bad one. After any other error the worker can
// report the same output again, so the step must be left as it is.
func TestErrorsThatAreNotAboutTheOutput(t *testing.T) {
	v := newEnv(t)
	owner := testdb.Owner(t, v.cfg)
	for name, tc := range map[string]struct{ when, do, code string }{
		"the connection is lost":            {"success", `PERFORM pg_terminate_backend(pg_backend_pid());`, "57P01"},
		"Postgres has no memory left":       {"success", `RAISE EXCEPTION 'no' USING ERRCODE = '53200';`, "53200"},
		"what follows from the step failed": {"queued", `RAISE EXCEPTION 'no' USING ERRCODE = '22003';`, "22003"},
	} {
		run := v.run(steps(node("a", ""), node("b", "")))
		a := v.claim("a")
		_, err := owner.Exec(t.Context(), `CREATE FUNCTION break() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN `+tc.do+` RETURN NEW; END $$;
			CREATE TRIGGER break BEFORE UPDATE ON steps FOR EACH ROW WHEN (NEW.status = '`+tc.when+`') EXECUTE FUNCTION break()`)
		v.ok(err)
		err = v.e.Complete(t.Context(), dialer{v}, a, []byte(`{"x": 1}`))
		if pg, ok := errors.AsType[*pgconn.PgError](err); !ok || pg.Code != tc.code {
			t.Errorf("%s: %v", name, err)
		}
		v.wantSteps(run, "a running, b pending")
		_, err = owner.Exec(t.Context(), `DROP FUNCTION break() CASCADE`)
		v.ok(err)
		v.complete(a, `{"x": 1}`)
		v.complete(v.claim("b"), `{}`)
		v.wantRun(run, "success", "null", "null")
	}
}

// reaping runs a transaction as Reap does, but gives the test all of it.
func reaping(ctx context.Context, conn *pgx.Conn, f func(pgx.Tx) error) error {
	for retries := 0; ; retries++ {
		err := pgx.BeginFunc(ctx, conn, f)
		if err == nil || !strings.Contains(err.Error(), "40P01") || retries == mostRetries {
			return err
		}
	}
}

// Two reapers each take one of the last two steps of a cancelled run at the same moment.
// Whoever is second must see that nothing is running any more, or nobody ends the run.
func TestTwoReapersInACancelledRun(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"needs": []`), node("b", `"needs": []`)))
	v.claim("a")
	v.claim("b")
	_, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine")
	v.ok(err)

	// Both have taken their step before either follows it up. And neither commits before the
	// other has followed up its own, unless the other is waiting for a lock.
	var taken sync.WaitGroup
	taken.Add(2)
	var followed atomic.Int32
	done := make(chan error, 2)
	conns := [2]*pgx.Conn{testdb.Engine(t, v.cfg), testdb.Engine(t, v.cfg)}
	for i, path := range []string{"a", "b"} {
		conn, other, e := conns[i], conns[1-i].PgConn().PID(), New(v.e.nodes)
		go func() {
			var once sync.Once
			defer once.Do(taken.Done)
			done <- reaping(t.Context(), conn, func(tx pgx.Tx) error {
				// Only this step is silent, and only for this reaper.
				if _, err := tx.Exec(t.Context(), `UPDATE steps SET last_ping = now() - interval '1 hour' WHERE run_id = $1 AND path = $2`, run, path); err != nil {
					return err
				}
				lost, err := lostSteps(t.Context(), db.New(tx), time.Minute, DefaultRestarts)
				if err != nil {
					return err
				}
				if len(lost) != 1 || lost[0].Path != path {
					return fmt.Errorf("the reaper for %s took %v", path, lost)
				}
				once.Do(taken.Done)
				taken.Wait()
				if _, err := e.follow(t.Context(), db.New(tx), lost, terms{}); err != nil {
					return err
				}
				followed.Add(1)
				for waits := false; followed.Load() < 2 && !waits; time.Sleep(time.Millisecond) {
					if err := tx.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE pid = $1 AND NOT granted)`, other).Scan(&waits); err != nil {
						return err
					}
				}
				return nil
			})
		}()
	}
	for range 2 {
		v.ok(<-done)
	}
	v.wantSteps(run, "a canceled, b canceled")
	v.wantRun(run, "canceled", "null", "null")
}
