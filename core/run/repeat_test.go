package run

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5/pgtype"
)

// This file has the tests of foreach and loop. First the sequences in the section "Events" of
// docs/design/m4-containers.md.

func TestEventsOfAForeach(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": ["a", "b", "c"], "concurrency": 2`, node("x", `"with": {"item": "${item}"}`))))
	first, second := v.claim("f[0]/x"), v.claim("f[1]/x")
	v.idle()
	v.complete(second, `{"n": 1}`)
	third := v.claim("f[2]/x")
	v.complete(first, `{"n": 0}`)
	v.complete(third, `{"n": 2}`)
	v.wantTrace(run, `run.created, scope.opened, step.waiting f (children), scope.opened f[0], scope.opened f[1], step.queued f[0]/x,
		step.queued f[1]/x, step.claimed f[0]/x, step.claimed f[1]/x, step.succeeded f[1]/x,
		scope.succeeded f[1], scope.opened f[2], step.queued f[2]/x, step.claimed f[2]/x,
		step.succeeded f[0]/x, scope.succeeded f[0], step.succeeded f[2]/x, scope.succeeded f[2],
		step.succeeded f, scope.succeeded, run.succeeded`)
	wantJSON(t, "f", v.stepOutput(run, "f"), `[{"n": 0}, {"n": 1}, {"n": 2}]`)
}

func TestEventsOfAFailedItem(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": [1, 2, 3, 4], "concurrency": 3`, node("x", ""), node("y", "")), node("z", "")))
	running := v.claim("f[0]/x")
	v.fail(v.claim("f[1]/x"), "busy")
	v.wantRun(run, "running", "null", "null")
	v.idle()
	v.complete(running, `{}`)
	v.wantTrace(run, `run.created, scope.opened, step.waiting f (children), scope.opened f[0], scope.opened f[1], scope.opened f[2],
		step.queued f[0]/x, step.queued f[1]/x, step.queued f[2]/x, step.claimed f[0]/x,
		step.claimed f[1]/x, step.failed f[1]/x (busy), step.skipped f[1]/y (scope_failed),
		scope.failed f[1], step.failed f (busy), step.skipped f[0]/y (scope_closed),
		step.skipped f[2]/x (scope_closed), step.skipped f[2]/y (scope_closed), scope.canceled f[0],
		scope.canceled f[2], step.skipped z (scope_failed), step.succeeded f[0]/x, scope.failed, run.failed (busy)`)
	v.wantRun(run, "failed", "null", `{"code": "busy", "message": "busy happened", "step": "f[1]/x"}`)
	wantJSON(t, "f", v.stepError(run, "f"), `{"code": "busy", "message": "busy happened", "retryable": false, "step": "f[1]/x"}`)
	v.idle()
}

func TestEventsOfAFailedItemThatIsAllowed(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": [1, 2, 3], "on_item_error": "continue"`, node("x", ""))))
	v.complete(v.claim("f[0]/x"), `{"n": 0}`)
	v.fail(v.claim("f[1]/x"), "busy")
	v.complete(v.claim("f[2]/x"), `{"n": 2}`)
	v.wantTrace(run, `run.created, scope.opened, step.waiting f (children), scope.opened f[0], step.queued f[0]/x, step.claimed f[0]/x,
		step.succeeded f[0]/x, scope.succeeded f[0], scope.opened f[1], step.queued f[1]/x,
		step.claimed f[1]/x, step.failed f[1]/x (busy), scope.failed f[1], scope.opened f[2],
		step.queued f[2]/x, step.claimed f[2]/x, step.succeeded f[2]/x, scope.succeeded f[2],
		step.succeeded f, scope.succeeded, run.succeeded`)
	wantJSON(t, "f", v.stepOutput(run, "f"), `[{"n": 0}, null, {"n": 2}]`)
	if got := v.one(`SELECT concat_ws(' ', expected_children, done_children, failed_children) FROM steps WHERE run_id = $1 AND path = 'f'`, run); got != "3 3 1" {
		t.Errorf("the scopes it counted: %s", got)
	}
}

func TestEventsOfALoop(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(loop("l", `"max_iterations": 5, "delay": "1h", "until": "${steps.x.output.ok}"`, node("x", ""))))
	v.complete(v.claim("l[0]/x"), `{"ok": false}`)
	v.idle()
	if got := v.clock(); got != nil {
		t.Errorf("before the delay is over: %v", got)
	}
	if got := v.one(`SELECT (run_at - started_at BETWEEN '1 hour' AND '61 minutes')::text FROM steps WHERE run_id = $1 AND path = 'l'`, run); got != "true" {
		t.Error("the delay is not an hour")
	}
	v.wake(run, "l")
	v.complete(v.claim("l[1]/x"), `{"ok": true}`)
	v.wantTrace(run, `run.created, scope.opened, step.waiting l (children), scope.opened l[0], step.queued l[0]/x, step.claimed l[0]/x,
		step.succeeded l[0]/x, scope.succeeded l[0], step.waiting l (timer), step.waiting l (children),
		scope.opened l[1], step.queued l[1]/x, step.claimed l[1]/x, step.succeeded l[1]/x,
		scope.succeeded l[1], step.succeeded l, scope.succeeded, run.succeeded`)
	wantJSON(t, "l", v.stepOutput(run, "l"), `{"ok": true}`)
}

