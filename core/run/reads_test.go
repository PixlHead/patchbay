package run

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// counted is a connection that counts what the database sends.
type counted struct {
	net.Conn
	received *atomic.Int64
}

func (c counted) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.received.Add(int64(n))
	return n, err
}

// An output can be 4 MiB, and a scope moves along each time one of its steps ends. So the
// database only sends an output when an expression that is evaluated names its step.
func TestOutputsAreReadOnlyWhenNamed(t *testing.T) {
	v := newEnv(t)
	received := new(atomic.Int64)
	cfg, err := pgx.ParseConfig(v.cfg.URL("wf_engine", v.cfg.EnginePassword, v.cfg.Database))
	v.ok(err)
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		return counted{c, received}, err
	}
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	v.ok(err)
	t.Cleanup(func() { conn.Close(context.Background()) })

	const size = 1 << 20
	large := `{"x": "` + strings.Repeat("a", size) + `"}`
	// complete says how often the large output came back while the run went on.
	complete := func(path, output string, times int64) {
		t.Helper()
		a := v.claim(path)
		before := received.Load()
		v.ok(v.e.Complete(t.Context(), conn, a, []byte(output)))
		if n := received.Load() - before; n/size != times || n%size > size/16 {
			t.Errorf("after %s the database sent %d bytes, want the output %d times", path, n, times)
		}
	}
	run := v.run(steps(
		node("big", ""),
		node("quiet", ""),
		node("other", `"with": {"x": "${steps.quiet.output.n}"}`),
		node("skipped", `"if": "${steps.other.status != 'success'}", "with": {"x": "${steps.big.output.x}"}`),
		node("between", ""),
		node("reads", `"if": "${steps.big.output.x != ''}", "with": {"n": "${len(steps.big.output.x)}", "m": "${len(steps.big.output.x)}"}`),
		node("last", ""),
	) + `, "output": "${steps.quiet.output.n}"`)
	complete("big", large, 0) // not even when it is stored
	complete("quiet", `{"n": 1}`, 0)
	complete("other", `{}`, 0)   // skipped names it in its with, but its if is false
	complete("between", `{}`, 1) // reads names it three times
	wantJSON(t, "reads", v.stepInput(run, "reads"), fmt.Sprintf(`{"with": {"n": %d, "m": %d}}`, size, size))
	complete("reads", `{}`, 0)
	complete("last", `{}`, 0)
	v.wantSteps(run, "big success, quiet success, other success, skipped skipped, between success, reads success, last success")
	v.wantRun(run, "success", "1", "null")

	// The same for the output of a run, and for on_failure.
	v.run(steps(node("big", ""), node("last", "")) + `, "output": "${len(steps.big.output.x)}"`)
	complete("big", large, 0)
	complete("last", `{}`, 1)
	run = v.run(steps(node("big", ""), node("breaks", "")) + onFailure(node("quiet", `"with": {"code": "${steps.breaks.error.code}"}`), node("reads", `"with": {"n": "${len(steps.big.output.x)}"}`)))
	complete("big", large, 0)
	a, before := v.claim("breaks"), received.Load()
	v.ok(v.e.Fail(t.Context(), conn, a, &sdk.Error{Code: "bad", Message: "no"}))
	if n := received.Load() - before; n > size/16 {
		t.Errorf("after a failure the database sent %d bytes", n)
	}
	wantJSON(t, "quiet", v.stepInput(run, "@on_failure/quiet"), `{"with": {"code": "bad"}}`)
	complete("@on_failure/quiet", `{}`, 1)
	complete("@on_failure/reads", `{}`, 0)
}

