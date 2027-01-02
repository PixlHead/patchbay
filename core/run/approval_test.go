package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/policy"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// approval is an approval step.
func approval(id, more string) string {
	if more != "" {
		more = ", " + more
	}
	if !strings.Contains(more, `"message":`) {
		more = `, "message": "Go on?"` + more
	}
	return `{"id": "` + id + `", "type": "approval"` + more + `}`
}

// policy puts a policy in force.
func (v *env) policy(document string) {
	v.t.Helper()
	p, err := policy.Read([]byte(document))
	v.ok(err)
	_, _, err = policy.Apply(v.t.Context(), v.conn, p, "tester")
	v.ok(err)
}

// asked is the id of the request of a step that waits for approval.
func (v *env) asked(run, path string) string {
	v.t.Helper()
	return v.one(`SELECT a.id::text FROM steps s JOIN approvals a ON a.step_id = s.id WHERE s.run_id = $1 AND s.path = $2 AND s.waiting_for = 'approval' AND a.status = 'pending'`, run, path)
}

func (v *env) answer(run, path string, a Answer) {
	v.t.Helper()
	a.Via = "test"
	v.ok(v.e.Decide(v.t.Context(), v.conn, v.asked(run, path), a))
}

func (v *env) approve(run, path string) { v.t.Helper(); v.answer(run, path, Answer{Approve: true}) }
func (v *env) deny(run, path string)    { v.t.Helper(); v.answer(run, path, Answer{}) }

// unanswered lets the time of a request end. No statement can change a deadline, so the owner of the
// database does it, without the trigger.
func (v *env) unanswered(run, path string) {
	v.t.Helper()
	id := v.asked(run, path)
	_, err := testdb.Owner(v.t, v.cfg).Exec(v.t.Context(), `BEGIN; ALTER TABLE approvals DISABLE TRIGGER approvals_freeze;
		UPDATE approvals SET expires_at = now() WHERE id = '`+id+`'; ALTER TABLE approvals ENABLE TRIGGER approvals_freeze; COMMIT`)
	v.ok(err)
}

func (v *env) expire(run, path string) {
	v.t.Helper()
	v.unanswered(run, path)
	if got := v.clock(); !slices.Equal(got, []string{path}) {
		v.t.Fatalf("the clock moved on %v, want %s", got, path)
	}
}

// refusal is the text of an error of type *Refused, or empty if there is no error.
func (v *env) refusal(err error) string {
	v.t.Helper()
	if err == nil {
		return ""
	}
	if _, ok := errors.AsType[*Refused](err); !ok {
		v.t.Errorf("%T: %v", err, err)
	}
	return err.Error()
}

// wantRequests checks the requests of a run with their steps, as in "g approved, h pending".
func (v *env) wantRequests(run, want string) {
	v.t.Helper()
	if got := v.one(`SELECT coalesce(string_agg(s.path || ' ' || a.status, ', ' ORDER BY s.seq), 'none') FROM approvals a JOIN steps s ON s.id = a.step_id WHERE a.run_id = $1`, run); got != want {
		v.t.Errorf("requests: got %s, want %s", got, want)
	}
}

const (
	always = `{"require_approval": {"external.delete": "always"}}`
	begins = "run.created, scope.opened, "
)

// The sequences in the section "Events" of docs/design/engine-config.md.

func TestEventsOfAnApproval(t *testing.T) {
	v := newEnv(t)
	v.policy(always)
	run := v.run(steps(node("g", `"node": "t.delete"`)))
	v.idle()
	v.approve(run, "g")
	v.complete(v.claim("g"), `{}`)
	v.wantTrace(run, begins+`step.waiting g (approval), approval.requested g, approval.decided g, step.queued g, step.claimed g, step.succeeded g, scope.succeeded, run.succeeded`)
	v.wantRun(run, "success", "null", "null")
}

func TestEventsOfADenial(t *testing.T) {
	v := newEnv(t)
	v.policy(always)
	run := v.run(steps(node("g", `"node": "t.delete"`), node("b", "")))
	v.answer(run, "g", Answer{Comment: "not on a Friday"})
	v.wantTrace(run, begins+`step.waiting g (approval), approval.requested g, approval.decided g, step.failed g (denied), step.skipped b (scope_failed), scope.failed, run.failed (denied)`)
	v.wantRun(run, "failed", "null", `{"code": "denied", "message": "denied by admin: not on a Friday", "step": "g"}`)
	v.idle()
}

func TestEventsOfAnApprovalStep(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(approval("ask", ""), node("b", "")))
	v.idle()
	v.approve(run, "ask")
	v.complete(v.claim("b"), `{}`)
	v.wantTrace(run, begins+`step.waiting ask (approval), approval.requested ask, approval.decided ask, step.succeeded ask, step.queued b, step.claimed b, step.succeeded b, scope.succeeded, run.succeeded`)
}

func TestEventsWhenNobodyAnswers(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(approval("ask", "")))
	if got := v.clock(); got != nil {
		t.Errorf("the clock moved on %v", got)
	}
	v.expire(run, "ask")
	v.wantTrace(run, begins+`step.waiting ask (approval), approval.requested ask, approval.timed_out ask, step.failed ask (timed_out), scope.failed, run.failed (timed_out)`)
	v.wantRun(run, "failed", "null", `{"code": "timed_out", "message": "nobody answered the request for approval in time", "step": "ask"}`)
	v.wantRequests(run, "ask timed_out")
}

func TestEventsOfACancelWhileAStepWaitsForApproval(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("g", `"require_approval": true`), node("b", "")))
	if running, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine"); running != 0 || err != nil {
		t.Errorf("%d running, %v", running, err)
	}
	v.wantTrace(run, `run.created, scope.opened, step.waiting g (approval), approval.requested g, run.cancel_requested, step.canceled b, step.canceled g, approval.canceled g, scope.canceled, run.canceled`)
	v.wantRequests(run, "g canceled")
}

func TestEventsOfAFailureBesideARequest(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("n", `"needs": []`), node("g", `"needs": [], "require_approval": true`)))
	v.fail(v.claim("n"), "bad")
	v.wantTrace(run, begins+`step.queued n, step.waiting g (approval), approval.requested g, step.claimed n, step.failed n (bad),
		step.canceled g (scope_failed), approval.canceled g, scope.failed, run.failed (bad)`)
	v.wantRequests(run, "g canceled")
}

