package run

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5/pgtype"
)

// choice is a switch. Its branches are made by when and otherwise, in any order.
func choice(id, more string, branches ...string) string {
	var cases []string
	rest := ""
	for _, b := range branches {
		if strings.HasPrefix(b, `"default"`) {
			rest = ", " + b
		} else {
			cases = append(cases, b)
		}
	}
	if more != "" {
		more = ", " + more
	}
	return `{"id": "` + id + `", "type": "switch"` + more + `, "cases": [` + strings.Join(cases, ", ") + `]` + rest + `}`
}

func when(id, condition string, list ...string) string {
	return `{"id": "` + id + `", "when": "${` + condition + `}", ` + steps(list...) + `}`
}

func otherwise(list ...string) string { return `"default": [` + strings.Join(list, ", ") + `]` }

// foreach has its items in more, and loop its max_iterations.
func foreach(id, more string, list ...string) string {
	return `{"id": "` + id + `", "type": "foreach", ` + more + `, ` + steps(list...) + `}`
}

func loop(id, more string, list ...string) string {
	return `{"id": "` + id + `", "type": "loop", ` + more + `, ` + steps(list...) + `}`
}

func wait(id, more string) string { return `{"id": "` + id + `", "type": "wait", ` + more + `}` }

// trace writes the history of a run as docs/design/m4-containers.md does: after the path, in
// brackets, what the event waits for, its code or its reason.
func (v *env) trace(run string) []string {
	v.t.Helper()
	var list []string
	for _, h := range v.history(run) {
		s := h.Type
		if path, _ := h.data["path"].(string); path != "" {
			s += " " + path
		}
		for _, key := range []string{"for", "code", "reason"} {
			if why, given := h.data[key]; given {
				s += fmt.Sprintf(" (%s)", why)
			}
		}
		list = append(list, s)
	}
	return list
}

// wantTrace checks the history from the first event like the first one that is wanted.
func (v *env) wantTrace(run, want string) {
	v.t.Helper()
	wanted := strings.Split(strings.Join(strings.Fields(want), " "), ", ")
	got := v.trace(run)
	if i := slices.Index(got, wanted[0]); i >= 0 {
		got = got[i:]
	}
	if !slices.Equal(got, wanted) {
		v.t.Errorf("events:\n got %s\nwant %s", strings.Join(got, ", "), strings.Join(wanted, ", "))
	}
}

// setNow makes the timer of a step due, or puts a container at its time limit.
func (v *env) setNow(run, path, column string) {
	v.t.Helper()
	tag, err := v.conn.Exec(v.t.Context(), `UPDATE steps SET `+column+` = now() WHERE run_id = $1 AND path = $2 AND status = 'waiting' AND `+column+` IS NOT NULL`, run, path)
	v.ok(err)
	if tag.RowsAffected() != 1 {
		v.t.Fatalf("%s has no %s", path, column)
	}
}

// clock does once what the clock of the upkeep does, and returns what it moved on.
func (v *env) clock() []string {
	v.t.Helper()
	list, err := ListDue(v.t.Context(), v.conn, 100)
	v.ok(err)
	var paths []string
	for _, d := range list {
		woken, err := v.e.Wake(v.t.Context(), v.conn, d)
		v.ok(err)
		if woken {
			paths = append(paths, d.Path)
		}
	}
	return paths
}

// wake lets a wait go on.
func (v *env) wake(run, path string) {
	v.t.Helper()
	v.setNow(run, path, "run_at")
	if got := v.clock(); !slices.Equal(got, []string{path}) {
		v.t.Fatalf("the clock moved on %v, want %s", got, path)
	}
}

// late lets a container reach its time limit.
func (v *env) late(run, path string) {
	v.t.Helper()
	v.setNow(run, path, "timeout_at")
	if got := v.clock(); !slices.Equal(got, []string{path}) {
		v.t.Fatalf("the clock moved on %v, want %s", got, path)
	}
}

func (v *env) stepOutput(run, path string) string {
	v.t.Helper()
	return v.one(`SELECT output::text FROM steps WHERE run_id = $1 AND path = $2`, run, path)
}

// The sequences in the section "Events" of docs/design/m4-containers.md, for switch and wait.

func TestEventsOfAWait(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(wait("w", `"for": "1h"`), node("b", "")))
	if got := v.clock(); got != nil {
		t.Errorf("an hour too early: %v", got)
	}
	v.idle()
	v.wake(run, "w")
	v.complete(v.claim("b"), `{}`)
	v.wantTrace(run, `run.created, scope.opened, step.waiting w (timer), step.succeeded w, step.queued b, step.claimed b, step.succeeded b,
		scope.succeeded, run.succeeded`)
	if got := v.stepOutput(run, "w"); got != "null" {
		t.Errorf("the output of a wait: %s", got)
	}
}