func TestEventsOfALoopThatRunsOut(t *testing.T) {
	v := newEnv(t)
	const failure = `{"code": "exhausted", "message": "until was still false after max_iterations, which is 3", `
	for more, want := range map[string]string{
		"": `scope.succeeded l[2], step.failed l (exhausted), step.skipped b (scope_failed), scope.failed, run.failed (exhausted)`,
		`, "on_exhausted": "continue"`: `scope.succeeded l[2], step.failed l (exhausted), step.queued b, step.claimed b,
			step.succeeded b, scope.succeeded, run.succeeded`,
		`, "on_error": "continue"`: `scope.succeeded l[2], step.failed l (exhausted), step.queued b, step.claimed b,
			step.succeeded b, scope.succeeded, run.succeeded`,
	} {
		run := v.run(steps(loop("l", `"max_iterations": 3, "until": "${steps.x.output.n > 2}"`+more, node("x", "")),
			node("b", `"with": {"ok": "${steps.l.status == 'success'}", "last": "${steps.l.output.n}", "why": "${steps.l.error.code}"}`)))
		for i := range 3 {
			v.complete(v.claim(fmt.Sprintf("l[%d]/x", i)), fmt.Sprintf(`{"n": %d}`, i))
		}
		if more == "" {
			v.wantRun(run, "failed", "null", failure+`"step": "l"}`)
		} else {
			wantJSON(t, "b", v.stepInput(run, "b"), `{"with": {"ok": false, "last": 2, "why": "exhausted"}}`)
			v.complete(v.claim("b"), `{}`)
			v.wantRun(run, "success", "null", "null")
		}
		v.wantTrace(run, want)
		wantJSON(t, "the error", v.stepError(run, "l"), failure+`"retryable": false}`)
		wantJSON(t, "the output", v.stepOutput(run, "l"), `{"n": 2}`)
	}
	v.idle()
}

func TestEventsOfAFailureBesideAForeach(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("a", `"needs": [], "items": [1, 2], "concurrency": 2`, node("x", ""), node("y", "")), node("n", `"needs": []`), wait("w", `"needs": [], "for": "1h"`)))
	n, x := v.claim("n"), v.claim("a[0]/x")
	v.fail(n, "busy")
	v.complete(x, `{}`)
	v.wantTrace(run, `step.failed n (busy), step.canceled a (scope_failed), step.skipped a[0]/y (scope_closed),
		step.skipped a[1]/x (scope_closed), step.skipped a[1]/y (scope_closed), scope.canceled a[0],
		scope.canceled a[1], step.canceled w (scope_failed), step.succeeded a[0]/x, scope.failed, run.failed (busy)`)
	v.idle()
}

func TestEventsOfATimeLimitOfAForeach(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("a", `"items": [1, 2], "concurrency": 2, "timeout": "5m", "on_error": "continue"`, node("x", ""), node("y", "")), node("b", "")))
	x := v.claim("a[0]/x")
	v.late(run, "a")
	v.idle() // b waits until nothing runs inside a
	v.complete(x, `{}`)
	v.complete(v.claim("b"), `{}`)
	v.wantTrace(run, `step.failed a (timeout), step.skipped a[0]/y (scope_closed), step.skipped a[1]/x (scope_closed),
		step.skipped a[1]/y (scope_closed), scope.canceled a[0], scope.canceled a[1],
		step.succeeded a[0]/x, step.queued b, step.claimed b, step.succeeded b, scope.succeeded, run.succeeded`)
}

// deep is a switch in a loop in a foreach.
func deep(more string) string {
	return foreach("a", `"items": [1, 2], "concurrency": 2`+more, loop("b", `"max_iterations": 2`, choice("c", "", when("yes", "true", node("d", "")))))
}

func TestEventsOfAFailureThreeDeepInAForeach(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(deep(""), node("z", "")))
	beside := v.claim("a[0]/b[0]/c/yes/d")
	v.fail(v.claim("a[1]/b[0]/c/yes/d"), "busy")
	v.complete(beside, `{}`)
	v.wantTrace(run, `step.failed a[1]/b[0]/c/yes/d (busy), scope.failed a[1]/b[0]/c/yes, step.failed a[1]/b[0]/c (busy),
		scope.failed a[1]/b[0], step.failed a[1]/b (busy), scope.failed a[1], step.failed a (busy),
		step.canceled a[0]/b (scope_closed), step.canceled a[0]/b[0]/c (scope_closed), scope.canceled a[0],
		scope.canceled a[0]/b[0], scope.canceled a[0]/b[0]/c/yes, step.skipped z (scope_failed),
		step.succeeded a[0]/b[0]/c/yes/d, scope.failed, run.failed (busy)`)
	v.wantRun(run, "failed", "null", `{"code": "busy", "message": "busy happened", "step": "a[1]/b[0]/c/yes/d"}`)
	v.idle()
}

// Three deep and everything goes well. The paths are those that 001_init.sql describes.
func TestThreeDeep(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(deep(""), node("z", `"with": {"a": "${steps.a.output}"}`)))
	for _, path := range []string{"a[0]/b[0]/c/yes/d", "a[1]/b[0]/c/yes/d", "a[0]/b[1]/c/yes/d", "a[1]/b[1]/c/yes/d"} {
		v.complete(v.claim(path), `{"was": "`+path+`"}`)
	}
	wantJSON(t, "z", v.stepInput(run, "z"), `{"with": {"a": [{"was": "a[0]/b[1]/c/yes/d"}, {"was": "a[1]/b[1]/c/yes/d"}]}}`)
	v.complete(v.claim("z"), `{}`)
	v.wantRun(run, "success", "null", "null")
	if got, want := v.one(`SELECT string_agg(path, ' ' ORDER BY path) FROM scopes WHERE run_id = $1`, run),
		" a[0] a[0]/b[0] a[0]/b[0]/c/yes a[0]/b[1] a[0]/b[1]/c/yes a[1] a[1]/b[0] a[1]/b[0]/c/yes a[1]/b[1] a[1]/b[1]/c/yes"; got != want {
		t.Errorf("the scopes are %q, want %q", got, want)
	}
}