// A container that ends early: another item has failed, or its time is up, or a step beside it failed.
// Nothing of a closed request can be answered, and the clock leaves it alone.
func TestRequestsInAContainerThatIsClosed(t *testing.T) {
	v := newEnv(t)
	gated := approval("ask", "")
	for name, tc := range map[string]struct {
		body, path, want string
		end              func(run string)
	}{
		"another item fails": {foreach("f", `"items": [1, 2], "concurrency": 2`, choice("s", "", when("one", "item == 1", node("n", "")), otherwise(gated))), "f[1]/s/default/ask",
			`step.failed f[0]/s/one/n (bad), scope.failed f[0]/s/one, step.failed f[0]/s (bad), scope.failed f[0], step.failed f (bad),
			step.canceled f[1]/s (scope_closed), step.canceled f[1]/s/default/ask (scope_closed), approval.canceled f[1]/s/default/ask,
			scope.canceled f[1], scope.canceled f[1]/s/default, scope.failed, run.failed (bad)`,
			func(string) { v.fail(v.claim("f[0]/s/one/n"), "bad") }},
		"the time limit": {loop("l", `"max_iterations": 2, "timeout": "1h"`, gated), "l[0]/ask",
			`step.failed l (timeout), step.canceled l[0]/ask (scope_closed), approval.canceled l[0]/ask, scope.canceled l[0], scope.failed, run.failed (timeout)`,
			func(run string) { v.late(run, "l") }},
		"a step beside it fails": {node("n", `"needs": []`) + ", " + choice("s", `"needs": []`, when("one", "true", gated, node("x", ""))), "s/one/ask",
			`step.failed n (bad), step.canceled s (scope_failed), step.canceled s/one/ask (scope_closed), step.skipped s/one/x (scope_closed), approval.canceled s/one/ask,
			scope.canceled s/one, scope.failed, run.failed (bad)`,
			func(string) { v.fail(v.claim("n"), "bad") }},
	} {
		run := v.run(steps(tc.body))
		id := v.asked(run, tc.path)
		v.unanswered(run, tc.path)
		due, err := ListDue(t.Context(), v.conn, 100)
		v.ok(err)
		tc.end(run)
		v.wantTrace(run, tc.want)
		v.wantRequests(run, tc.path+" canceled")
		if got, want := v.refusal(v.e.Decide(t.Context(), v.conn, id, Answer{Approve: true})), "approval "+id+" is closed already: canceled"; got != want {
			t.Errorf("%s: an answer: %q, want %q", name, got, want)
		}
		before := v.events(run)
		for _, d := range due { // it looked before the container was closed
			if woken, err := v.e.Wake(t.Context(), v.conn, d); woken || err != nil {
				t.Errorf("%s: %s: %v, %v", name, d.Path, woken, err)
			}
		}
		v.wantEvents(run, before...)
	}
}