func TestEventsOfASwitch(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(choice("s", "", when("one", "true", node("x", "")))))
	v.complete(v.claim("s/one/x"), `{}`)
	v.wantTrace(run, `run.created, scope.opened, step.waiting s (children), scope.opened s/one, step.queued s/one/x, step.claimed s/one/x,
		step.succeeded s/one/x, scope.succeeded s/one, step.succeeded s, scope.succeeded, run.succeeded`)

	run = v.run(steps(choice("s", "", when("one", "false", node("x", ""))), node("b", "")))
	v.complete(v.claim("b"), `{}`)
	v.wantTrace(run, `run.created, scope.opened, step.skipped s (no_match), step.queued b, step.claimed b, step.succeeded b, scope.succeeded,
		run.succeeded`)
	v.idle()
}

// The note has these four with a foreach. A switch has one scope inside.

func TestEventsOfAFailureBesideAContainer(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(
		choice("a", `"needs": []`, when("one", "true", node("x", ""), node("y", ""), choice("in", `"needs": []`, when("two", "true", wait("far", `"for": "1h"`))))),
		node("n", `"needs": []`), wait("w", `"needs": [], "for": "1h"`), node("z", `"needs": ["a"]`)))
	n, x := v.claim("n"), v.claim("a/one/x")
	v.fail(n, "busy")
	v.wantRun(run, "running", "null", "null")
	v.complete(x, `{}`)
	v.wantTrace(run, `step.failed n (busy), step.skipped z (scope_failed), step.canceled a (scope_failed), step.canceled a/one/in (scope_closed),
		step.canceled a/one/in/two/far (scope_closed), step.skipped a/one/y (scope_closed), scope.canceled a/one, scope.canceled a/one/in/two,
		step.canceled w (scope_failed), step.succeeded a/one/x, scope.failed, run.failed (busy)`)
	v.wantRun(run, "failed", "null", `{"code": "busy", "message": "busy happened", "step": "n"}`)
	v.idle()
}

func TestEventsOfATimeLimit(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(choice("a", `"timeout": "5m", "on_error": "continue"`, when("one", "true", node("x", ""), node("y", ""))),
		node("b", `"with": {"status": "${steps.a.status}", "error": "${steps.a.error}", "output": "${steps.a.output}"}`)))
	x := v.claim("a/one/x")
	v.late(run, "a")
	v.idle() // b waits until nothing runs inside a
	v.complete(x, `{"n": 1}`)
	wantJSON(t, "b", v.stepInput(run, "b"), `{"with": {"status": "failed", "error": {"code": "timeout", "message": "time limit reached", "retryable": false}, "output": null}}`)
	v.complete(v.claim("b"), `{}`)
	v.wantTrace(run, `step.failed a (timeout), step.skipped a/one/y (scope_closed), scope.canceled a/one, step.succeeded a/one/x, step.queued b,
		step.claimed b, step.succeeded b, scope.succeeded, run.succeeded`)
	if got := v.stepOutput(run, "a/one/x"); got != `{"n": 1}` {
		t.Errorf("the output of the step that finished: %s", got)
	}
}

func TestEventsOfAFailureThreeDeep(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(choice("a", "", when("one", "true", choice("b", "", when("two", "true", choice("c", "", otherwise(node("d", ""), node("e", "")), when("no", "false", node("x", "")))), when("three", "true", node("x", ""))))), node("z", "")) + onFailure(node("tell", `"with": {"step": "${run.failed_step}", "error": "${run.error}", "a": "${steps.a.error}"}`)))
	v.ok(v.e.Fail(t.Context(), v.conn, v.claim("a/one/b/two/c/default/d"), &sdk.Error{Code: "busy", Message: "no luck", Retryable: true}))
	v.wantTrace(run, `step.failed a/one/b/two/c/default/d (busy), step.skipped a/one/b/two/c/default/e (scope_failed), scope.failed a/one/b/two/c/default,
		step.failed a/one/b/two/c (busy), scope.failed a/one/b/two, step.failed a/one/b (busy), scope.failed a/one, step.failed a (busy),
		step.skipped z (scope_failed), scope.failed, scope.opened @on_failure, step.queued @on_failure/tell`)
	const inner = `{"code": "busy", "message": "no luck", "retryable": true, "step": "a/one/b/two/c/default/d"}`
	for _, path := range []string{"a/one/b/two/c", "a/one/b", "a"} {
		wantJSON(t, path, v.stepError(run, path), inner)
	}
	if got := v.one(`SELECT string_agg(concat_ws(' ', path, expected_children, done_children, failed_children), ', ' ORDER BY path) FROM steps WHERE run_id = $1 AND kind = 'switch'`, run); got != "a 1 1 1, a/one/b 1 1 1, a/one/b/two/c 1 1 1" {
		t.Errorf("the scopes that the containers counted: %s", got)
	}
	const why = `{"code": "busy", "message": "no luck", "step": "a/one/b/two/c/default/d"}`
	wantJSON(t, "a scope", v.one(`SELECT error::text FROM scopes WHERE run_id = $1 AND path = 'a/one'`, run), why)
	wantJSON(t, "tell", v.stepInput(run, "@on_failure/tell"), `{"with": {"step": "a/one/b/two/c/default/d", "error": `+why+`, "a": `+inner+`}}`)
	v.complete(v.claim("@on_failure/tell"), `{}`)
	v.wantRun(run, "failed", "null", why)
	if got := v.one(`SELECT payload->>'step' FROM notifications WHERE run_id = $1`, run); got != "a/one/b/two/c/default/d" {
		t.Errorf("the ping names %s", got)
	}
}

