package run

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
)

const openHook = `"triggers": [{"id": "h", "type": "webhook", "path": "/x", "auth": {"type": "none"}, "input": {"by": "hook"}}], `

func (v *env) hook() *Hook {
	v.t.Helper()
	h, err := v.e.FindHook(v.t.Context(), v.conn, "POST", "/x")
	v.ok(err)
	if h == nil {
		v.t.Fatal("there is no webhook")
	}
	return h
}

func (v *env) receive(body, delivery string) (s Started, repeated bool) {
	v.t.Helper()
	h := v.hook()
	input, err := h.Input([]byte(body))
	v.ok(err)
	s, repeated, err = v.e.Receive(v.t.Context(), v.conn, h, input, delivery)
	v.ok(err)
	return s, repeated
}

// The run has the trigger's input, its lane is the usual one, and the log names the trigger.
func TestRunOfAWebhook(t *testing.T) {
	v := newEnv(t)
	v.save("flow", openHook+steps(node("a", `"with": {"type": "${trigger.type}", "id": "${trigger.id}", "slot": "${trigger.scheduled_for}", "n": "${input.n}", "by": "${input.by}"}`)))
	s, repeated := v.receive(`{"n": 5, "by": "me"}`, "one")
	if s.Status != "running" || repeated {
		t.Errorf("%+v, repeated: %v", s, repeated)
	}
	if got, want := v.one(`SELECT concat_ws(' ', id, trigger_id, dedupe_key, lane, status, scheduled_for IS NULL, input) FROM runs`),
		s.ID+` h hook:flow:h:one default running t {"n": 5, "by": "hook"}`; got != want {
		t.Errorf("stored %s, want %s", got, want)
	}
	first := v.history(s.ID)[0]
	if first.Type != "run.created" || first.ActorType != "trigger" || first.ActorID.String != "h" ||
		!reflect.DeepEqual(first.data, map[string]any{"workflow_id": "flow", "version": 1.0, "status": "running"}) {
		t.Errorf("the first event: %+v", first)
	}
	wantJSON(t, "the input of the step", v.stepInput(s.ID, "a"), `{"with": {"type": "webhook", "id": "h", "slot": null, "n": 5, "by": "hook"}}`)

	// The same delivery again, while the run goes on and when it is over.
	again, repeated := v.receive(`{"n": 6}`, "one")
	if again != (Started{ID: s.ID, Status: "running"}) || !repeated {
		t.Errorf("the repeat: %+v, %v", again, repeated)
	}
	v.complete(v.claim("a"), `{}`)
	if again, _ := v.receive(`{}`, "one"); again != (Started{ID: s.ID, Status: "success"}) {
		t.Errorf("the repeat after the end: %+v", again)
	}
	v.wantEvents(s.ID, "run.created", "scope.opened", "step.queued a", "step.claimed a", "step.succeeded a", "scope.succeeded", "run.succeeded")

	// Without an id each call is a new one, as is another id.
	v.receive(`{}`, "")
	v.receive(`{}`, "")
	v.receive(`{}`, "two")
	if n := v.one(`SELECT count(*)::text FROM runs`); n != "4" {
		t.Errorf("%s runs, want 4", n)
	}
}

func TestFindHook(t *testing.T) {
	v := newEnv(t)
	find := func(method, path string) string {
		t.Helper()
		h, err := v.e.FindHook(t.Context(), v.conn, method, path)
		v.ok(err)
		if h == nil {
			return "none"
		}
		return h.Workflow + "/" + h.Trigger.ID
	}
	v.save("flow", openHook+steps(node("a", "")))
	if got := []string{find("POST", "/x"), find("PUT", "/x"), find("POST", "/y")}; !slices.Equal(got, []string{"flow/h", "none", "none"}) {
		t.Errorf("found %v", got)
	}
	v.exec(`UPDATE workflows SET enabled = false`)
	if got := find("POST", "/x"); got != "none" {
		t.Errorf("a workflow that is switched off: %s", got)
	}
	v.exec(`UPDATE workflows SET enabled = true`)
	v.save("flow", strings.Replace(openHook, `"id": "h"`, `"id": "h", "enabled": false`, 1)+steps(node("a", "")))
	if got := find("POST", "/x"); got != "none" {
		t.Errorf("a trigger that is switched off: %s", got)
	}
}