// What the events say and whom they name, and what is in none of them: the input, the message, the
// details and the comment.
func TestWhatEventsOfApprovalsSay(t *testing.T) {
	v := newEnv(t)
	v.policy(`{"require_approval": {"spend": "always", "remote.exec": "always"}, "approval_timeout": "2h"}`)
	run := v.run(steps(node("g", `"node": "t.spend", "require_approval": true, "with": {"x": "hidden input"}`),
		approval("ask", `"message": "hidden message", "details": {"x": "hidden details"}, "timeout": "1h"`), approval("last", "")))
	v.answer(run, "g", Answer{Approve: true, Comment: "hidden comment"})
	v.complete(v.claim("g"), `{}`)
	v.answer(run, "ask", Answer{Approve: true, Comment: "hidden comment"})
	v.expire(run, "last")

	admin := v.one(`SELECT id::text FROM users`)
	id := func(path string) string {
		return v.one(`SELECT a.id::text FROM approvals a JOIN steps s ON s.id = a.step_id WHERE s.path = $1`, path)
	}
	until := func(path string) string { // as the event says it, and not the one that the test has changed
		for _, h := range v.history(run) {
			if h.Type == "approval.requested" && h.data["path"] == path {
				return h.data["expires_at"].(string)
			}
		}
		return ""
	}
	for path, length := range map[string]time.Duration{"g": 2 * time.Hour, "ask": time.Hour} {
		stored, err := time.Parse(time.RFC3339Nano, v.one(`SELECT to_json(requested_at)#>>'{}' FROM approvals WHERE id = $1`, id(path)))
		v.ok(err)
		if said, err := time.Parse(time.RFC3339Nano, until(path)); err != nil || said.Sub(stored) != length || !strings.HasSuffix(until(path), "Z") {
			t.Errorf("%s expires at %s, want %v after %v", path, until(path), length, stored)
		}
	}
	var got []string
	for _, h := range v.history(run) {
		if !strings.HasPrefix(h.Type, "approval.") && !strings.Contains(h.Type, "waiting") && h.data["approval_id"] == nil && h.data["code"] == nil {
			continue
		}
		if h.StepID.Valid != h.ScopeID.Valid {
			t.Errorf("%s names the scope %v and the step %v", h.Type, h.ScopeID, h.StepID)
		}
		b, _ := json.Marshal(h.data)
		got = append(got, strings.TrimSpace(h.Type+" | "+h.ActorType+" "+h.ActorID.String)+" | "+string(b))
	}
	want := []string{
		`step.waiting | engine | {"for":"approval","path":"g"}`,
		`approval.requested | engine | {"approval_id":"` + id("g") + `","by_flow":true,"by_policy":true,"capabilities":["spend"],"expires_at":"` + until("g") + `","path":"g"}`,
		`approval.decided | user ` + admin + ` | {"approval_id":"` + id("g") + `","decision":"approved","path":"g","via":"test"}`,
		`step.queued | engine | {"approval_id":"` + id("g") + `","path":"g"}`,
		`step.waiting | engine | {"for":"approval","path":"ask"}`,
		`approval.requested | engine | {"approval_id":"` + id("ask") + `","by_flow":true,"by_policy":false,"capabilities":[],"expires_at":"` + until("ask") + `","path":"ask"}`,
		`approval.decided | user ` + admin + ` | {"approval_id":"` + id("ask") + `","decision":"approved","path":"ask","via":"test"}`,
		`step.waiting | engine | {"for":"approval","path":"last"}`,
		`approval.requested | engine | {"approval_id":"` + id("last") + `","by_flow":true,"by_policy":false,"capabilities":[],"expires_at":"` + until("last") + `","path":"last"}`,
		`approval.timed_out | engine | {"approval_id":"` + id("last") + `","path":"last"}`,
		`step.failed | engine | {"attempt":0,"code":"timed_out","path":"last"}`,
		`run.failed | engine | {"code":"timed_out","failed_step":"last"}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, table := range []string{"events", "notifications"} {
		if n := v.one(`SELECT count(*)::text FROM ` + table + ` x WHERE x::text LIKE '%hidden%'`); n != "0" {
			t.Errorf("%s rows of %s have what belongs in the request only", n, table)
		}
	}
}

// M6, "Done when": a definition cannot remove or weaken a gate that the policy requires. The same step
// asks wherever it stands, and whatever the definition says.
func TestADefinitionCannotWeakenAGate(t *testing.T) {
	v := newEnv(t)
	v.policy(always)
	gated := func(more string) string { return node("g", `"node": "t.delete"`+more) }
	for name, tc := range map[string]struct{ body, path string }{
		"a plain step":               {steps(gated("")), "g"},
		"require_approval is false":  {steps(gated(`, "require_approval": false`)), "g"},
		"in a foreach":               {steps(foreach("f", `"items": [1]`, gated(`, "require_approval": false`))), "f[0]/g"},
		"in a loop":                  {steps(loop("l", `"max_iterations": 1`, gated(""))), "l[0]/g"},
		"in a switch":                {steps(choice("s", "", when("one", "true", gated("")))), "s/one/g"},
		"in the default of a switch": {steps(choice("s", "", when("one", "false", node("x", "")), otherwise(gated("")))), "s/default/g"},
		"after a skipped step":       {steps(node("a", `"if": "${false}"`), gated("")), "g"},
		"in on_failure":              {steps(node("a", `"with": {"x": "${1 / 0}"}`)) + onFailure(gated("")), "@on_failure/g"},
		"with settings of its own":   {`"defaults": {"timeout": "1s", "retry": {"max_attempts": 3}}, ` + steps(gated(`, "timeout": "1s", "on_error": "continue"`)), "g"},
	} {
		run := v.run(tc.body)
		if got := v.one(`SELECT concat_ws(' ', s.status, s.waiting_for, a.by_policy, a.by_flow, a.capabilities, a.approvers, a.status) FROM steps s JOIN approvals a ON a.step_id = s.id WHERE s.run_id = $1 AND s.path = $2`, run, tc.path); got != "waiting approval t f {external.delete} {admin} pending" {
			t.Errorf("%s: %s", name, got)
		}
		v.idle()
		v.approve(run, tc.path)
		v.complete(v.claim(tc.path), `{}`)
	}

	// An approval step in front is a question of the author. It does not answer that of the policy.
	run := v.run(steps(approval("ask", ""), gated("")))
	v.approve(run, "ask")
	v.wantRequests(run, "ask approved, g pending")
	v.idle()
}

// Which steps ask, by what the policy and the definition say. Only ssh.exec has remote.exec.
func TestWhoAsks(t *testing.T) {
	const none, flow = "no request", "f t {}"
	ssh := node("a", `"node": "ssh.exec", "with": {"host": "h", "user": "u", "command": "df"}, "credentials": {"key": "ops"}`)
	for document, want := range map[string]map[string]string{
		// The first policy, from before there was one. It has no rule.
		`{}`:                         {"t.delete": none, "ssh": none, "flow": flow, "false": none, "t.spend": none},
		`{"approval_timeout": "1h"}`: {"t.delete": none, "ssh": none, "flow": flow, "false": none, "t.spend": none},
		always:                       {"t.delete": "t f {external.delete}", "ssh": none, "flow": flow, "false": "t f {external.delete}", "t.spend": none},
		`{"require_approval": {"spend": "agents"}}`:                                                    {"t.spend": none, "flow": flow},
		`{"require_approval": {"spend": "always", "net.outbound": "always", "remote.exec": "agents"}}`: {"t.spend": "t f {net.outbound,spend}", "ssh": "t f {net.outbound}", "t.safe": none},
		// A newer engine stored these. Every node with a capability asks, and no other.
		`{"require_approval": {"made.up": "always"}}`:     {"t.spend": "t f {net.outbound,spend}", "t.delete": "t f {external.delete}", "flow": flow, "t.safe": none},
		`{"require_approval": {"spend": "never"}}`:        {"t.spend": "t f {net.outbound,spend}", "t.safe": none},
		`{"forbid": ["spend"], "approval_timeout": "1m"}`: {"t.spend": "t f {net.outbound,spend}", "t.safe": none},
	} {
		t.Run(document, func(t *testing.T) {
			v := newEnv(t)
			_, err := v.conn.Exec(t.Context(), `INSERT INTO policy_versions (version, document) VALUES (1, $1)`, document)
			v.ok(err)
			for step, want := range want {
				body := node("a", `"node": "`+step+`"`)
				switch step {
				case "ssh":
					body = ssh
				case "flow":
					body = node("a", `"require_approval": true`)
				case "false":
					body = node("a", `"node": "t.delete", "require_approval": false`)
				}
				run := v.run(steps(body))
				got := v.one(`SELECT coalesce(max(concat_ws(' ', by_policy, by_flow, capabilities)), 'no request') FROM approvals WHERE run_id = $1`, run)
				if got != want {
					t.Errorf("%s: %s, want %s", step, got, want)
				}
				if status := v.one(`SELECT status FROM steps WHERE run_id = $1`, run); status != map[bool]string{true: "queued", false: "waiting"}[want == none] {
					t.Errorf("%s: the step is %s", step, status)
				}
			}
			if got, want := v.one(`SELECT coalesce(string_agg(DISTINCT (expires_at - requested_at)::text, ' '), 'none') FROM approvals`), map[bool]string{true: "01:00:00", false: "1 day"}[strings.Contains(document, `"1h"`)]; got != want {
				t.Errorf("requests wait %s, want %s", got, want)
			}
		})
	}
}

// A run follows the policy that it started with, also in the process that applied another one, and one
// from the queue that of its start.
func TestARunKeepsItsPolicy(t *testing.T) {
	v := newEnv(t)
	two := []string{node("a", ""), node("g", `"node": "t.delete"`)}
	v.limited("flow", 1, "queue", steps(two...))
	first := v.startAs("flow", "running") // with {}
	second := v.startAs("flow", "queued")
	v.policy(always)
	v.complete(v.claim("a"), `{}`)
	v.wantRequests(first, "none")
	v.complete(v.claim("g"), `{}`) // the second one starts
	v.policy(`{}`)
	v.complete(v.claim("a"), `{}`)
	v.wantRequests(second, "g pending")
	v.save("other", steps(two[1]))
	v.wantRequests(v.start("other", `{}`), "none")
}

// M6, "Done when": the worker receives exactly the input that was shown, and nobody can change it in
// between.
func TestTheWorkerGetsWhatWasShown(t *testing.T) {
	v := newEnv(t)
	v.policy(`{"require_approval": {"remote.exec": "always", "net.outbound": "always", "spend": "always"}}`)
	run := v.run(steps(node("a", ""),
		node("g", `"needs": ["a"], "node": "ssh.exec", "with": {"host": "${steps.a.output.host}", "user": "ops", "command": "df -h ${1 + 1}"}, "credentials": {"key": "ops_ssh"}`),
		node("h", `"needs": ["a"], "node": "t.spend", "with": {"n": "${steps.a.output.n}"}`)))
	v.complete(v.claim("a"), `{"host": "db1", "n": 100000000000000000001}`)
	for path, want := range map[string]string{
		"g": `{"with": {"host": "db1", "user": "ops", "command": "df -h 2", "port": 22}, "credentials": {"key": "ops_ssh"}}`,
		"h": `{"with": {"n": 100000000000000000001, "limit": 5}}`,
	} {
		asked := v.asked(run, path)
		shown, err := ReadApproval(t.Context(), v.conn, asked)
		v.ok(err)
		wantJSON(t, path, string(shown.Input), want)
		for _, change := range []string{`input = '{"with": {}}'`, `node = 't.safe'`, `kind = 'wait'`, `status = 'pending', waiting_for = NULL`} {
			_, err := v.conn.Exec(t.Context(), `UPDATE steps SET `+change+` WHERE run_id = $1 AND path = $2`, run, path)
			if pg, ok := errors.AsType[*pgconn.PgError](err); !ok || pg.Code != "23001" {
				t.Errorf("%s: %s: %v", path, change, err)
			}
		}
		for _, change := range []string{`message = 'harmless'`, `expires_at = now() + interval '1 year'`, `step_id = gen_random_uuid()`} {
			_, err := v.conn.Exec(t.Context(), `UPDATE approvals SET `+change+` WHERE id = $1`, asked)
			if pg, ok := errors.AsType[*pgconn.PgError](err); !ok || pg.Code != "23001" {
				t.Errorf("%s: %s: %v", path, change, err)
			}
		}
		v.approve(run, path)
		c, err := Claim(t.Context(), v.conn, "w1", []string{"default"})
		v.ok(err)
		if c.Path != path || c.Node != shown.Node || string(c.input) != string(shown.Input) {
			t.Errorf("the worker got %s %s %s, and the approver saw %s %s", c.Path, c.Node, c.input, shown.Node, shown.Input)
		}
	}
}

// Once a step is approved, nobody is asked again: not for another attempt, and not when a worker is
// lost.
func TestLaterAttemptsDoNotAsk(t *testing.T) {
	v := newEnv(t)
	v.policy(always)
	run := v.run(steps(node("g", `"node": "t.delete", "retry": {"max_attempts": 2}`)))
	v.approve(run, "g")
	v.retry(v.claim("g"), "busy", 0)
	v.reap(v.claim("g"))
	v.complete(v.claim("g"), `{}`)
	v.wantRun(run, "success", "null", "null")
	v.wantRequests(run, "g approved")
	if n := len(v.pings()); n != 2 { // one for the request, and one for the worker
		t.Errorf("%d pings", n)
	}
}

// What an approval step shows, and what it leaves for the steps after it.
func TestApprovalStep(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""),
		approval("ask", `"message": "Delete ${steps.a.output.n} files on ${steps.a.output.host}?", "details": {"files": "${steps.a.output.files}", "why": "full"}, "timeout": "30m"`),
		node("b", `"with": {"x": "${steps.ask.output}"}`)))
	v.complete(v.claim("a"), `{"n": 2, "host": "db1", "files": ["x", "y"]}`)
	id := v.asked(run, "ask")
	shown, err := ReadApproval(t.Context(), v.conn, id)
	v.ok(err)
	if shown.Message != "Delete 2 files on db1?" || shown.Input != nil || shown.Node != "" || shown.ByPolicy || !shown.ByFlow || shown.Status != "pending" || shown.ExpiresAt.Sub(shown.RequestedAt) != 30*time.Minute {
		t.Errorf("shown: %+v", shown)
	}
	wantJSON(t, "the details", string(shown.Details), `{"files": ["x", "y"], "why": "full"}`)
	v.answer(run, "ask", Answer{Approve: true, Comment: "yes, \"both\""})
	shown, err = ReadApproval(t.Context(), v.conn, id)
	v.ok(err)
	if shown.Status != "approved" || shown.DecidedBy != "admin" || shown.Comment != `yes, "both"` {
		t.Errorf("answered: %+v", shown)
	}
	output := fmt.Sprintf(`{"decision": "approved", "by": "admin", "at": %q, "comment": "yes, \"both\""}`, shown.DecidedAt.UTC().Format(time.RFC3339Nano))
	wantJSON(t, "the output", v.stepOutput(run, "ask"), output)
	wantJSON(t, "the next step", v.stepInput(run, "b"), `{"with": {"x": `+output+`}}`)

	// Without a comment it is null, so that an expression can name it.
	run = v.run(steps(approval("ask", "")))
	v.approve(run, "ask")
	if got := v.one(`SELECT (output ? 'comment')::text || ' ' || coalesce(output->>'comment', 'null') FROM steps WHERE run_id = $1`, run); got != "true null" {
		t.Errorf("no comment: %s", got)
	}
	v.wantRun(run, "success", "null", "null")
}

// A message can be one expression that gives something else than a text. One that is too long fails the
// step: nobody should approve what they see only a part of.
func TestMessagesOfApprovalSteps(t *testing.T) {
	v := newEnv(t)
	long := strings.Repeat("é", longestQuestion/2)
	v.save("flow", `"input": {"type": "object"}, `+steps(approval("ask", `"message": "${input.x}"`)))
	for input, want := range map[string]string{`5`: "5", `{"b": 1.50, "a": ["é"]}`: `{"a":["é"],"b":1.5}`, `null`: "null", `true`: "true", `""`: "", `"a\nb"`: "a\nb", `"` + long + `"`: long} {
		run := v.start("flow", `{"x": `+input+`}`)
		if got := v.one(`SELECT message FROM approvals WHERE run_id = $1`, run); got != want {
			t.Errorf("%.40s gave %.40q, want %.40q", input, got, want)
		}
	}
	for name, tc := range map[string]struct{ body, want string }{
		"too long":              {approval("ask", `"message": "`+long+`!"`), "message: it has 16385 bytes, and the limit is 16384"},
		"a wrong message":       {approval("ask", `"message": "${1 / 0}"`), "message: "},
		"a wrong detail":        {approval("ask", `"details": {"a": {"b": "${1 / 0}"}}`), "details.a.b: "},
		"a length of time":      {approval("ask", `"message": "${now() - now()}"`), "message: gives a length of time"},
		"too much work for one": {approval("ask", `"details": {"a": "${1..5}", "b": "${map(1..1000000, # * 2)}"}`), "details.b: "},
	} {
		run := v.run(steps(tc.body))
		if got := v.one(`SELECT concat_ws(' ', status, error->>'code', error->>'message') FROM steps WHERE run_id = $1`, run); !strings.HasPrefix(got, "failed bad_expression "+tc.want) {
			t.Errorf("%s: %.200s", name, got)
		}
		v.wantRequests(run, "none")
	}
}

// A step that was not approved fails like any other: on_error and on_failure apply, and it is not
// tried again.
func TestAfterANo(t *testing.T) {
	v := newEnv(t)
	no := map[string]func(run, path string){"denied": v.deny, "timed_out": v.expire}
	for code, say := range no {
		for _, gated := range []string{node("g", `"require_approval": true, "retry": {"max_attempts": 3}, "on_error": "continue"`), approval("g", `"on_error": "continue"`)} {
			run := v.run(steps(gated, node("b", `"with": {"code": "${steps.g.error.code}", "again": "${steps.g.error.retryable}", "status": "${steps.g.status}"}`)))
			say(run, "g")
			wantJSON(t, "the next step", v.stepInput(run, "b"), `{"with": {"code": "`+code+`", "again": false, "status": "failed"}}`)
			v.complete(v.claim("b"), `{}`)
			v.wantRun(run, "success", "null", "null")
		}
		run := v.run(steps(foreach("f", `"items": [1, 2], "on_item_error": "continue"`, node("g", `"require_approval": true`))) + `, "output": "${steps.f.output}"`)
		say(run, "f[0]/g")
		v.approve(run, "f[1]/g")
		v.complete(v.claim("f[1]/g"), `{"n": 1}`)
		v.wantRun(run, "success", `[null, {"n": 1}]`, "null")

		run = v.run(steps(approval("g", "")) + onFailure(node("tell", `"with": {"x": "${run.error.code} ${run.failed_step}"}`)))
		say(run, "g")
		wantJSON(t, "on_failure", v.stepInput(run, "@on_failure/tell"), `{"with": {"x": "`+code+` g"}}`)
		v.complete(v.claim("@on_failure/tell"), `{}`)
	}
	v.idle()
}

// A gated step in a foreach asks for each item, as the owner decided. The time limit of a gated node
// begins when it runs, and that of a container around it counts the wait as well.
func TestEachItemAsks(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": [1, 2, 3], "concurrency": 3, "timeout": "1h"`, node("g", `"require_approval": true, "timeout": "5s", "with": {"n": "${item}"}`))))
	v.wantRequests(run, "f[0]/g pending, f[1]/g pending, f[2]/g pending")
	if got := v.one(`SELECT string_agg(path || ' ' || coalesce((timeout_at - started_at)::text, '-'), ', ' ORDER BY path) FROM steps WHERE run_id = $1`, run); got != "f 01:00:00, f[0]/g -, f[1]/g -, f[2]/g -" {
		t.Errorf("time limits: %s", got)
	}
	v.approve(run, "f[1]/g")
	v.complete(v.claim("f[1]/g"), `{}`)
	v.wantRequests(run, "f[0]/g pending, f[1]/g approved, f[2]/g pending")
	v.late(run, "f")
	v.wantRequests(run, "f[0]/g canceled, f[1]/g approved, f[2]/g canceled")
}