func TestEventsOfACancelInAContainer(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(choice("a", "", when("one", "true", node("x", ""), node("y", ""), wait("w", `"needs": [], "for": "1h"`))), node("b", "")) + onFailure(node("tell", "")))
	x := v.claim("a/one/x")
	v.setNow(run, "a/one/w", "run_at")
	due, err := ListDue(t.Context(), v.conn, 100)
	v.ok(err)
	if running, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine"); running != 1 || err != nil {
		t.Errorf("%d running, %v", running, err)
	}
	// A clock that saw the timer before the cancel is too late.
	if woken, err := v.e.Wake(t.Context(), v.conn, due[0]); woken || err != nil {
		t.Errorf("woken %v, %v", woken, err)
	}
	v.ok(v.e.Canceled(t.Context(), v.conn, x))
	v.wantTrace(run, `run.cancel_requested, step.canceled a, step.canceled a/one/w, step.canceled a/one/y, step.canceled b, scope.canceled,
		scope.canceled a/one, step.canceled a/one/x, run.canceled`)
	v.wantRun(run, "canceled", "null", "null")
}

// What the new events say, and who they name.
func TestWhatEventsOfContainersSay(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(wait("w", `"until": "${'2020-02-03T04:05:06.5+01:00'}"`), choice("s", "", when("one", "true", node("x", ""))), choice("t", "", when("two", "true", node("x", "")))))
	if got := v.clock(); !slices.Equal(got, []string{"w"}) {
		t.Errorf("%v", got)
	}
	v.complete(v.claim("s/one/x"), `{}`)
	v.fail(v.claim("t/two/x"), "busy")
	var got []string
	for _, h := range v.history(run) {
		if strings.HasPrefix(h.Type, "step.") && !strings.HasSuffix(h.data["path"].(string), "/x") || h.Type == "scope.opened" {
			b, _ := json.Marshal(h.data)
			got = append(got, fmt.Sprintf("%s | %s | %s", h.Type, h.ActorType, b))
			if !h.ScopeID.Valid || h.StepID.Valid != strings.HasPrefix(h.Type, "step.") {
				t.Errorf("%s names the scope %v and the step %v", h.Type, h.ScopeID, h.StepID)
			}
		}
	}
	want := []string{
		`scope.opened | engine | {"path":"","steps":["w","s","t"]}`,
		`step.waiting | engine | {"for":"timer","path":"w","until":"2020-02-03T03:05:06.5Z"}`,
		`step.succeeded | engine | {"attempt":0,"path":"w"}`,
		`step.waiting | engine | {"for":"children","path":"s"}`,
		`scope.opened | engine | {"path":"s/one","steps":["x"]}`,
		`step.succeeded | engine | {"attempt":0,"path":"s"}`,
		`step.waiting | engine | {"for":"children","path":"t"}`,
		`scope.opened | engine | {"path":"t/two","steps":["x"]}`,
		`step.failed | engine | {"attempt":0,"code":"busy","path":"t"}`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Each names the step and the scope that it is about.
	if n := v.one(`SELECT count(*)::text FROM events e JOIN steps s ON s.id = e.step_id WHERE s.scope_id <> e.scope_id OR s.path <> e.data->>'path'`); n != "0" {
		t.Errorf("%s events name another scope or path than that of their step", n)
	}
}

// The first case that is true runs, and those after it are not even evaluated.
func TestWhichBranch(t *testing.T) {
	v := newEnv(t)
	x := node("x", `"with": {"n": "${steps.a.output.n}"}`)
	v.save("flow", steps(node("a", ""), choice("s", "",
		when("one", "steps.a.output.n == 1", x), when("two", "steps.a.output.n <= 2", x), when("three", "steps.a.output.m.n == 3", x), otherwise(x)),
		node("b", `"with": {"s": "${steps.s.output}"}`)))
	for output, want := range map[string]string{`{"n": 1}`: "one", `{"n": 2}`: "two", `{"n": 3, "m": {"n": 3}}`: "three", `{"n": 4, "m": {}}`: "default"} {
		run := v.start("flow", `{}`)
		v.complete(v.claim("a"), output)
		v.complete(v.claim("s/"+want+"/x"), `{"was": "`+want+`"}`)
		wantJSON(t, "b", v.stepInput(run, "b"), `{"with": {"s": {"was": "`+want+`"}}}`)
		wantJSON(t, "the scope", v.one(`SELECT output::text FROM scopes WHERE run_id = $1 AND path = $2`, run, "s/"+want), `{"was": "`+want+`"}`)
		v.complete(v.claim("b"), `{}`)
		v.wantRun(run, "success", "null", "null")
	}
}