func TestEventsOfACancelInAForeach(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("a", `"items": [1, 2], "concurrency": 2`, node("x", ""), node("y", "")), node("b", "")))
	x := v.claim("a[0]/x")
	_, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine")
	v.ok(err)
	v.ok(v.e.Canceled(t.Context(), v.conn, x))
	v.wantTrace(run, `run.cancel_requested, step.canceled a, step.canceled a[0]/y, step.canceled a[1]/x,
		step.canceled a[1]/y, step.canceled b, scope.canceled, scope.canceled a[0], scope.canceled a[1],
		step.canceled a[0]/x, run.canceled`)
}

// What the events say besides, for a foreach that starts and a loop in its delay.
func TestWhatEventsOfRepetitionsSay(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": [7, 8]`, node("x", "")), loop("l", `"max_iterations": 2, "delay": "1h"`, node("x", ""))))
	for _, path := range []string{"f[0]/x", "f[1]/x", "l[0]/x"} {
		v.complete(v.claim(path), `{}`)
	}
	var got []string
	for _, h := range v.history(run) {
		if h.Type == "step.waiting" {
			b, _ := json.Marshal(h.data)
			got = append(got, string(b))
		}
	}
	until := v.one(`SELECT to_char(run_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US') FROM steps WHERE run_id = $1 AND path = 'l'`, run)
	until = strings.TrimRight(strings.TrimRight(until, "0"), ".") + "Z"
	want := []string{`{"for":"children","items":2,"path":"f"}`, `{"for":"children","path":"l"}`, `{"for":"timer","path":"l","until":"` + until + `"}`}
	if !slices.Equal(got, want) {
		t.Errorf("got %s, want %s", got, want)
	}
	if n := v.one(`SELECT count(*)::text FROM events e JOIN steps s ON s.id = e.step_id WHERE s.scope_id <> e.scope_id OR s.path <> e.data->>'path'`); n != "0" {
		t.Errorf("%s events name another scope or path than that of their step", n)
	}
}

// What a foreach takes as its items, and what its steps then read.
func TestItems(t *testing.T) {
	v := newEnv(t)
	for name, tc := range map[string]struct {
		items string
		want  []string // each item
	}{
		"a literal list":           {`[1.5, "b", null, {"c": [true]}, [], 9007199254740993, "<&>\\"]`, []string{`1.5`, `"b"`, `null`, `{"c": [true]}`, `[]`, `9007199254740993`, `"<&>\\"`}},
		"expressions in a list":    {`["${input.n}", {"n": "${input.n + 1}"}, "no ${input.n}"]`, []string{`4`, `{"n": 5}`, `"no 4"`}},
		"an expression":            {`"${input.hosts}"`, []string{`"h1"`, `"h2"`}},
		"numbers from a range":     {`"${3..5}"`, []string{`3`, `4`, `5`}},
		"a list made for the step": {`"${map(input.hosts, { {'host': #} })}"`, []string{`{"host": "h1"}`, `{"host": "h2"}`}},
	} {
		v.save("flow", steps(foreach("f", `"items": `+tc.items+`, "as": "it", "concurrency": 100`, node("x", `"with": {"it": "${it}", "index": "${index}"}`))))
		run := v.start("flow", `{"n": 4, "hosts": ["h1", "h2"]}`)
		if got := v.one(`SELECT count(*)::text FROM scopes WHERE run_id = $1`, run); got != fmt.Sprint(1+len(tc.want)) {
			t.Errorf("%s: %s scopes", name, got)
		}
		for i, item := range tc.want {
			path := fmt.Sprintf("f[%d]/x", i)
			// As text, because a digit must not be lost.
			if got := v.one(`SELECT (input->'with'->'it')::text FROM steps WHERE run_id = $1 AND path = $2`, run, path); got != item {
				t.Errorf("%s: item %d is %s, want %s", name, i, got, item)
			}
			if got := v.one(`SELECT input->'with'->>'index' FROM steps WHERE run_id = $1 AND path = $2`, run, path); got != fmt.Sprint(i) {
				t.Errorf("%s: the index of item %d is %s", name, i, got)
			}
			v.complete(v.claim(path), `{}`)
		}
		v.wantRun(run, "success", "null", "null")
	}
}

// No items are a success, whatever comes after or beside.
func TestNoItems(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": "${[]}"`, node("x", "")), node("b", `"with": {"f": "${steps.f.output}", "status": "${steps.f.status}"}`)))
	wantJSON(t, "b", v.stepInput(run, "b"), `{"with": {"f": [], "status": "success"}}`)
	v.complete(v.claim("b"), `{}`)
	v.wantTrace(run, `run.created, scope.opened, step.waiting f (children), step.succeeded f, step.queued b, step.claimed b, step.succeeded b, scope.succeeded, run.succeeded`)
	run = v.run(steps(foreach("f", `"items": []`, node("x", "")), node("n", `"needs": [], "with": {"x": "${1 / 0}"}`)))
	v.wantTrace(run, `run.created, scope.opened, step.waiting f (children), step.succeeded f, step.failed n (bad_expression), scope.failed, run.failed (bad_expression)`)
}