// A step that was read and then ends in the same transaction is read again. Saving refuses an
// expression that could read a step too early, so this calls the parts by themselves.
func TestAStepThatEndsAfterItWasRead(t *testing.T) {
	v := newEnv(t)
	v.run(steps(node("a", ""), node("b", ""), node("c", "")))
	var run, scope pgtype.UUID
	v.ok(v.conn.QueryRow(t.Context(), `SELECT run_id, id FROM scopes`).Scan(&run, &scope))
	v.ok(transact(t.Context(), v.conn, func(q *db.Queries) error {
		m, err := v.e.open(t.Context(), q, run, false)
		v.ok(err)
		locked, err := q.LockScope(t.Context(), scope)
		v.ok(err)
		s, err := m.loadScope(t.Context(), locked)
		v.ok(err)
		r, err := m.resolver(t.Context(), s)
		v.ok(err)
		const read = "${steps.b.status} ${steps.c.error.code}"
		see := func() (any, error) {
			v.ok(m.readSteps(t.Context(), s, read))
			return r.Value("with", read)
		}
		if got, err := see(); err == nil {
			t.Errorf("steps that have not ended: %v", got)
		}
		v.ok(m.skip(t.Context(), s, s.steps[1], "condition"))
		v.ok(m.failPending(t.Context(), s, s.steps[2], sdk.Fail("bad_params", "no")))
		if got, err := see(); err != nil || got != "skipped bad_params" {
			t.Errorf("after they have ended: %v, %v", got, err)
		}
		return nil
	}))
}

// byHand creates a run as Start does, but of any definition, and starts none of its steps:
// this version of the engine cannot open a container by itself yet.
func (v *env) byHand(body string) string {
	v.t.Helper()
	v.save("flow", body)
	id := newID()
	v.ok(transact(v.t.Context(), v.conn, func(q *db.Queries) error {
		w, err := q.GetWorkflow(v.t.Context(), "flow")
		v.ok(err)
		policy, err := currentPolicy(v.t.Context(), q)
		v.ok(err)
		_, err = q.CreateRun(v.t.Context(), db.CreateRunParams{ID: id, WorkflowID: "flow", VersionID: w.CurrentVersionID.Int64, PolicyVersionID: policy,
			Status: "running", Lane: "default", Priority: 50, Input: []byte(`{}`)})
		v.ok(err)
		m, err := v.e.open(v.t.Context(), q, id, false)
		v.ok(err)
		v.ok(m.openScope(v.t.Context(), pgtype.UUID{}, "", m.version.workflow.Steps))
		return m.work(v.t.Context())
	}))
	return id.String()
}

// openInside opens a scope of a container, though the container's turn has not come.
func (v *env) openInside(run, container, path, vars string) {
	v.t.Helper()
	var id, opener pgtype.UUID
	v.ok(id.Scan(run))
	v.ok(v.conn.QueryRow(v.t.Context(), `SELECT id FROM steps WHERE run_id = $1 AND path = $2`, id, container).Scan(&opener))
	v.ok(transact(v.t.Context(), v.conn, func(q *db.Queries) error {
		m, err := v.e.open(v.t.Context(), q, id, false)
		v.ok(err)
		_, err = q.StartContainer(v.t.Context(), db.StartContainerParams{ID: opener})
		v.ok(err)
		scope := db.CreateScopeParams{ID: newID(), RunID: id, ParentStepID: opener, Path: path}
		if vars != "" {
			scope.Vars = []byte(vars)
		}
		v.ok(q.CreateScope(v.t.Context(), scope))
		for _, s := range m.version.workflow.StepsOf(path) {
			v.ok(q.InsertStep(v.t.Context(), m.newStep(scope.ID, path, s)))
		}
		return m.work(v.t.Context(), scope.ID)
	}))
}