// The output of a switch is that of the last step in the list, whatever needs says.
func TestOutputOfASwitch(t *testing.T) {
	v := newEnv(t)
	after := node("after", `"with": {"s": "${steps.s.output}", "status": "${steps.s.status}"}`)
	for name, tc := range map[string]struct {
		last string // the last step of the branch
		play func()
		want string
	}{
		"another step ends last": {node("y", `"needs": []`), func() {
			x, y := v.claim("s/one/x"), v.claim("s/one/y")
			v.complete(y, `{"n": "y"}`)
			v.complete(x, `{"n": "x"}`)
		}, `{"n": "y"}`},
		"it was skipped": {node("y", `"if": "${false}"`), func() { v.complete(v.claim("s/one/x"), `{"n": "x"}`) }, `null`},
		"it was allowed to fail": {node("y", `"on_error": "continue"`), func() {
			v.complete(v.claim("s/one/x"), `{"n": "x"}`)
			v.fail(v.claim("s/one/y"), "bad")
		}, `null`},
		"it is a switch": {choice("y", "", when("in", "true", node("z", ""))), func() {
			v.complete(v.claim("s/one/x"), `{"n": "x"}`)
			v.complete(v.claim("s/one/y/in/z"), `{"n": 1.50}`)
		}, `{"n": 1.50}`},
	} {
		run := v.run(steps(choice("s", "", when("one", "true", node("x", ""), tc.last)), after))
		tc.play()
		wantJSON(t, name, v.stepInput(run, "after"), `{"with": {"s": `+tc.want+`, "status": "success"}}`)
		v.complete(v.claim("after"), `{}`)
	}
	// An output that nobody can be sure to read as JSON numbers keeps its digits.
	run := v.run(steps(choice("s", "", when("one", "true", node("x", "")))) + `, "output": "${steps.s.output.n}"`)
	v.complete(v.claim("s/one/x"), `{"n": 9007199254740993}`)
	if got := v.one(`SELECT output::text FROM runs WHERE id = $1`, run); got != "9007199254740993" {
		t.Errorf("a digit was lost: %s", got)
	}
}

// Something in the step's own expressions is wrong: it fails before it opens anything.
func TestWrongExpressionsOfContainersAndWaits(t *testing.T) {
	v := newEnv(t)
	const most = `count(1..800000, # % 7 == 3 && # % 5 == 2 && # > 5 || # < 9)`
	const form = "until: must give a timestamp, such as 2027-01-31T09:00:00Z, not "
	for _, tc := range []struct{ step, message string }{
		{choice("s", "", when("one", "false", node("x", "")), when("two", "input.nope", node("x", ""))), "cases[1].when: must give true or false, not null, in ${input.nope}"},
		{choice("s", `"if": "${input.nope}"`, when("one", "true", node("x", ""))), "if: must give true or false, not null, in ${input.nope}"},
		// All the cases of a switch share one limit.
		{choice("s", "", when("one", most+" == 0", node("x", "")), when("two", most+" == 0", node("x", ""))), "cases[1].when: takes too much work, in ${" + most + " == 0}"},
		{wait("s", `"until": "${'tomorrow'}"`), form + `"tomorrow", in ${'tomorrow'}`},
		{wait("s", `"until": "${'2027-02-30T09:00:00Z'}"`), form + `"2027-02-30T09:00:00Z", in ${'2027-02-30T09:00:00Z'}`},
		{wait("s", `"until": "${input.nope}"`), form + "null, in ${input.nope}"},
		{wait("s", `"until": "${1767225600}"`), form + "a number, in ${1767225600}"},
		{wait("s", `"until": "${true}"`), form + "true or false, in ${true}"},
		{wait("s", `"until": "${[1]}"`), form + "a list, in ${[1]}"},
		{wait("s", `"until": "${input}"`), form + "an object, in ${input}"},
		{wait("s", `"until": "${1 / 0}"`), "until: gives a number that is not finite, such as a division by zero, in ${1 / 0}"},
	} {
		run := v.run(steps(tc.step, node("b", "")))
		v.wantTrace(run, "run.created, scope.opened, step.failed s (bad_expression), step.skipped b (scope_failed), scope.failed, run.failed (bad_expression)")
		message, _ := json.Marshal(tc.message)
		v.wantRun(run, "failed", "null", fmt.Sprintf(`{"code": "bad_expression", "message": %s, "step": "s"}`, message))
		if n := v.one(`SELECT count(*)::text FROM scopes WHERE run_id = $1`, run); n != "1" {
			t.Errorf("%s: %s scopes", tc.step, n)
		}
	}
	run := v.run(steps(wait("w", `"until": "${'soon'}", "on_error": "continue"`), choice("s", `"if": "${steps.w.status == 'success'}"`, when("one", "true", node("x", "")))))
	v.wantTrace(run, "run.created, scope.opened, step.failed w (bad_expression), step.skipped s (condition), scope.succeeded, run.succeeded")
}

