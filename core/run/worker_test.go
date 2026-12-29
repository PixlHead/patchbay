package run

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/sdk"
)

func TestDelay(t *testing.T) {
	second := definition.Duration(time.Second)
	policy := func(backoff string, jitter bool) *definition.Retry {
		return &definition.Retry{Backoff: backoff, InitialDelay: 2 * second, MaxDelay: 10 * second, Factor: 1.5, Jitter: &jitter}
	}
	for _, tc := range []struct {
		name    string
		retry   *definition.Retry
		earlier int
		chance  float64
		want    time.Duration
	}{
		{"the first", policy("exponential", false), 0, 0.3, 2 * time.Second},
		{"the second", policy("exponential", false), 1, 0.3, 3 * time.Second},
		{"the third", policy("exponential", false), 2, 0.3, 4500 * time.Millisecond},
		{"at most max_delay", policy("exponential", false), 5, 0.3, 10 * time.Second},
		{"far too many", policy("exponential", false), 100_000, 0.3, 10 * time.Second},
		{"constant", policy("constant", false), 5, 0.3, 2 * time.Second},
		{"the least jitter", policy("constant", true), 0, 0, time.Second},
		{"some jitter", policy("constant", true), 0, 0.5, 1500 * time.Millisecond},
		{"the most jitter", policy("constant", true), 0, 1, 2 * time.Second},
		{"jitter after max_delay", policy("exponential", true), 50, 0.5, 7500 * time.Millisecond},
	} {
		if got := delay(tc.retry, tc.earlier, tc.chance); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The delay comes from the step's own policy, or else from the workflow's. Attempts that
// were lost with their worker do not count.
func TestDelayFromTheDefinition(t *testing.T) {
	const exact = `"backoff": "exponential", "factor": 3, "jitter": false`
	v := newEnv(t)
	run := v.run(`"defaults": {"retry": {"max_attempts": 9, "initial_delay": "1m", ` + exact + `}}, ` +
		steps(node("own", `"needs": [], "on_error": "continue", "retry": {"max_attempts": 9, "initial_delay": "1h", "max_delay": "1d", `+exact+`}`),
			node("default", `"needs": []`)) +
		onFailure(node("own", `"retry": {"max_attempts": 2, "initial_delay": "1s", `+exact+`}`)))
	fail := func(path string, want time.Duration, retryable bool) {
		t.Helper()
		v.ok(v.e.Fail(t.Context(), v.conn, v.claim(path), &sdk.Error{Code: "busy", Message: "no", Retryable: retryable}))
		if !retryable {
			return
		}
		h := v.history(run)
		if last := h[len(h)-1]; last.Type != "step.requeued" || last.data["delay_ms"] != float64(want.Milliseconds()) {
			t.Errorf("%s: %s %v, want a delay of %v", path, last.Type, last.data, want)
		}
		if got := v.one(`SELECT extract(epoch FROM run_at - now())::int::text FROM steps WHERE run_id = $1 AND path = $2 AND status = 'queued'`, run, path); got == "0" {
			t.Errorf("%s can be claimed at once", path)
		}
		_, err := v.conn.Exec(t.Context(), `UPDATE steps SET run_at = now() - interval '1 hour' WHERE run_id = $1 AND path = $2`, run, path)
		v.ok(err)
	}
	fail("own", time.Hour, true)
	fail("own", 3*time.Hour, true)
	v.reap(v.claim("own"))
	_, err := v.conn.Exec(t.Context(), `UPDATE steps SET run_at = now() - interval '1 hour' WHERE run_id = $1 AND path = 'own'`, run)
	v.ok(err)
	fail("own", 9*time.Hour, true)
	fail("own", 0, false)
	fail("default", time.Minute, true)
	fail("default", 0, false)
	fail("@on_failure/own", time.Second, true)
}

// A step of a lane that the worker does not serve stays where it is.
func TestClaim(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"timeout": "90s", "with": {"n": 1}`)))
	if c, err := Claim(t.Context(), v.conn, "w1", []string{"timed"}); c != nil || err != nil {
		t.Fatalf("claimed %v, %v", c, err)
	}
	c, err := Claim(t.Context(), v.conn, "w1", []string{"timed", "default"})
	v.ok(err)
	if c.Path != "a" || c.Node != "t.safe" || c.Number != 1 || c.Worker != "w1" || c.Timeout != 90*time.Second || c.Key() != run+"/a" {
		t.Errorf("claimed %+v with the key %s", c, c.Key())
	}
	params, names, err := c.Call()
	if err != nil || len(names) != 0 {
		t.Errorf("credentials %v, error %v", names, err)
	}
	wantJSON(t, "the parameters", string(params), `{"n": 1}`)
}

func TestWorkerEvents(t *testing.T) {
	v := newEnv(t)
	w := Worker{ID: "w1", Hostname: "box", PID: 7, Version: "v1", Lanes: []string{"default", "timed"}}
	v.ok(WorkerStarted(t.Context(), v.conn, w))
	row := `SELECT concat_ws(' ', id, hostname, pid, engine_version, lanes, stopped_at IS NOT NULL) FROM workers`
	if got, want := v.one(row), "w1 box 7 v1 {default,timed} f"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	v.ok(WorkerStopped(t.Context(), v.conn, w))
	if got, want := v.one(row), "w1 box 7 v1 {default,timed} t"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	const says = `{"hostname": "box", "pid": 7, "lanes": ["default", "timed"], "version": "v1"}`
	wantJSON(t, "the events", v.one(`SELECT jsonb_agg(jsonb_build_array(type, actor_type, actor_id, run_id, data) ORDER BY id)::text FROM events`),
		`[["worker.started", "worker", "w1", null, `+says+`], ["worker.stopped", "worker", "w1", null, `+says+`]]`)
}

// A message of any size could keep a step from ever ending: Postgres refuses it at some point.
func TestLongMessages(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", "")) + onFailure(node("tell", `"with": {"message": "${run.error.message}"}`)))
	v.ok(v.e.Fail(t.Context(), v.conn, v.claim("a"), &sdk.Error{Code: "bad", Message: strings.Repeat("é\x00", 20<<20)}))
	v.claim("@on_failure/tell")
	var stored struct{ With, Error struct{ Message string } }
	v.ok(json.Unmarshal([]byte(v.stepInput(run, "@on_failure/tell")), &stored))
	v.ok(json.Unmarshal([]byte(`{"error": `+v.stepError(run, "a")+`}`), &stored))
	if m := stored.Error.Message; !strings.HasPrefix(m, "é\uFFFDé") || !strings.HasSuffix(m, " [cut]") || len(m) > 2*longestMessage || m != stored.With.Message {
		t.Errorf("the message has %d bytes, and on_failure got %d", len(m), len(stored.With.Message))
	}
}