// What is wrong with the items fails the step before anything opens.
func TestWrongItems(t *testing.T) {
	v := newEnv(t)
	const most = `count(1..800000, # % 7 == 3 && # % 5 == 2 && # > 5 || # < 9)`
	for _, tc := range []struct{ more, code, message string }{
		{`"items": "${input.nope}"`, "bad_expression", "items: must give a list, not null, in ${input.nope}"},
		{`"items": "${input}"`, "bad_expression", "items: must give a list, not an object, in ${input}"},
		{`"items": "${input.text}"`, "bad_expression", "items: must give a list, not a text, in ${input.text}"},
		{`"items": "${input.n}"`, "bad_expression", "items: must give a list, not a number, in ${input.n}"},
		{`"items": "${input.yes}"`, "bad_expression", "items: must give a list, not true or false, in ${input.yes}"},
		{`"items": ["${1 / 0}"]`, "bad_expression", "items[0]: gives a number that is not finite, such as a division by zero, in ${1 / 0}"},
		// All of them share one limit, also with the if.
		{`"if": "${` + most + ` != 5}", "items": ["${` + most + `}"]`, "bad_expression", "items[0]: takes too much work, in ${" + most + "}"},
		{`"items": [1, 2, 3, 4], "max_items": 3`, "too_many_items", "the list has 4 items, and max_items is 3"},
		{`"items": "${1..1001}"`, "too_many_items", "the list has 1001 items, and max_items is 1000"},
	} {
		v.save("flow", steps(foreach("f", tc.more, node("x", "")), node("b", "")))
		run := v.start("flow", `{"n": 3, "text": "a", "yes": true}`)
		v.wantTrace(run, "run.created, scope.opened, step.failed f ("+tc.code+"), step.skipped b (scope_failed), scope.failed, run.failed ("+tc.code+")")
		message, _ := json.Marshal(tc.message)
		v.wantRun(run, "failed", "null", fmt.Sprintf(`{"code": %q, "message": %s, "step": "f"}`, tc.code, message))
	}
	run := v.run(steps(foreach("f", `"items": [1, 2, 3], "max_items": 3`, node("x", ""))))
	v.claim("f[0]/x")
	v.wantRun(run, "running", "null", "null")
}

// The output of a foreach is one entry for each item, that of the last step in the list.
func TestOutputOfAForeach(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": "${0..11}", "concurrency": 12, "on_item_error": "continue"`, node("x", `"needs": []`), node("y", `"needs": [], "if": "${item != 3}"`))) + `, "output": "${steps.f.output}"`)
	var steps []Attempt
	for {
		a, path, err := claim(t.Context(), v.conn, "w1")
		v.ok(err)
		if path == "" {
			break
		}
		steps = append(steps, a)
	}
	slices.Reverse(steps) // the outputs are in the order of the items all the same
	for _, a := range steps {
		if a.Path == "f[5]/y" {
			v.fail(a, "bad")
		} else {
			v.complete(a, `{"was": "`+a.Path+`"}`)
		}
	}
	var want []string
	for i := range 12 {
		if i == 3 || i == 5 { // skipped, and failed
			want = append(want, "null")
			continue
		}
		want = append(want, fmt.Sprintf(`{"was": "f[%d]/y"}`, i))
	}
	v.wantRun(run, "success", "["+strings.Join(want, ", ")+"]", "null")

	// Also if every item has failed.
	run = v.run(`"steps": [` + foreach("f", `"items": [1, 2], "on_item_error": "continue"`, node("x", "")) + `], "output": "${steps.f.output}"`)
	v.fail(v.claim("f[0]/x"), "bad")
	v.fail(v.claim("f[1]/x"), "bad")
	v.wantRun(run, "success", "[null, null]", "null")
}

// All outputs together may have as many bytes as one.
func TestLargeOutputOfAForeach(t *testing.T) {
	v := newEnv(t)
	half := func(more int) string { return `{"x": "` + strings.Repeat("a", 2<<20-9+more) + `"}` } // as Postgres writes it
	for more, want := range map[int]string{
		0: "null",
		1: `{"code": "bad_output", "message": "the outputs of the items have 4194305 bytes together, and the limit is 4194304", "retryable": false}`,
	} {
		run := v.run(steps(foreach("f", `"items": [1, 2]`, node("x", "")), node("b", "")))
		v.complete(v.claim("f[0]/x"), half(0))
		v.complete(v.claim("f[1]/x"), half(more))
		wantJSON(t, "the error", v.stepError(run, "f"), want)
		if more == 0 {
			v.complete(v.claim("b"), `{}`)
			if got := v.one(`SELECT octet_length(output::text)::text FROM steps WHERE run_id = $1 AND path = 'f'`, run); got != fmt.Sprint(4<<20+4) {
				t.Errorf("the output has %s bytes", got)
			}
		} else {
			v.wantTrace(run, `scope.succeeded f[1], step.failed f (bad_output), step.skipped b (scope_failed), scope.failed, run.failed (bad_output)`)
		}
	}
}

// The engine reads 10,000 lists inside each other, and the output of a foreach has one more
// than that of its item. A run whose steps cannot be read could never go on.
func TestOutputOfAForeachThatIsTooDeep(t *testing.T) {
	v := newEnv(t)
	nested := func(n int) string { return `{"x": ` + strings.Repeat("[", n) + strings.Repeat("]", n) + `}` }
	for _, tc := range []struct {
		depth int
		code  string
	}{{9998, "null"}, {9999, "bad_output"}} {
		run := v.run(steps(foreach("f", `"items": [1], "on_error": "continue"`, node("x", "")), node("b", `"with": {"n": "${len(steps.f.output ?? [])}"}`)))
		v.complete(v.claim("f[0]/x"), nested(tc.depth))
		if got := v.one(`SELECT error->>'code' FROM steps WHERE run_id = $1 AND path = 'f'`, run); got != tc.code {
			t.Errorf("%d deep: %s, want %s", tc.depth, got, tc.code)
		}
		v.complete(v.claim("b"), `{}`)
		v.wantRun(run, "success", "null", "null")
	}
}

// Never more than concurrency at once, and always as many as that while there are items.
func TestConcurrency(t *testing.T) {
	v := newEnv(t)
	for _, tc := range []struct{ concurrency, items int }{{1, 4}, {3, 10}, {5, 5}, {20, 7}} {
		run := v.run(steps(foreach("f", fmt.Sprintf(`"items": "${1..%d}", "concurrency": %d`, tc.items, tc.concurrency), node("x", ""))))
		for left := tc.items; left > 0; left-- {
			if got := v.one(`SELECT count(*)::text FROM scopes WHERE run_id = $1 AND status = 'running' AND path <> ''`, run); got != fmt.Sprint(min(left, tc.concurrency)) {
				t.Errorf("%d items, concurrency %d: %s are open, with %d left", tc.items, tc.concurrency, got, left)
			}
			a, _, err := claim(t.Context(), v.conn, "w1")
			v.ok(err)
			v.complete(a, `{}`)
		}
		v.wantRun(run, "success", "null", "null")
	}
}

