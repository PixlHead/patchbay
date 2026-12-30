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
	v.run(steps(node("a", ""), node("b", ""), node("c", ""), foreach("d", `"items": []`, node("x", ""))))
	var run, scope pgtype.UUID
	v.ok(v.conn.QueryRow(t.Context(), `SELECT run_id, id FROM scopes`).Scan(&run, &scope))
	v.ok(transact(t.Context(), v.conn, func(q *db.Queries) error {
		m, err := v.e.open(t.Context(), q, run, terms{})
		v.ok(err)
		locked, err := q.LockScope(t.Context(), scope)
		v.ok(err)
		s, err := m.loadScope(t.Context(), locked)
		v.ok(err)
		r, err := m.resolver(t.Context(), s)
		v.ok(err)
		const read = "${steps.b.status} ${steps.c.error.code} ${steps.d.status}"
		see := func() (any, error) {
			v.ok(m.readSteps(t.Context(), s, read))
			return r.Value("with", read)
		}
		if got, err := see(); err == nil {
			t.Errorf("steps that have not ended: %v", got)
		}
		v.ok(m.skip(t.Context(), s, s.steps[1], "condition"))
		v.ok(m.failPending(t.Context(), s, s.steps[2], sdk.Fail("bad_params", "no")))
		v.ok(m.begin(t.Context(), s, s.steps[3]))
		if got, err := see(); err != nil || got != "skipped bad_params success" {
			t.Errorf("after they have ended: %v, %v", got, err)
		}
		return nil
	}))
}

// What the expressions inside containers read: a step of the nearest scope that has one of
// that name, and the variables of all the scopes around.
func TestExpressionsInsideContainers(t *testing.T) {
	v := newEnv(t)
	inner := loop("l", `"max_iterations": 5, "until": "${steps.e.output.stop && loop.iteration == 1 && index == 2 && steps.b.output.n == 'b inside'}"`,
		node("e", `"retry": {"max_attempts": 3, "initial_delay": "1h", "max_delay": "1h", "backoff": "constant", "jitter": false}, "with": {
			"iteration": "${loop.iteration}", "index": "${index}", "disk": "${disk.name}", "a": "${steps.a.output.n}", "b": "${steps.b.output.n}", "d": "${steps.d.output.n}"}`))
	// The name b is in several scopes.
	run := v.run(steps(node("a", ""), node("b", ""), foreach("f", `"items": "${[{'name': 'x'}, {'name': 'y'}, {'name': 'sda'}]}", "as": "disk"`,
		node("x", `"if": "${index == 2}", "with": {"a": "${steps.a.output.n}", "outside": "${disk}", "index": "${index}"}`),
		node("b", `"if": "${index == 2}", "with": {"x": "${steps.x.output.n}"}`),
		choice("s", "", when("yes", "index == 2 && steps.x.status == 'success'", node("d", `"with": {"b": "${steps.b.output.n}"}`), inner)))))
	v.complete(v.claim("a"), `{"n": "a"}`)
	v.complete(v.claim("b"), `{"n": "b outside"}`)

	wantJSON(t, "x", v.stepInput(run, "f[2]/x"), `{"with": {"a": "a", "outside": {"name": "sda"}, "index": 2}}`)
	v.complete(v.claim("f[2]/x"), `{"n": "x"}`)
	wantJSON(t, "b", v.stepInput(run, "f[2]/b"), `{"with": {"x": "x"}}`)
	v.complete(v.claim("f[2]/b"), `{"n": "b inside"}`)
	wantJSON(t, "d", v.stepInput(run, "f[2]/s/yes/d"), `{"with": {"b": "b inside"}}`)
	v.complete(v.claim("f[2]/s/yes/d"), `{"n": "d"}`)
	v.complete(v.claim("f[2]/s/yes/l[0]/e"), `{"stop": true}`)
	wantJSON(t, "e", v.stepInput(run, "f[2]/s/yes/l[1]/e"), `{"with": {"iteration": 1, "index": 2, "disk": "sda", "a": "a", "b": "b inside", "d": "d"}}`)

	// The retry policy of a step is found by its path, at any depth.
	v.ok(v.e.Fail(t.Context(), v.conn, v.claim("f[2]/s/yes/l[1]/e"), &sdk.Error{Code: "busy", Retryable: true}))
	h := v.history(run)
	if last := h[len(h)-1]; last.Type != "step.requeued" || last.data["delay_ms"] != 3600000.0 {
		t.Errorf("%s %v", last.Type, last.data)
	}
	_, err := v.conn.Exec(t.Context(), `UPDATE steps SET run_at = now() WHERE status = 'queued'`)
	v.ok(err)
	v.complete(v.claim("f[2]/s/yes/l[1]/e"), `{"stop": true, "n": 1}`)
	v.wantRun(run, "success", "null", "null")
	wantJSON(t, "f", v.stepOutput(run, "f"), `[null, null, {"stop": true, "n": 1}]`)
}

// Inside a container of on_failure, the steps of the top scope come last.
func TestExpressionsInsideContainersOfOnFailure(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""), node("b", ""), node("breaks", "")) + onFailure(node("b", ""), foreach("f", `"items": ["ops"], "as": "who"`,
		node("tell", `"with": {"a": "${steps.a.output.n}", "b": "${steps.b.output.n}", "who": "${who}", "step": "${run.failed_step}", "code": "${run.error.code}"}`))))
	v.complete(v.claim("a"), `{"n": "a"}`)
	v.complete(v.claim("b"), `{"n": "b of the top scope"}`)
	v.fail(v.claim("breaks"), "bad")
	v.complete(v.claim("@on_failure/b"), `{"n": "b of on_failure"}`)
	wantJSON(t, "tell", v.stepInput(run, "@on_failure/f[0]/tell"), `{"with": {"a": "a", "b": "b of on_failure", "who": "ops", "step": "breaks", "code": "bad"}}`)
}