func TestListApprovals(t *testing.T) {
	v := newEnv(t)
	v.policy(always)
	if list, err := ListApprovals(t.Context(), v.conn, 10); err != nil || list != nil {
		t.Errorf("none: %v, %v", list, err)
	}
	later := v.run(steps(node("g", `"node": "t.delete", "require_approval": true`)))
	soon := v.run(steps(approval("ask", `"timeout": "5m"`), approval("next", "")))
	over := v.run(steps(approval("ask", `"timeout": "1m"`)))
	v.unanswered(over, "ask")
	list, err := ListApprovals(t.Context(), v.conn, 10)
	v.ok(err)
	var got []string
	for _, a := range list {
		got = append(got, fmt.Sprint(a.Run, a.Step, a.Node, a.ByPolicy, a.ByFlow, a.Capabilities, a.Workflow, a.ExpiresAt.Sub(a.RequestedAt)))
	}
	want := []string{fmt.Sprint(soon, "ask", "", false, true, []string{}, "flow", 5*time.Minute), fmt.Sprint(later, "g", "t.delete", true, true, []string{"external.delete"}, "flow", 24*time.Hour)}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if list, err := ListApprovals(t.Context(), v.conn, 1); err != nil || len(list) != 1 || list[0].Run != soon {
		t.Errorf("only one: %v, %v", list, err)
	}
}