func TestUntilWhen(t *testing.T) {
	v := newEnv(t)
	until := func(more string) (run, at string) {
		t.Helper()
		run = v.run(steps(wait("w", more), node("b", "")))
		return run, v.one(`SELECT to_char(run_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.US') FROM steps WHERE run_id = $1 AND path = 'w'`, run)
	}
	for more, want := range map[string]string{
		`"until": "2999-01-31T09:00:00+02:00"`:               "2999-01-31 07:00:00.000000",
		`"until": "${'2999-01-31T09:00:00.25Z'}"`:            "2999-01-31 09:00:00.250000",
		`"until": "${date('2999-01-31') + duration('36h')}"`: "2999-02-01 12:00:00.000000",
		`"until": "9999-12-31T23:59:59-10:00"`:               "10000-01-01 09:59:59.000000", // which JSON cannot hold as a time.Time
		`"until": "${'9999-12-31T23:59:59-10:00'}"`:          "10000-01-01 09:59:59.000000",
	} {
		if _, at := until(more); at != want {
			t.Errorf("%s: %s, want %s", more, at, want)
		}
	}
	// For counts from the time of the database, which is that of now() in the same transaction.
	run, _ := until(`"for": "90m"`)
	if got := v.one(`SELECT (run_at - started_at)::text FROM steps WHERE run_id = $1 AND path = 'w'`, run); got != "01:30:00" {
		t.Errorf("a wait for 90 minutes ends after %s", got)
	}
	if got := v.clock(); got != nil {
		t.Errorf("too early: %v", got)
	}
	// What is past goes on at the next look.
	for _, more := range []string{`"until": "2020-01-31T09:00:00Z"`, `"until": "0000-01-01T00:00:00+23:59"`, `"until": "${run.started_at}"`} {
		run, _ := until(more)
		v.wantSteps(run, "w waiting, b pending")
		if got := v.clock(); !slices.Equal(got, []string{"w"}) {
			t.Errorf("%s: %v", more, got)
		}
		v.complete(v.claim("b"), `{}`)
		v.wantRun(run, "success", "null", "null")
	}
}