func TestLoop(t *testing.T) {
	v := newEnv(t)
	last := node("last", `"with": {"l": "${steps.l.output}", "status": "${steps.l.status}"}`)
	play := func(run string, iterations int) {
		t.Helper()
		for i := range iterations {
			v.complete(v.claim(fmt.Sprintf("l[%d]/x", i)), fmt.Sprintf(`{"n": %d}`, i))
		}
		wantJSON(t, "last", v.stepInput(run, "last"), fmt.Sprintf(`{"with": {"l": {"n": %d}, "status": "success"}}`, iterations-1))
		v.complete(v.claim("last"), `{}`)
		v.wantRun(run, "success", "null", "null")
	}
	// Without a delay the next iteration follows in the same transaction.
	play(v.run(steps(loop("l", `"max_iterations": 9, "until": "${steps.x.output.n == 2}"`, node("x", "")), last)), 3)
	play(v.run(steps(loop("l", `"max_iterations": 9, "until": "${loop.iteration == 1}"`, node("x", "")), last)), 2)
	// Without until it runs max_iterations times, and on_exhausted is about something else.
	play(v.run(steps(loop("l", `"max_iterations": 4`, node("x", "")), last)), 4)
	play(v.run(steps(loop("l", `"max_iterations": 1`, node("x", "")), last)), 1)
	// It can be true after the very last one.
	play(v.run(steps(loop("l", `"max_iterations": 3, "until": "${steps.x.output.n == 2}"`, node("x", "")), last)), 3)

	// There is no delay after the last iteration.
	run := v.run(steps(loop("l", `"max_iterations": 2, "delay": "1h"`, node("x", ""))))
	v.complete(v.claim("l[0]/x"), `{}`)
	v.wake(run, "l")
	v.complete(v.claim("l[1]/x"), `{}`)
	v.wantRun(run, "success", "null", "null")
}

func TestLoopThatFails(t *testing.T) {
	v := newEnv(t)
	// An iteration. on_exhausted has nothing to do with it.
	run := v.run(steps(loop("l", `"max_iterations": 3, "on_exhausted": "continue"`, node("x", ""), node("y", "")), node("b", "")))
	v.complete(v.claim("l[0]/x"), `{}`)
	v.complete(v.claim("l[0]/y"), `{}`)
	v.fail(v.claim("l[1]/x"), "busy")
	v.wantTrace(run, `step.failed l[1]/x (busy), step.skipped l[1]/y (scope_failed), scope.failed l[1], step.failed l (busy), step.skipped b (scope_failed),
		scope.failed, run.failed (busy)`)
	v.wantRun(run, "failed", "null", `{"code": "busy", "message": "busy happened", "step": "l[1]/x"}`)

	// A wrong until is the fault of the loop.
	const work = "let r = 1..3000; count(r, any(r, # < 0)) == 0"
	for until, message := range map[string]string{
		"steps.x.output.ok": "until: must give true or false, not null, in ${steps.x.output.ok}",
		work:                "until: takes too much work, in ${" + work + "}",
	} {
		run := v.run(steps(loop("l", `"max_iterations": 3, "on_exhausted": "continue", "until": "${`+until+`}"`, node("x", "")), node("b", "")))
		v.complete(v.claim("l[0]/x"), `{}`)
		v.wantTrace(run, `scope.succeeded l[0], step.failed l (bad_expression), step.skipped b (scope_failed), scope.failed, run.failed (bad_expression)`)
		m, _ := json.Marshal(message)
		v.wantRun(run, "failed", "null", fmt.Sprintf(`{"code": "bad_expression", "message": %s, "step": "l"}`, m))
	}

	// A loop inside runs out and may not. The one around it may, but that is not what happened.
	run = v.run(steps(loop("l", `"max_iterations": 3, "on_exhausted": "continue"`, loop("in", `"max_iterations": 1, "until": "${false}"`, node("x", ""))), node("b", "")))
	v.complete(v.claim("l[0]/in[0]/x"), `{}`)
	v.wantRun(run, "failed", "null", `{"code": "exhausted", "message": "until was still false after max_iterations, which is 1", "step": "l[0]/in"}`)

	// One that may is the last step of an iteration: its output counts, though it has failed.
	run = v.run(steps(foreach("f", `"items": [1]`, loop("in", `"max_iterations": 1, "until": "${false}", "on_exhausted": "continue"`, node("x", "")))) + `, "output": "${steps.f.output}"`)
	v.complete(v.claim("f[0]/in[0]/x"), `{"n": 1}`)
	v.wantRun(run, "success", `[{"n": 1}]`, "null")
	v.idle()
}

// The time limit is for all iterations together, and also counts during the delay.
func TestTimeLimitOfALoop(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(loop("l", `"max_iterations": 3, "delay": "1h", "timeout": "2h"`, node("x", ""), node("y", "")), node("b", "")))
	limit := v.one(`SELECT timeout_at::text FROM steps WHERE run_id = $1 AND path = 'l'`, run)
	v.complete(v.claim("l[0]/x"), `{}`)
	v.complete(v.claim("l[0]/y"), `{}`)
	v.wake(run, "l")
	if again := v.one(`SELECT timeout_at::text FROM steps WHERE run_id = $1 AND path = 'l'`, run); again != limit || limit == "null" {
		t.Errorf("the limit went from %s to %s", limit, again)
	}
	x := v.claim("l[1]/x")
	v.late(run, "l")
	v.complete(x, `{}`)
	v.wantTrace(run, `step.failed l (timeout), step.skipped l[1]/y (scope_closed), scope.canceled l[1], step.skipped b (scope_failed), step.succeeded l[1]/x, scope.failed, run.failed (timeout)`)

	run = v.run(steps(loop("l", `"max_iterations": 3, "delay": "1h", "timeout": "2h"`, node("x", "")), node("b", "")))
	v.complete(v.claim("l[0]/x"), `{}`)
	v.late(run, "l")
	v.wantTrace(run, `step.failed l (timeout), step.skipped b (scope_failed), scope.failed, run.failed (timeout)`)
	v.idle()
}