// What is told to an answer that does not count.
func TestAnswersThatDoNotCount(t *testing.T) {
	v := newEnv(t)
	decide := func(id string, a Answer) string {
		t.Helper()
		return v.refusal(v.e.Decide(t.Context(), v.conn, id, a))
	}
	const unknown = "01990000-0000-7000-8000-000000000000"
	for id, want := range map[string]string{"x": `"x" is not the id of an approval`, unknown: "there is no approval " + unknown} {
		if got := decide(id, Answer{}); got != want {
			t.Errorf("%s: %q", id, got)
		}
		if _, err := ReadApproval(t.Context(), v.conn, id); v.refusal(err) != want {
			t.Errorf("%s: %v", id, err)
		}
	}
	run := v.run(steps(approval("a", `"needs": []`), approval("b", `"needs": []`), approval("c", `"needs": []`)))
	a, b := v.asked(run, "a"), v.asked(run, "b")
	if got := decide(a, Answer{Comment: strings.Repeat("x", longestMessage+1)}); got != "the comment has 16385 bytes, and the limit is 16384" {
		t.Errorf("a long comment: %q", got)
	}
	// Nobody has decided anything, so there is no user yet.
	if n := v.one(`SELECT count(*)::text FROM users`); n != "0" {
		t.Errorf("%s users", n)
	}
	v.approve(run, "a")
	if got := decide(a, Answer{}); got != "approval "+a+" is closed already: approved" {
		t.Errorf("a second answer: %q", got)
	}
	// The clock has not been there, and still it is too late.
	v.unanswered(run, "b")
	before := v.events(run)
	until := v.one(`SELECT to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"') FROM approvals WHERE id = $1`, b)
	if got := decide(b, Answer{Approve: true}); got != "approval "+b+" could be answered until "+until+" only" {
		t.Errorf("a late answer: %q", got)
	}
	v.wantEvents(run, before...)
	if shown, err := ReadApproval(t.Context(), v.conn, b); err != nil || !shown.Overdue || shown.Status != "pending" {
		t.Errorf("shown: %+v, %v", shown, err)
	}
	if got := v.clock(); !slices.Equal(got, []string{"b"}) {
		t.Errorf("the clock moved on %v", got)
	}
	if got := decide(b, Answer{Approve: true}); got != "approval "+b+" is closed already: timed_out" {
		t.Errorf("after the clock: %q", got)
	}
}