// Only a node step takes the defaults of the workflow. Without a limit of its own a
// container has none, and a wait cannot have one.
func TestHowContainersAndWaitsAreStored(t *testing.T) {
	v := newEnv(t)
	run := v.run(`"defaults": {"timeout": "2m", "retry": {"max_attempts": 4}}, ` + steps(
		choice("s", `"needs": []`, when("one", "true", node("x", ""))), choice("t", `"needs": [], "timeout": "3h"`, when("one", "true", node("x", `"timeout": "5s"`))), wait("w", `"needs": [], "for": "1h"`)))
	got := v.one(`SELECT string_agg(concat_ws(' ', path, kind, coalesce(node, '-'), rerun_safe, max_attempts, coalesce(timeout::text, 'none'), coalesce((timeout_at - started_at)::text, 'none')), E'\n' ORDER BY path) FROM steps WHERE run_id = $1`, run)
	if want := "s switch - f 1 none none\ns/one/x node t.safe t 4 00:02:00 none\nt switch - f 1 03:00:00 03:00:00\nt/one/x node t.safe t 4 00:00:05 none\nw wait - f 1 none none"; got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// Steps that ran when their container was closed: whatever becomes of them is stored, and the
// scope around goes on after the last one.
func TestResultsForClosedScopes(t *testing.T) {
	v := newEnv(t)
	often := `"needs": [], "retry": {"max_attempts": 5}`
	run := v.run(steps(choice("a", `"timeout": "5m", "on_error": "continue"`, when("one", "true",
		node("p", `"needs": []`), node("q", often), node("r", `"needs": []`), node("again", often),
		choice("in", `"needs": []`, when("two", "true", node("t", ""), node("u", ""))), choice("idle", `"needs": []`, when("two", "true", node("x", ""))),
		node("last", `"needs": ["p"]`))), node("b", "")))
	p, q, r, again, inner := v.claim("a/one/p"), v.claim("a/one/q"), v.claim("a/one/r"), v.claim("a/one/again"), v.claim("a/one/in/two/t")
	v.retry(again, "first", time.Hour)
	v.late(run, "a")
	v.complete(p, `{}`)
	v.retry(q, "later", 0)
	v.reap(r)
	v.idle()
	v.complete(inner, `{}`)
	v.wantTrace(run, `step.failed a (timeout), step.failed a/one/again (first), step.canceled a/one/idle (scope_closed), step.skipped a/one/idle/two/x (scope_closed),
		step.canceled a/one/in (scope_closed), step.skipped a/one/in/two/u (scope_closed), step.skipped a/one/last (scope_closed),
		scope.canceled a/one, scope.canceled a/one/idle/two, scope.canceled a/one/in/two, step.succeeded a/one/p,
		step.requeued a/one/q (later), step.failed a/one/q (later), worker.lost a/one/r, step.requeued a/one/r (worker_lost), step.failed a/one/r (worker_lost),
		step.succeeded a/one/in/two/t, step.queued b`)
	v.complete(v.claim("b"), `{}`)
	v.wantRun(run, "success", "null", "null")

	// A closed container inside another one that goes on: the nearest open scope is not the top.
	run = v.run(steps(choice("a", "", when("one", "true", choice("in", `"timeout": "5m", "on_error": "continue"`, when("two", "true", node("t", ""))), node("u", ""))), node("b", "")))
	inner = v.claim("a/one/in/two/t")
	v.late(run, "a/one/in")
	v.idle()
	v.complete(inner, `{}`)
	v.complete(v.claim("a/one/u"), `{}`)
	v.complete(v.claim("b"), `{}`)
	v.wantRun(run, "success", "null", "null")

	// Its scope can end with the container still busy, if nothing comes after it.
	run = v.run(steps(choice("a", `"timeout": "5m", "on_error": "continue"`, when("one", "true", node("t", "")))))
	inner = v.claim("a/one/t")
	v.late(run, "a")
	v.wantRun(run, "running", "null", "null")
	v.complete(inner, `{}`)
	v.wantRun(run, "success", "null", "null")
}

// A container that reaches its limit takes its scope down, unless it may fail.
func TestTimeLimitThatFailsTheRun(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(choice("a", "", when("one", "true", choice("b", `"timeout": "5m"`, when("two", "true", node("x", ""), node("y", ""))), node("c", ""))), node("d", "")))
	x := v.claim("a/one/b/two/x")
	v.late(run, "a/one/b")
	v.complete(x, `{}`)
	v.wantTrace(run, `step.failed a/one/b (timeout), step.skipped a/one/b/two/y (scope_closed), scope.canceled a/one/b/two, step.skipped a/one/c (scope_failed),
		step.succeeded a/one/b/two/x, scope.failed a/one, step.failed a (timeout), step.skipped d (scope_failed), scope.failed, run.failed (timeout)`)
	v.wantRun(run, "failed", "null", `{"code": "timeout", "message": "time limit reached", "step": "a/one/b"}`)

	// Two at once: the outer one closes the inner one, whose turn comes too late.
	run = v.run(steps(choice("a", `"timeout": "5m"`, when("one", "true", choice("b", `"timeout": "5m"`, when("two", "true", wait("w", `"for": "1h"`)))))))
	v.setNow(run, "a", "timeout_at")
	v.setNow(run, "a/one/b", "timeout_at")
	v.setNow(run, "a/one/b/two/w", "run_at")
	_, err := v.conn.Exec(t.Context(), `UPDATE steps SET timeout_at = timeout_at - interval '1 second' WHERE run_id = $1 AND path = 'a'`, run)
	v.ok(err)
	if got := v.clock(); !slices.Equal(got, []string{"a"}) {
		t.Errorf("the clock moved on %v", got)
	}
	v.wantSteps(run, "a failed, a/one/b canceled, a/one/b/two/w canceled")
}

// The transaction that starts a run can already have to close something in it.
func TestAFailureAtTheStart(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(choice("a", "", when("one", "true", node("x", ""), node("y", ""))), wait("w", `"needs": [], "for": "1h"`), node("b", `"needs": [], "with": {"x": "${1 / 0}"}`)))
	v.wantTrace(run, `run.created, scope.opened, step.waiting a (children), scope.opened a/one, step.waiting w (timer), step.failed b (bad_expression),
		step.canceled a (scope_failed), step.skipped a/one/x (scope_closed), step.skipped a/one/y (scope_closed), scope.canceled a/one,
		step.canceled w (scope_failed), scope.failed, run.failed (bad_expression)`)
	v.idle()
}