// Two clocks see the same loop, and one of them comes too late. The loop goes on once.
func TestALoopThatTwoClocksSee(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(loop("l", `"max_iterations": 3, "delay": "1h", "timeout": "2h"`, node("x", ""))))
	v.complete(v.claim("l[0]/x"), `{}`)
	v.setNow(run, "l", "run_at")
	timer, err := ListDue(t.Context(), v.conn, 100)
	v.ok(err)
	v.setNow(run, "l", "timeout_at")
	both, err := ListDue(t.Context(), v.conn, 100)
	v.ok(err)
	if len(timer) != 1 || len(both) != 2 || !both[0].Late {
		t.Fatalf("due: %+v, and then %+v", timer, both)
	}
	// The time limit that the second clock saw was that of the delay, so it has to look again.
	for i, d := range []Due{timer[0], both[1], both[0]} {
		if woken, err := v.e.Wake(t.Context(), v.conn, d); woken != (i == 0) || err != nil {
			t.Errorf("clock %d: %v, %v", i, woken, err)
		}
	}
	v.wantSteps(run, "l waiting, l[0]/x success, l[1]/x queued")
	if got := v.clock(); !slices.Equal(got, []string{"l"}) {
		t.Errorf("the next look moved on %v", got)
	}
	v.wantSteps(run, "l failed, l[0]/x success, l[1]/x skipped")
}

// openedAtOnce is the most scopes that one transaction has opened.
func (v *env) openedAtOnce(run string) string {
	v.t.Helper()
	return v.one(`SELECT max(n)::text FROM (SELECT count(*) AS n FROM events WHERE run_id = $1 AND type = 'scope.opened' GROUP BY xmin) t`, run)
}

// If no step needs a worker, one transaction would go on to the end. It opens 100 scopes, and
// the clock goes on from there.
func TestManyScopesWithNothingToDo(t *testing.T) {
	v := newEnv(t)
	idle := node("x", `"if": "${false}"`)
	for name, tc := range map[string]struct {
		body    string
		looks   int // of the clock
		waiting string
		scopes  int
	}{
		"a loop":                       {loop("l", `"max_iterations": 1000`, idle), 10, "l", 1001},
		"a foreach":                    {foreach("f", `"items": "${1..250}"`, idle), 2, "f", 251},
		"a foreach with all at once":   {foreach("f", `"items": "${1..250}", "concurrency": 1000`, idle), 2, "f", 251},
		"exactly as many as there may": {foreach("f", `"items": "${1..99}"`, idle), 0, "", 100},
	} {
		run := v.run(steps(tc.body))
		for i := range tc.looks {
			v.wantRun(run, "running", "null", "null")
			if got := v.clock(); !slices.Equal(got, []string{tc.waiting}) {
				t.Fatalf("%s: look %d moved on %v", name, i, got)
			}
		}
		v.wantRun(run, "success", "null", "null")
		if got := v.openedAtOnce(run); got != "100" {
			t.Errorf("%s: %s scopes in one transaction", name, got)
		}
		if got := v.one(`SELECT count(*)::text FROM scopes WHERE run_id = $1`, run); got != fmt.Sprint(tc.scopes) {
			t.Errorf("%s: %s scopes", name, got)
		}
	}
	// What the events say about it: the container is waiting for a timer in between.
	run := v.run(steps(loop("l", `"max_iterations": 100`, idle)))
	v.clock()
	v.wantTrace(run, `scope.opened l[98], step.skipped l[98]/x (condition), scope.succeeded l[98], step.waiting l (timer), step.waiting l (children),
		scope.opened l[99], step.skipped l[99]/x (condition), scope.succeeded l[99], step.succeeded l, scope.succeeded, run.succeeded`)
}

// Containers whose turn comes when the transaction has done enough open nothing yet.
func TestManyContainersInOneTransaction(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": "${1..150}", "concurrency": 150`, loop("l", `"max_iterations": 2`, node("x", `"if": "${false}"`)))))
	looks := 0
	for ; v.one(`SELECT status FROM runs WHERE id = $1`, run) == "running" && looks < 20; looks++ {
		if len(v.clock()) == 0 {
			t.Fatal("nothing would move the run along")
		}
	}
	v.wantRun(run, "success", "null", "null")
	if got := v.openedAtOnce(run); got != "100" {
		t.Errorf("%s scopes in one transaction", got)
	}
	if got := v.one(`SELECT count(*)::text FROM scopes WHERE run_id = $1`, run); got != "451" {
		t.Errorf("%s scopes", got)
	}
}

// The reaper moves several runs along in one transaction, and the limit is for all of them.
func TestManyScopesInSeveralRuns(t *testing.T) {
	v := newEnv(t)
	v.save("flow", steps(node("lost", `"node": "t.unsafe", "on_error": "continue"`), loop("l", `"max_iterations": 60`, node("x", `"if": "${false}"`))))
	runs := []string{v.start("flow", `{}`), v.start("flow", `{}`)}
	v.claim("lost")
	v.claim("lost")
	_, err := v.conn.Exec(t.Context(), `UPDATE steps SET last_ping = now() - interval '1 hour' WHERE status = 'running'`)
	v.ok(err)
	taken, err := v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts)
	if len(taken) != 2 || err != nil {
		t.Errorf("reaped %d steps, error %v", len(taken), err)
	}
	if got := v.one(`SELECT max(n)::text FROM (SELECT count(*) AS n FROM events WHERE type = 'scope.opened' GROUP BY xmin) t`); got != "100" {
		t.Errorf("%s scopes in one transaction", got)
	}
	v.clock()
	for _, run := range runs {
		v.wantRun(run, "success", "null", "null")
	}
}