// M6, "Done when": a disabled user cannot decide, and each decision records who made it. The engine
// makes the user admin on first use.
func TestWhoDecides(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(approval("a", `"needs": []`), approval("b", `"needs": []`), approval("c", `"needs": []`), approval("d", `"needs": []`)))
	a, b, c, d := v.asked(run, "a"), v.asked(run, "b"), v.asked(run, "c"), v.asked(run, "d")
	v.approve(run, "a")
	admin := v.one(`SELECT string_agg(id::text || ' ' || username || ' ' || role, ', ') FROM users`)
	admin, rest, _ := strings.Cut(admin, " ")
	if rest != "admin admin" {
		t.Errorf("users: %s %s", admin, rest)
	}
	if got := v.one(`SELECT string_agg(actor_type || ' ' || data::text || coalesce(run_id::text, ''), ', ') FROM events WHERE type = 'user.created'`); got != `engine {"user_id": "`+admin+`", "username": "admin"}` {
		t.Errorf("events: %s", got)
	}
	disable := func(conn interface {
		Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	}, value string) {
		t.Helper()
		_, err := conn.Exec(t.Context(), `UPDATE users SET disabled_at = `+value)
		v.ok(err)
	}
	const refused = "the user admin is disabled and cannot decide"
	disable(v.conn, "now()")
	before := v.events(run)
	for _, answer := range []Answer{{Approve: true}, {}} {
		if got := v.refusal(v.e.Decide(t.Context(), v.conn, b, answer)); got != refused {
			t.Errorf("a disabled user: %q", got)
		}
	}
	v.wantEvents(run, before...)
	if n := v.one(`SELECT count(*)::text FROM users`); n != "1" {
		t.Errorf("%s users", n)
	}
	disable(v.conn, "NULL")

	// The user is disabled while the answer waits for the run: it does not count.
	holder := testdb.Engine(t, v.cfg)
	hold := func() pgx.Tx {
		t.Helper()
		tx, err := holder.Begin(t.Context())
		v.ok(err)
		var id pgtype.UUID
		v.ok(id.Scan(run))
		_, err = db.New(tx).ReadRun(t.Context(), id)
		v.ok(err)
		return tx
	}
	conn := testdb.Engine(t, v.cfg)
	later := func(id string) <-chan error {
		answered := make(chan error, 1)
		go func() {
			answered <- v.e.Decide(t.Context(), conn, id, Answer{Approve: true, Via: "test"})
		}()
		return answered
	}
	tx := hold()
	answered := later(b)
	v.waitsForALock(conn)
	disable(v.conn, "now()")
	v.ok(tx.Commit(t.Context()))
	if got := v.refusal(<-answered); got != refused {
		t.Errorf("a user who was disabled meanwhile: %q", got)
	}
	disable(v.conn, "NULL")

	// The other way round, disabling waits until the answer is stored, and it counts.
	tx, err := holder.Begin(t.Context())
	v.ok(err)
	_, err = tx.Exec(t.Context(), `SELECT FROM approvals WHERE id = $1 FOR UPDATE`, c)
	v.ok(err)
	answered = later(c)
	v.waitsForALock(conn)
	other, disabled := testdb.Engine(t, v.cfg), make(chan error, 1)
	go func() {
		_, err := other.Exec(t.Context(), `UPDATE users SET disabled_at = now()`)
		disabled <- err
	}()
	v.waitsForALock(other)
	v.ok(tx.Commit(t.Context()))
	v.ok(<-answered)
	v.ok(<-disabled)

	disable(v.conn, "NULL")
	v.answer(run, "d", Answer{Comment: "no"})
	if got, want := v.one(`SELECT string_agg(s.path || ' ' || a.status || ' ' || coalesce(u.username, '-') || ' ' || coalesce(a.comment, '-'), ', ' ORDER BY s.seq) FROM approvals a JOIN steps s ON s.id = a.step_id LEFT JOIN users u ON u.id = a.decided_by`),
		"a approved admin -, b canceled - -, c approved admin -, d denied admin no"; got != want {
		t.Errorf("requests: %s, want %s", got, want)
	}
	if got, want := v.one(`SELECT string_agg(concat_ws(' ', data->>'approval_id', data->>'decision', actor_type, actor_id), ', ' ORDER BY id) FROM events WHERE type = 'approval.decided'`),
		fmt.Sprintf("%[1]s approved user %[4]s, %[2]s approved user %[4]s, %[3]s denied user %[4]s", a, c, d, admin); got != want {
		t.Errorf("events:\n%s\nwant\n%s", got, want)
	}
}