// A dead worker had steps of two runs, and both have to close a container because of it.
// The transaction begins again for that, and each loss is recorded once.
func TestALostStepBesideAContainer(t *testing.T) {
	v := newEnv(t)
	v.save("flow", steps(choice("a", `"needs": []`, when("one", "true", wait("w", `"for": "1h"`))), node("n", `"needs": [], "node": "t.unsafe"`)))
	runs := []string{v.start("flow", `{}`), v.start("flow", `{}`)}
	v.claim("n")
	v.claim("n")
	_, err := v.conn.Exec(t.Context(), `UPDATE steps SET last_ping = now() - interval '1 hour' WHERE status = 'running'`)
	v.ok(err)
	taken, err := v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts)
	if len(taken) != 2 || err != nil {
		t.Errorf("reaped %d steps, error %v", len(taken), err)
	}
	for _, run := range runs {
		v.wantTrace(run, `worker.lost n, step.failed n (worker_lost), step.canceled a (scope_failed), step.canceled a/one/w (scope_closed), scope.canceled a/one,
			scope.failed, run.failed (worker_lost)`)
	}
	if n := v.one(`SELECT string_agg(kind, ',' ORDER BY kind) FROM notifications`); n != "run_failed,run_failed,worker_lost,worker_lost" {
		t.Errorf("pings: %s", n)
	}
}

// In a run that is being cancelled, a step that is lost inside a container ends like any other.
func TestALostStepInACancelledContainer(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(choice("a", "", when("one", "true", node("x", "")))))
	x := v.claim("a/one/x")
	_, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine")
	v.ok(err)
	v.reap(x)
	v.wantSteps(run, "a canceled, a/one/x canceled")
	v.wantRun(run, "canceled", "null", "null")
}

// Closing a container needs the run alone: it waits for everyone who is moving the run along.
// A failure with only a wait beside it, or nothing, does not.
func TestClosingWaitsForOthers(t *testing.T) {
	v := newEnv(t)
	for _, tc := range []struct {
		name, body, path string
		waits            bool
	}{
		{"nothing", node("n", `"needs": []`) + ", " + node("a", `"needs": []`), "n", false},
		{"a wait", node("n", `"needs": []`) + ", " + wait("a", `"needs": [], "for": "1h"`), "n", false},
		{"a container", node("n", `"needs": []`) + ", " + choice("a", `"needs": []`, when("one", "true", wait("w", `"for": "1h"`))), "n", true},
		{"no other item", foreach("f", `"items": [1, 2]`, node("n", "")), "f[0]/n", false},
		{"another item", foreach("f", `"items": [1, 2], "concurrency": 2`, node("n", "")), "f[0]/n", true},
	} {
		run := v.run(steps(tc.body))
		n := v.claim(tc.path)
		tx, err := testdb.Engine(t, v.cfg).Begin(t.Context())
		v.ok(err)
		var id pgtype.UUID
		v.ok(id.Scan(run))
		_, err = db.New(tx).ReadRun(t.Context(), id)
		v.ok(err)
		conn, failed := testdb.Engine(t, v.cfg), make(chan error, 1)
		go func() { failed <- v.e.Fail(t.Context(), conn, n, &sdk.Error{Code: "bad", Message: "no"}) }()
		blocked := false
		for over := false; !over && !blocked; {
			select {
			case err := <-failed:
				v.ok(err)
				over = true
			case <-time.After(5 * time.Millisecond):
				blocked = v.one(`SELECT count(*)::text FROM pg_locks WHERE pid = $1 AND NOT granted`, conn.PgConn().PID()) != "0"
			}
		}
		if blocked != tc.waits {
			t.Errorf("beside %s: it waited: %v", tc.name, blocked)
		}
		v.ok(tx.Commit(t.Context()))
		if blocked {
			v.ok(<-failed)
		}
		v.wantRun(run, "failed", "null", `{"code": "bad", "message": "no", "step": "`+tc.path+`"}`)
	}
}