// Items beyond the first 100 follow when one of those ends.
func TestManyItemsAtOnce(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": "${1..250}", "concurrency": 230`, node("x", ""))))
	open := func(want string) {
		t.Helper()
		if got := v.one(`SELECT count(*)::text FROM scopes WHERE run_id = $1 AND path <> '' AND status = 'running'`, run); got != want {
			t.Errorf("%s are open, want %s", got, want)
		}
	}
	open("99") // and the scope of the run itself
	if got := v.clock(); got != nil {
		t.Errorf("the clock has nothing to do here, and moved on %v", got)
	}
	v.complete(v.claim("f[0]/x"), `{}`)
	open("198")
	v.complete(v.claim("f[1]/x"), `{}`)
	open("230")
	v.complete(v.claim("f[2]/x"), `{}`)
	open("230")
}

// An item can fail in the transaction that opened it together with others.
func TestAnItemThatFailsAtOnce(t *testing.T) {
	v := newEnv(t)
	bad := node("x", `"with": {"x": "${item + 1}"}`) // which a text cannot do
	run := v.run(steps(foreach("f", `"items": [1, "a", 3], "concurrency": 3`, bad), node("b", "")))
	v.wantTrace(run, `run.created, scope.opened, step.waiting f (children), scope.opened f[0], scope.opened f[1], scope.opened f[2], step.queued f[0]/x,
		step.failed f[1]/x (bad_expression), scope.failed f[1], step.failed f (bad_expression), step.skipped f[0]/x (scope_closed), step.skipped f[2]/x (scope_closed),
		scope.canceled f[0], scope.canceled f[2], step.skipped b (scope_failed), scope.failed, run.failed (bad_expression)`)
	v.idle()

	// The same after a step, where the transaction has to begin again for it, and in on_failure.
	run = v.run(steps(node("a", "")) + onFailure(foreach("f", `"items": [1, "a", 3], "concurrency": 3`, bad)))
	v.fail(v.claim("a"), "first")
	v.wantTrace(run, `step.failed a (first), scope.failed, scope.opened @on_failure, step.waiting @on_failure/f (children), scope.opened @on_failure/f[0],
		scope.opened @on_failure/f[1], scope.opened @on_failure/f[2], step.queued @on_failure/f[0]/x, step.failed @on_failure/f[1]/x (bad_expression),
		scope.failed @on_failure/f[1], step.failed @on_failure/f (bad_expression), step.skipped @on_failure/f[0]/x (scope_closed),
		step.skipped @on_failure/f[2]/x (scope_closed), scope.canceled @on_failure/f[0], scope.canceled @on_failure/f[2], scope.failed @on_failure, run.failed (first)`)
	v.wantRun(run, "failed", "null", `{"code": "first", "message": "first happened", "step": "a"}`)
	v.idle()
}

// costly is false, and its work is most of what one transaction does before it opens no more.
const costly = "let r = 1..2000; count(r, any(r, # < 0)) == 1"

// Expressions count too. Items that run one after the other stop being opened. If they were
// opened together, that is too late: the transaction begins again and opens fewer.
func TestMuchWorkInOneTransaction(t *testing.T) {
	v := newEnv(t)
	for name, tc := range map[string]struct {
		body   string
		atOnce string // with the scope of the run itself
	}{
		"a loop":                      {loop("l", `"max_iterations": 3`, node("x", `"if": "${`+costly+`}"`)), "3"},
		"the until of a loop":         {loop("l", `"max_iterations": 3, "on_exhausted": "continue", "until": "${`+costly+`}"`, node("x", `"if": "${false}"`)), "3"},
		"a foreach with all at once":  {foreach("f", `"items": "${1..6}", "concurrency": 6`, node("x", `"if": "${`+costly+`}"`)), "3"},
		"steps before it did as much": {node("a", `"if": "${`+costly+`}"`) + ", " + node("b", `"if": "${`+costly+`}"`) + ", " + foreach("f", `"items": [1, 2]`, node("x", `"if": "${false}"`)), "2"},
	} {
		run := v.run(steps(tc.body))
		for looks := 0; v.one(`SELECT status FROM runs WHERE id = $1`, run) == "running"; looks++ {
			if len(v.clock()) == 0 || looks > 10 {
				t.Fatalf("%s: look %d moved nothing on", name, looks)
			}
		}
		v.wantRun(run, "success", "null", "null")
		if got := v.openedAtOnce(run); got != tc.atOnce {
			t.Errorf("%s: %s scopes in one transaction, want %s", name, got, tc.atOnce)
		}
		if got := v.one(`SELECT (count(*) - count(DISTINCT path))::text FROM scopes WHERE run_id = $1`, run); got != "0" {
			t.Errorf("%s: %s scopes twice", name, got)
		}
	}
}

// A container that has to wait for the clock from the start can be closed right then.
func TestAFailureBesideAContainerThatWaitsForTheClock(t *testing.T) {
	v := newEnv(t)
	skipped := func(id string) string { return node(id, `"needs": [], "if": "${`+costly+`}"`) }
	for _, container := range []string{foreach("c", `"needs": [], "items": [1, 2]`, node("x", "")), loop("c", `"needs": [], "max_iterations": 2`, node("x", ""))} {
		run := v.run(steps(skipped("a"), skipped("b"), container, node("n", `"needs": [], "with": {"x": "${1 / 0}"}`)))
		v.wantTrace(run, `run.created, scope.opened, step.skipped a (condition), step.skipped b (condition), step.waiting c (children), step.waiting c (timer),
			step.failed n (bad_expression), step.canceled c (scope_failed), scope.failed, run.failed (bad_expression)`)
	}
}