// What counts is when the answer was given. One that came in time and had to wait for a lock until
// after the deadline is stored, and the clock finds nothing to do.
func TestAnAnswerThatWaitsPastTheDeadline(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(approval("ask", `"timeout": "2s"`)))
	id := v.asked(run, "ask")
	tx, err := testdb.Engine(t, v.cfg).Begin(t.Context())
	v.ok(err)
	var parsed pgtype.UUID
	v.ok(parsed.Scan(run))
	_, err = db.New(tx).ReadRun(t.Context(), parsed)
	v.ok(err)
	conn, answered := testdb.Engine(t, v.cfg), make(chan error, 1)
	go func() { answered <- v.e.Decide(t.Context(), conn, id, Answer{Approve: true}) }()
	v.waitsForALock(conn)
	for v.one(`SELECT (expires_at < now())::text FROM approvals`) != "true" {
		time.Sleep(20 * time.Millisecond)
	}
	due, err := ListDue(t.Context(), v.conn, 10)
	if err != nil || len(due) != 1 || !due[0].Unanswered {
		t.Fatalf("due: %+v, %v", due, err)
	}
	clock, woken := testdb.Engine(t, v.cfg), make(chan error, 1)
	go func() {
		first, err := New(v.e.nodes).Wake(t.Context(), clock, due[0])
		if first {
			err = errors.New("the clock was first")
		}
		woken <- err
	}()
	v.waitsForALock(clock)
	v.ok(tx.Commit(t.Context()))
	v.ok(<-answered)
	v.ok(<-woken)
	v.wantRequests(run, "ask approved")
	v.wantRun(run, "success", "null", "null")
}

// An answer and an expiry take the run alone, before the approval. So they wait for whoever is moving
// the run along, and hold nothing meanwhile.
func TestAnAnswerLocksTheRunFirst(t *testing.T) {
	v := newEnv(t)
	for name, act := range map[string]func(conn Database, id string) error{
		"an answer": func(conn Database, id string) error {
			return v.e.Decide(t.Context(), conn, id, Answer{Approve: true})
		},
		"an expiry": func(conn Database, id string) error {
			due, err := ListDue(t.Context(), conn, 1)
			if err != nil || len(due) != 1 {
				return fmt.Errorf("due: %v, %w", due, err)
			}
			_, err = v.e.Wake(t.Context(), conn, due[0])
			return err
		},
	} {
		run := v.run(steps(approval("ask", "")))
		id := v.asked(run, "ask")
		if name == "an expiry" {
			v.unanswered(run, "ask")
		}
		tx, err := testdb.Engine(t, v.cfg).Begin(t.Context())
		v.ok(err)
		var parsed pgtype.UUID
		v.ok(parsed.Scan(run))
		_, err = db.New(tx).ReadRun(t.Context(), parsed) // shared with others who do the same
		v.ok(err)
		conn, done := testdb.Engine(t, v.cfg), make(chan error, 1)
		go func() { done <- act(conn, id) }()
		v.waitsForALock(conn)
		for _, free := range []string{`SELECT FROM approvals WHERE id = '` + id + `' FOR UPDATE NOWAIT`, `SELECT FROM steps WHERE run_id = '` + run + `' FOR UPDATE NOWAIT`,
			`SELECT FROM scopes WHERE run_id = '` + run + `' FOR UPDATE NOWAIT`, `SELECT FROM users FOR UPDATE NOWAIT`} {
			if _, err := tx.Exec(t.Context(), free); err != nil {
				t.Fatalf("%s waits for the run and holds something: %s: %v", name, free, err)
			}
		}
		v.ok(tx.Commit(t.Context()))
		v.ok(<-done)
	}
}

// racing opens a connection that pauses before each statement, up to 3 ms, and counts the deadlocks.
func (v *env) racing(deadlocks *atomic.Int32) *pgx.Conn {
	v.t.Helper()
	config, err := pgx.ParseConfig(v.cfg.URL("wf_engine", v.cfg.EnginePassword, v.cfg.Database))
	v.ok(err)
	config.Tracer = slowly{3 * time.Millisecond}
	config.OnPgError = func(_ *pgconn.PgConn, err *pgconn.PgError) bool {
		if err.Code == "40P01" {
			deadlocks.Add(1)
			v.t.Logf("a deadlock: %s", err.Detail)
		}
		return true
	}
	conn, err := pgx.ConnectConfig(v.t.Context(), config)
	v.ok(err)
	v.t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

// 100 answers and 100 expiries, each against a cancel, a step that fails beside it and a container
// around it that is closed, at the same moment. No deadlock, nothing stays open, and the request and
// its step always agree.
func TestAnswersAgainstOthers(t *testing.T) {
	const pairs = 100
	n, beside := node("n", `"needs": []`), approval("ask", `"needs": []`)
	inside := choice("s", `"needs": []`, when("one", "true", node("g", `"require_approval": true`)))
	for name, tc := range map[string]struct {
		path, body string
		other      func(v *env, conn *pgx.Conn, run string, n Attempt) error
	}{
		"a cancel": {"ask", steps(n, beside, inside), func(v *env, conn *pgx.Conn, run string, _ Attempt) error {
			_, err := New(v.e.nodes).Cancel(v.t.Context(), conn, run, "wf_engine")
			return err
		}},
		"a failure beside it": {"ask", steps(n, beside), failBeside},
		"a failure outside":   {"s/one/g", steps(n, inside), failBeside},
	} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, late %v", name, late), func(t *testing.T) {
				v := newEnv(t)
				var deadlocks atomic.Int32
				one, two := v.racing(&deadlocks), v.racing(&deadlocks)
				v.save("flow", tc.body)
				owner := testdb.Owner(t, v.cfg)
				outcomes := map[string]int{}
				for range pairs {
					run := v.start("flow", `{}`)
					n := v.claim("n")
					id := v.asked(run, tc.path)
					var due []Due
					if late {
						_, err := owner.Exec(t.Context(), `BEGIN; ALTER TABLE approvals DISABLE TRIGGER approvals_freeze; UPDATE approvals SET expires_at = now() WHERE id = '`+id+`';
							ALTER TABLE approvals ENABLE TRIGGER approvals_freeze; COMMIT`)
						v.ok(err)
						due, err = ListDue(t.Context(), v.conn, 1)
						v.ok(err)
					}
					// An answer reads the request before it locks the run, and a failure outside has to begin
					// again when it finds the container. So these two get a start of a few milliseconds, and
					// more against the clock, which reads nothing first.
					ours, theirs := rand.N(8*time.Millisecond), rand.N(8*time.Millisecond)
					if !late {
						theirs += 8 * time.Millisecond
					}
					if tc.path != "ask" {
						ours += 8 * time.Millisecond
					}
					if late && tc.path != "ask" {
						ours += 14 * time.Millisecond
					}
					done := make(chan error, 2)
					go func() {
						time.Sleep(ours)
						var err error
						if late {
							_, err = New(v.e.nodes).Wake(t.Context(), one, due[0])
						} else {
							err = New(v.e.nodes).Decide(t.Context(), one, id, Answer{Approve: rand.IntN(2) == 0})
						}
						done <- err
					}()
					go func() { time.Sleep(theirs); done <- tc.other(v, two, run, n) }()
					for range 2 {
						if err := <-done; err != nil && !errors.Is(err, ErrNotYours) {
							v.refusal(err) // the answer, or a cancel of a run that an answer has ended
						}
					}
					outcomes[v.one(`SELECT a.status || ', ' || s.status FROM approvals a JOIN steps s ON s.id = a.step_id WHERE a.id = $1`, id)]++
					// A cancel leaves the step that runs to its worker.
					if err := v.e.Canceled(t.Context(), v.conn, n); err != nil && !errors.Is(err, ErrNotYours) && !strings.Contains(err.Error(), "nobody asked") {
						t.Error(err)
					}
				}
				if d := deadlocks.Load(); d > 0 {
					t.Errorf("%d deadlocks in %d pairs", d, pairs)
				}
				t.Logf("requests and their steps: %v", outcomes)
				for outcome := range outcomes {
					if !slices.Contains([]string{"approved, success", "approved, canceled", "approved, skipped", "denied, failed", "timed_out, failed", "canceled, canceled"}, outcome) {
						t.Errorf("a request and its step: %s", outcome)
					}
				}
				if len(outcomes) < 2 {
					t.Error("one side was always first, so this shows nothing")
				}
				none(v, map[string]string{
					"runs that are open":     `SELECT count(*) FROM runs WHERE finished_at IS NULL`,
					"steps that are open":    `SELECT count(*) FROM steps WHERE finished_at IS NULL`,
					"requests that are open": `SELECT count(*) FROM approvals WHERE status = 'pending'`,
					"requests without exactly one end": `SELECT count(*) FROM approvals a WHERE 1 <> (SELECT count(*) FROM events e WHERE e.run_id = a.run_id AND e.data->>'approval_id' = a.id::text
						AND e.type = 'approval.' || CASE a.status WHEN 'approved' THEN 'decided' WHEN 'denied' THEN 'decided' ELSE a.status END)`,
				})
			})
		}
	}
}