// The clock takes the scope before the step, because a scope that fails holds its lock while it
// closes its timers. The other way round, each could wait for the other.
func TestTheClockLocksTheScopeFirst(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(wait("w", `"until": "2020-01-31T09:00:00Z"`)))
	due, err := ListDue(t.Context(), v.conn, 1)
	v.ok(err)
	tx, err := testdb.Engine(t, v.cfg).Begin(t.Context())
	v.ok(err)
	_, err = db.New(tx).LockScope(t.Context(), due[0].scope)
	v.ok(err)
	conn, woken := testdb.Engine(t, v.cfg), make(chan error, 1)
	go func() {
		_, err := v.e.Wake(t.Context(), conn, due[0])
		woken <- err
	}()
	for v.one(`SELECT count(*)::text FROM pg_locks WHERE pid = $1 AND NOT granted`, conn.PgConn().PID()) == "0" {
		select {
		case err := <-woken:
			t.Fatalf("it did not wait for the scope: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := tx.Exec(t.Context(), `SELECT FROM steps WHERE id = $1 FOR UPDATE NOWAIT`, due[0].step); err != nil {
		t.Errorf("it has locked the step already: %v", err)
	}
	v.ok(tx.Commit(t.Context()))
	v.ok(<-woken)
	v.wantRun(run, "success", "null", "null")
}

// Several clocks see the same timers. Each one goes on once.
func TestSeveralClocks(t *testing.T) {
	v := newEnv(t)
	const waits = 40
	var list []string
	for i := range waits {
		list = append(list, wait(fmt.Sprintf("w%d", i), `"needs": [], "until": "2020-01-31T09:00:00Z"`))
	}
	run := v.run(steps(list...))
	done, woken := make(chan error, 4), make(chan int, 4)
	var clocks []func()
	for range 4 {
		conn, e := testdb.Engine(t, v.cfg), New(v.e.nodes)
		due, err := ListDue(t.Context(), conn, 1000)
		if err != nil || len(due) != waits {
			t.Fatalf("%d due, %v", len(due), err)
		}
		clocks = append(clocks, func() {
			n := 0
			var errs []error
			for _, d := range due {
				first, err := e.Wake(t.Context(), conn, d)
				errs = append(errs, err)
				if first {
					n++
				}
			}
			woken <- n
			done <- errors.Join(errs...)
		})
	}
	for _, c := range clocks { // all of them have looked by now
		go c()
	}
	sum := 0
	for range 4 {
		v.ok(<-done)
		sum += <-woken
	}
	if n := v.one(`SELECT count(*)::text FROM events WHERE type = 'step.succeeded'`); sum != waits || n != fmt.Sprint(waits) {
		t.Errorf("%d timers went on %d times, with %s events", waits, sum, n)
	}
	v.wantRun(run, "success", "null", "null")
}

// The clock looks first and acts later. What it saw can be over by then.
func TestAClockThatIsTooLate(t *testing.T) {
	v := newEnv(t)
	late := func(run string) {
		t.Helper()
		before := v.events(run)
		due, err := ListDue(t.Context(), v.conn, 100)
		v.ok(err)
		if len(due) != 2 || !due[0].Late || due[0].Path != "s" || due[1].Late || due[1].Path != "w" {
			t.Fatalf("due: %+v", due)
		}
		v.fail(v.claim("n"), "bad")
		between := v.events(run)
		if len(between) == len(before) {
			t.Fatal("nothing happened")
		}
		for _, d := range due {
			if woken, err := v.e.Wake(t.Context(), v.conn, d); woken || err != nil {
				t.Errorf("%s: %v, %v", d.Path, woken, err)
			}
		}
		v.wantEvents(run, between...)
		// The run can be pruned as well.
		_, err = v.conn.Exec(t.Context(), `DELETE FROM runs WHERE id = $1`, run)
		v.ok(err)
		for _, d := range due {
			if woken, err := v.e.Wake(t.Context(), v.conn, d); woken || err != nil {
				t.Errorf("%s of a run that is gone: %v, %v", d.Path, woken, err)
			}
		}
	}
	run := v.run(steps(node("n", `"needs": []`), choice("s", `"needs": [], "timeout": "5m"`, when("one", "true", wait("far", `"for": "1h"`))), wait("w", `"needs": [], "for": "1h"`)))
	v.setNow(run, "s", "timeout_at")
	v.setNow(run, "w", "run_at")
	late(run)
}

// Both types also work in on_failure, and a wait at the end of a run ends it.
func TestContainersInOnFailure(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", "")) + onFailure(wait("w", `"for": "1h"`), choice("s", "",
		when("bad", "run.error.code == 'bad' && steps.w.status == 'success'", node("tell", `"with": {"step": "${run.failed_step}"}`), wait("last", `"for": "1h"`)))))
	v.fail(v.claim("a"), "bad")
	v.wake(run, "@on_failure/w")
	wantJSON(t, "tell", v.stepInput(run, "@on_failure/s/bad/tell"), `{"with": {"step": "a"}}`)
	v.complete(v.claim("@on_failure/s/bad/tell"), `{}`)
	v.wake(run, "@on_failure/s/bad/last")
	v.wantRun(run, "failed", "null", `{"code": "bad", "message": "bad happened", "step": "a"}`)

	// A step that fails there closes what is open beside it, and the run keeps its error.
	run = v.run(steps(node("a", "")) + onFailure(node("n", `"needs": []`), choice("s", `"needs": []`, when("one", "true", wait("w", `"for": "1h"`)))))
	v.fail(v.claim("a"), "bad")
	v.fail(v.claim("@on_failure/n"), "worse")
	v.wantTrace(run, `step.failed @on_failure/n (worse), step.canceled @on_failure/s (scope_failed), step.canceled @on_failure/s/one/w (scope_closed),
		scope.canceled @on_failure/s/one, scope.failed @on_failure, run.failed (bad)`)
}