func (v *env) exec(sql string, args ...any) {
	v.t.Helper()
	_, err := v.conn.Exec(v.t.Context(), sql, args...)
	v.ok(err)
}

// A webhook is what the current version says. If that is another one by the time the workflow is
// locked, nothing is stored and the caller has to be checked again.
func TestASaveWhileACallIsChecked(t *testing.T) {
	v := newEnv(t)
	flow := openHook + steps(node("a", ""))
	v.save("flow", flow)
	for name, change := range map[string]func(){
		"another version": func() { v.save("flow", openHook+steps(node("b", ""))) },
		"switched off":    func() { v.exec(`UPDATE workflows SET enabled = false`) },
	} {
		h := v.hook()
		change()
		if _, _, err := v.e.Receive(t.Context(), v.conn, h, []byte(`{}`), ""); !errors.Is(err, ErrOtherVersion) {
			t.Errorf("%s: %v", name, err)
		}
		v.exec(`UPDATE workflows SET enabled = true`)
		v.save("flow", flow)
	}

	// The change commits while the start waits for the workflow.
	h := v.hook()
	other := testdb.Engine(t, v.cfg)
	tx, err := other.Begin(t.Context())
	v.ok(err)
	defer tx.Rollback(context.Background())
	v.ok(db.New(tx).LockWorkflow(t.Context(), "flow"))
	conn := testdb.Engine(t, v.cfg)
	received := make(chan error, 1)
	go func() {
		_, _, err := v.e.Receive(t.Context(), conn, h, []byte(`{}`), "")
		received <- err
	}()
	v.waitsForALock(conn)
	_, err = tx.Exec(t.Context(), `UPDATE workflows SET current_version_id = (SELECT id FROM workflow_versions WHERE version = 2)`)
	v.ok(err)
	v.ok(tx.Commit(t.Context()))
	if err := <-received; !errors.Is(err, ErrOtherVersion) {
		t.Errorf("a save in between: %v", err)
	}
	if n := v.one(`SELECT count(*)::text FROM runs`); n != "0" {
		t.Errorf("%s runs", n)
	}
}

func TestListFinished(t *testing.T) {
	v := newEnv(t)
	v.save("flow", steps(node("a", ""))+`, "output": {"n": "${steps.a.output.n}"}`)
	good, bad, stopped, open := v.start("flow", `{}`), v.start("flow", `{}`), v.start("flow", `{}`), v.start("flow", `{}`)
	v.complete(v.claim("a"), `{"n": 5}`)
	v.fail(v.claim("a"), "busy")
	_, err := v.e.Cancel(t.Context(), v.conn, stopped, "tester")
	v.ok(err)
	list, err := ListFinished(t.Context(), v.conn, []string{open, stopped, bad, good})
	v.ok(err)
	got := map[string]Finished{}
	for _, f := range list {
		got[f.ID] = f
	}
	if want := (map[string]Finished{
		good: {good, "success", []byte(`{"n": 5}`), ""}, bad: {bad, "failed", nil, "busy"}, stopped: {stopped, "canceled", nil, ""},
	}); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestHookRejected(t *testing.T) {
	v := newEnv(t)
	v.ok(HookRejected(t.Context(), v.conn, "flow", "h", "bad_token", 3))
	wantJSON(t, "the event", v.one(`SELECT jsonb_build_object('type', type, 'run', run_id, 'actor', actor_type, 'data', data)::text FROM events WHERE type LIKE 'webhook%'`),
		`{"type": "webhook.rejected", "run": null, "actor": "engine", "data": {"workflow_id": "flow", "trigger_id": "h", "reason": "bad_token", "count": 3}}`)
}