// Opening a few at a time, a foreach still gets to its concurrency. The reaper begins again in
// the same way, and records a lost step once.
func TestMuchWorkForSteps(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("lost", `"node": "t.unsafe", "on_error": "continue"`), foreach("f", `"items": "${1..6}", "concurrency": 4`,
		node("a", `"needs": [], "if": "${`+costly+`}"`), node("b", `"needs": [], "if": "${`+costly+`}"`), node("x", `"needs": []`))))
	v.reap(v.claim("lost"))
	v.wantTrace(run, `worker.lost lost, step.failed lost (worker_lost), step.waiting f (children), scope.opened f[0], scope.opened f[1],
		step.skipped f[0]/a (condition), step.skipped f[0]/b (condition), step.queued f[0]/x, step.skipped f[1]/a (condition), step.skipped f[1]/b (condition), step.queued f[1]/x`)
	var open []string
	for range 6 {
		open = append(open, v.one(`SELECT count(*)::text FROM scopes WHERE run_id = $1 AND path <> '' AND status = 'running'`, run))
		a, _, err := claim(t.Context(), v.conn, "w1")
		v.ok(err)
		v.complete(a, `{}`)
	}
	if got := strings.Join(open, " "); got != "2 3 4 3 2 1" {
		t.Errorf("open at a time: %s", got)
	}
	v.wantRun(run, "success", "null", "null")
}

// Reading a large output takes time as well, though the expression has little to do.
func TestReadingCountsAsWork(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""), loop("l", `"max_iterations": 30, "until": "${steps.a.output.x == 'b'}", "on_exhausted": "continue"`, node("x", `"if": "${false}"`))))
	v.complete(v.claim("a"), `{"x": [`+strings.Repeat(`{"n":1},`, 50_000)+`1]}`)
	if got := v.one(`SELECT count(*)::text FROM scopes WHERE run_id = $1`, run); got != "6" { // each time is 10 million
		t.Errorf("the transaction opened %s scopes", got)
	}
}

// A scope that fails must not be in the way of a loop that goes into its delay right then: it
// takes the run for itself before it looks at the loop.
func TestAFailureWhileALoopGoesOn(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(loop("l", `"needs": [], "max_iterations": 2, "delay": "1h"`, node("x", "")), node("n", `"needs": []`)))
	n, x := v.claim("n"), v.claim("l[0]/x")
	other := testdb.Engine(t, v.cfg)
	tx, err := other.Begin(t.Context())
	v.ok(err)
	// This is what the end of x does, up to its commit.
	var id pgtype.UUID
	v.ok(id.Scan(run))
	m, err := v.e.open(t.Context(), db.New(tx), id, terms{})
	v.ok(err)
	s, err := m.q.CompleteStep(t.Context(), db.CompleteStepParams{ID: x.Step, WorkerID: text("w1"), Attempt: 1, Output: []byte(`{}`)})
	v.ok(err)
	v.ok(m.work(t.Context(), s.ScopeID))

	conn, failed := testdb.Engine(t, v.cfg), make(chan error, 1)
	go func() { failed <- v.e.Fail(t.Context(), conn, n, &sdk.Error{Code: "bad", Message: "no"}) }()
	for v.one(`SELECT count(*)::text FROM pg_locks WHERE pid = $1 AND NOT granted`, conn.PgConn().PID()) == "0" {
		select {
		case err := <-failed:
			t.Fatalf("it did not wait: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	v.ok(tx.Commit(t.Context()))
	v.ok(<-failed)
	v.wantSteps(run, "l canceled, n failed, l[0]/x success")
	v.wantRun(run, "failed", "null", `{"code": "bad", "message": "no", "step": "n"}`)
}

// A run outlives the build that started it: one that cannot read the definition fails the
// container, and closes what is open in it.
func TestContainersInAnotherBuild(t *testing.T) {
	v := newEnv(t)
	unread := func(run string) {
		t.Helper()
		var id int64
		v.ok(v.conn.QueryRow(t.Context(), `SELECT version_id FROM runs WHERE id = $1`, run).Scan(&id))
		v.e = New(v.e.nodes)
		v.e.versions[id] = readVersion("flow", 1, []byte(`{"steps": 5}`))
	}
	run := v.run(steps(foreach("f", `"items": [1, 2, 3], "concurrency": 2`, node("x", ""))))
	x := v.claim("f[0]/x")
	unread(run)
	v.complete(x, `{}`)
	v.wantTrace(run, `scope.succeeded f[0], step.failed f (unknown_node), step.skipped f[1]/x (scope_closed), scope.canceled f[1], scope.failed, run.failed (unknown_node)`)

	// If the item has failed, that is what the error says.
	v.e = New(v.e.nodes)
	run = v.run(steps(foreach("f", `"items": [1, 2]`, node("x", ""))))
	x = v.claim("f[0]/x")
	unread(run)
	v.fail(x, "busy")
	v.wantRun(run, "failed", "null", `{"code": "busy", "message": "busy happened", "step": "f[0]/x"}`)

	v.e = New(v.e.nodes)
	run = v.run(steps(loop("l", `"max_iterations": 2, "delay": "1h"`, node("x", ""))))
	v.complete(v.claim("l[0]/x"), `{}`)
	unread(run)
	v.wake(run, "l")
	v.wantTrace(run, `step.waiting l (timer), step.waiting l (children), step.failed l (unknown_node), scope.failed, run.failed (unknown_node)`)
}