// What the expressions inside containers read: a step of the nearest scope that has one of
// that name, and the variables of all the scopes around. The steps called hold keep each
// scope open and each container pending until the test opens it.
func TestExpressionsInsideContainers(t *testing.T) {
	v := newEnv(t)
	hold := node("hold", `"needs": []`)
	loop := `{"id": "l", "type": "loop", "needs": ["d", "hold"], "max_iterations": 5, "steps": [
		` + node("e", `"retry": {"max_attempts": 3, "initial_delay": "1h", "max_delay": "1h", "backoff": "constant", "jitter": false}, "with": {
			"iteration": "${loop.iteration}", "index": "${index}", "disk": "${disk.name}", "a": "${steps.a.output.n}", "b": "${steps.b.output.n}", "d": "${steps.d.output.n}"}`) + `]}`
	choice := `{"id": "s", "type": "switch", "needs": ["b", "hold"], "cases": [{"id": "yes", "when": "${true}", "steps": [
		` + node("d", `"needs": [], "if": "${index == 2 && steps.x.status == 'success'}", "with": {"b": "${steps.b.output.n}"}`) + `, ` + hold + `, ` + loop + `]}]}`
	// The names b and hold are in several scopes.
	each := `{"id": "f", "type": "foreach", "needs": ["b", "hold"], "items": [1], "as": "disk", "steps": [
		` + node("x", `"needs": [], "with": {"a": "${steps.a.output.n}", "disk": "${disk}", "index": "${index}"}`) + `,
		` + node("b", `"needs": ["x"], "with": {"x": "${steps.x.output.n}"}`) + `, ` + hold + `, ` + choice + `]}`
	run := v.byHand(steps(node("a", `"needs": []`), node("b", `"needs": ["a"]`), hold, each))
	v.complete(v.claim("a"), `{"n": "a"}`)
	v.claim("hold")
	v.complete(v.claim("b"), `{"n": "b outside"}`)

	v.openInside(run, "f", "f[2]", `{"disk": {"name": "sda"}, "index": 2}`)
	wantJSON(t, "x", v.stepInput(run, "f[2]/x"), `{"with": {"a": "a", "disk": {"name": "sda"}, "index": 2}}`)
	v.complete(v.claim("f[2]/x"), `{"n": "x"}`)
	v.claim("f[2]/hold")
	wantJSON(t, "b", v.stepInput(run, "f[2]/b"), `{"with": {"x": "x"}}`)
	v.complete(v.claim("f[2]/b"), `{"n": "b inside"}`)

	v.openInside(run, "f[2]/s", "f[2]/s/yes", "")
	wantJSON(t, "d", v.stepInput(run, "f[2]/s/yes/d"), `{"with": {"b": "b inside"}}`)
	v.complete(v.claim("f[2]/s/yes/d"), `{"n": "d"}`)
	v.claim("f[2]/s/yes/hold")

	v.openInside(run, "f[2]/s/yes/l", "f[2]/s/yes/l[3]", `{"loop": {"iteration": 3}}`)
	wantJSON(t, "e", v.stepInput(run, "f[2]/s/yes/l[3]/e"), `{"with": {"iteration": 3, "index": 2, "disk": "sda", "a": "a", "b": "b inside", "d": "d"}}`)

	// The retry policy of a step is found by its path, at any depth.
	v.ok(v.e.Fail(t.Context(), v.conn, v.claim("f[2]/s/yes/l[3]/e"), &sdk.Error{Code: "busy", Retryable: true}))
	h := v.history(run)
	if last := h[len(h)-1]; last.Type != "step.requeued" || last.data["delay_ms"] != 3600000.0 {
		t.Errorf("%s %v", last.Type, last.data)
	}
}

// Inside a container of on_failure, the steps of the top scope come last.
func TestExpressionsInsideContainersOfOnFailure(t *testing.T) {
	v := newEnv(t)
	run := v.byHand(steps(node("a", ""), node("b", ""), node("breaks", "")) + onFailure(
		node("b", `"needs": []`), node("hold", `"needs": []`),
		`{"id": "f", "type": "foreach", "needs": ["b", "hold"], "items": [1], "as": "who", "steps": [`+
			node("tell", `"with": {"a": "${steps.a.output.n}", "b": "${steps.b.output.n}", "who": "${who}", "step": "${run.failed_step}", "code": "${run.error.code}"}`)+`]}`))
	v.complete(v.claim("a"), `{"n": "a"}`)
	v.complete(v.claim("b"), `{"n": "b of the top scope"}`)
	v.fail(v.claim("breaks"), "bad")
	v.complete(v.claim("@on_failure/b"), `{"n": "b of on_failure"}`)
	v.claim("@on_failure/hold")
	v.openInside(run, "@on_failure/f", "@on_failure/f[0]", `{"who": "ops", "index": 0}`)
	wantJSON(t, "tell", v.stepInput(run, "@on_failure/f[0]/tell"), `{"with": {"a": "a", "b": "b of on_failure", "who": "ops", "step": "breaks", "code": "bad"}}`)
}