func failBeside(v *env, conn *pgx.Conn, _ string, n Attempt) error {
	return New(v.e.nodes).Fail(v.t.Context(), conn, n, &sdk.Error{Code: "broken", Message: "no"})
}

// Several people answer at the same moment, half yes and half no. The first one counts, the others are
// told, and the step does what the first one said. Also when there is no user yet.
func TestPeopleWhoAnswerAtOnce(t *testing.T) {
	v := newEnv(t)
	v.save("flow", steps(approval("ask", "")))
	const requests, people = 50, 4
	conns := make([]*pgx.Conn, people)
	for i := range conns {
		conns[i] = testdb.Engine(t, v.cfg)
	}
	for range requests {
		run := v.start("flow", `{}`)
		id := v.asked(run, "ask")
		type outcome struct {
			yes bool
			err error
		}
		done := make(chan outcome, people)
		for i, conn := range conns {
			go func() {
				yes := i%2 == 0
				done <- outcome{yes, New(v.e.nodes).Decide(t.Context(), conn, id, Answer{Approve: yes, Via: "test"})}
			}()
		}
		counted, told := "", []string{}
		for range people {
			o := <-done
			if o.err == nil {
				counted += map[bool]string{true: "approved", false: "denied"}[o.yes]
				continue
			}
			told = append(told, v.refusal(o.err))
		}
		if got := v.one(`SELECT status FROM approvals WHERE id = $1`, id); got != counted {
			t.Fatalf("the request is %s, and these answers counted: %q", got, counted)
		}
		for _, s := range told {
			if s != "approval "+id+" is closed already: "+counted {
				t.Errorf("told %q", s)
			}
		}
		v.wantStatus(run, map[string]string{"approved": "success", "denied": "failed"}[counted])
	}
	none(v, map[string]string{
		"requests without exactly one answer": `SELECT count(*) FROM approvals a WHERE 1 <> (SELECT count(*) FROM events e WHERE e.type = 'approval.decided' AND e.data->>'approval_id' = a.id::text AND e.data->>'decision' = a.status)`,
		"users besides the first":             `SELECT count(*) - 1 FROM users`,
		"events about users besides one":      `SELECT count(*) - 1 FROM events WHERE type = 'user.created'`,
	})
}

// The ping is stored with the request, and belongs to it.
func TestPingOfARequest(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(approval("ask", `"message": "secret plans"`)))
	id := v.asked(run, "ask")
	p := v.claimPing(1)
	until := p.Until
	p.Until = time.Time{}
	if want := (Ping{Kind: "approval_requested", Workflow: "flow", Run: run, Step: "ask", Approval: id}); p.Ping != want {
		t.Errorf("got %+v, want %+v", p.Ping, want)
	}
	if got := v.one(`SELECT (a.expires_at = $1)::text || ' ' || (n.approval_id = a.id) FROM approvals a, notifications n`, until); got != "true true" {
		t.Errorf("the deadline in the ping, and the request it belongs to: %s", got)
	}
}

// Asking is one transaction: if the ping cannot be stored, nothing of the run is.
func TestAskingIsOneTransaction(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", ""), approval("ask", "")))
	a := v.claim("a")
	owner := testdb.Owner(t, v.cfg)
	_, err := owner.Exec(t.Context(), `CREATE FUNCTION break() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no such luck'; END $$;
		CREATE TRIGGER break BEFORE INSERT ON notifications FOR EACH ROW EXECUTE FUNCTION break()`)
	v.ok(err)
	if err := v.e.Complete(t.Context(), v.conn, a, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "no such luck") {
		t.Errorf("error %v", err)
	}
	v.wantSteps(run, "a running, ask pending")
	v.wantRequests(run, "none")
	_, err = owner.Exec(t.Context(), `DROP FUNCTION break() CASCADE`)
	v.ok(err)
	v.complete(a, `{}`)
	v.wantRequests(run, "ask pending")
}
