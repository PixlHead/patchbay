//go:build testkit

package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/jackc/pgx/v5"
)

// These tests start the engine as an operator does: real processes against one database,
// with the nodes of testkit and every interval as it is.

// system is a database and the engine's binary.
type system struct {
	*testing.T
	binary string
	dir    string
	env    []string
	conn   *pgx.Conn
}

func TestProcesses(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "engine")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-tags", "testkit", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for name, test := range map[string]func(*system){
		"the minimal example": testMinimalExample,
		"two steps at once":   testTwoStepsAtOnce,
		"300 steps":           test300Steps,
		"cancel":              testCancel,
		"a killed worker":     testKilledWorker,
		"a late result":       testLateResult,
		"stop and start":      testStopAndStart,
		"kill and start":      testKillAndStart,
		"a second signal":     testSecondSignal,
		"20 items":            test20Items,
		"three deep":          testThreeDeep,
		"waits":               testWaits,
		"a queue":             testQueue,
		"a schedule":          testSchedule,
		"a catch-up":          testCatchUp,
		"the usual catch-up":  testUsualCatchUp,
		"a webhook":           testWebhook,
		"a flood of calls":    testFloodOfCalls,
		"no restarts":         testNoRestarts,
		"another policy":      testAnotherPolicy,
		"an approval":         testApproval,
		"kill while it waits": testKillWhileItWaits,
		"yes against no":      testYesAgainstNo,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &system{T: t, binary: binary, dir: t.TempDir()}
			cfg := testdb.New(t)
			s.conn = testdb.Engine(t, cfg)
			keys := filepath.Join(s.dir, "keys")
			if err := os.WriteFile(keys, []byte(keyLine("k1")), 0o600); err != nil {
				t.Fatal(err)
			}
			s.env = append(os.Environ(), "PATCHBAY_DB_HOST="+cfg.Host, "PATCHBAY_DB_PORT="+strconv.Itoa(int(cfg.Port)), "PATCHBAY_DB_NAME="+cfg.Database,
				"PATCHBAY_DB_ENGINE_PASSWORD="+cfg.EnginePassword, "PATCHBAY_CREDENTIAL_KEY_FILE="+keys,
				"PATCHBAY_DB_ADMIN_PASSWORD=", "PATCHBAY_DB_OWNER_PASSWORD=", "PATCHBAY_CONFIG_FILE=")
			test(s)
		})
	}
}

// config gives the processes that start from now on a config file of their own. The environment before
// stays as it was.
func (s *system) config(more object) {
	s.Helper()
	settings := object{"config_version": "v1alpha1"}
	maps.Copy(settings, more)
	b, err := json.Marshal(settings)
	if err != nil {
		s.Fatal(err)
	}
	s.env = append(slices.Clone(s.env), "PATCHBAY_CONFIG_FILE="+writeFile(s.T, s.TempDir(), "config.json", b))
}

// engine runs a command to its end and returns what it printed.
func (s *system) engine(args ...string) string {
	s.Helper()
	return s.engineWith("", args...)
}

// engineWith also gives it something to read.
func (s *system) engineWith(input string, args ...string) string {
	s.Helper()
	cmd := exec.CommandContext(s.Context(), s.binary, args...)
	cmd.Env, cmd.Stdin = s.env, strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.Fatalf("engine %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// start saves a workflow and starts it. It returns the id of the run.
func (s *system) start(definition any) string {
	s.Helper()
	b, err := json.Marshal(definition)
	if err != nil {
		s.Fatal(err)
	}
	id, _, _ := strings.Cut(s.engine("apply", writeFile(s.T, s.dir, "flow.json", b)), ":")
	return s.engine("run", id)
}

// started is a process of the engine that runs until the test ends.
type started struct {
	cmd *exec.Cmd
	out bytes.Buffer // to be read after the end only
}

func (s *system) worker(args ...string) *started {
	s.Helper()
	return s.launch(append([]string{"worker", "--lanes", "default"}, args...)...)
}

// reaper is an engine that finds lost steps, but takes none itself.
func (s *system) reaper() *started {
	s.Helper()
	return s.launch("serve", "--lanes", "timed")
}

func (s *system) launch(args ...string) *started {
	s.Helper()
	p := &started{cmd: exec.Command(s.binary, args...)}
	p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = s.env, &p.out, &p.out
	if err := p.cmd.Start(); err != nil {
		s.Fatal(err)
	}
	s.Cleanup(func() {
		if p.cmd.ProcessState == nil {
			p.cmd.Process.Kill()
			p.cmd.Wait()
		}
		if s.Failed() {
			s.Logf("engine %v, process %d:\n%s", args, p.cmd.Process.Pid, &p.out)
		}
	})
	return p
}

func (s *system) signal(p *started, sig syscall.Signal) {
	s.Helper()
	if err := p.cmd.Process.Signal(sig); err != nil {
		s.Fatal(err)
	}
}

// kill ends the process as a crash of the machine would: it can do nothing more.
func (s *system) kill(p *started) {
	s.Helper()
	s.signal(p, syscall.SIGKILL)
	p.cmd.Wait()
}

// stop asks the process to stop, as a service manager does.
func (s *system) stop(p *started) {
	s.Helper()
	p.cmd.Process.Signal(syscall.SIGTERM)
	if err := p.cmd.Wait(); err != nil {
		s.Errorf("process %d ended with %v", p.cmd.Process.Pid, err)
	}
}

func (s *system) one(sql string, args ...any) string {
	s.Helper()
	var got *string
	if err := s.conn.QueryRow(s.Context(), sql, args...).Scan(&got); err != nil {
		s.Fatalf("%s: %v", sql, err)
	}
	if got == nil {
		return "null"
	}
	return *got
}

func (s *system) until(want, sql string, args ...any) {
	s.Helper()
	got := ""
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if got = s.one(sql, args...); got == want {
			return
		}
	}
	s.Fatalf("%s gave %s, want %s", sql, got, want)
}

func (s *system) ends(run, status string) {
	s.Helper()
	s.until("true", `SELECT (finished_at IS NOT NULL)::text FROM runs WHERE id = $1`, run)
	if got := s.one(`SELECT status FROM runs WHERE id = $1`, run); got != status {
		s.Errorf("the run ended with %s, want %s: %s", got, status, s.one(`SELECT error::text FROM runs WHERE id = $1`, run))
	}
}

func (s *system) wantEvents(run, want string) {
	s.Helper()
	if got := s.one(`SELECT string_agg(type, ', ' ORDER BY id) FROM events WHERE run_id = $1`, run); got != want {
		s.Errorf("events:\n got %s\nwant %s", got, want)
	}
}

type object = map[string]any

func workflow(steps ...object) object {
	return object{"schema_version": "v1alpha1", "id": "flow", "steps": steps}
}

// The example sends a message to Discord. Here testkit.echo takes the place of that node.
func testMinimalExample(s *system) {
	var definition struct {
		Version string   `json:"schema_version"`
		ID      string   `json:"id"`
		Steps   []object `json:"steps"`
	}
	if err := json.Unmarshal(specFile(s.T, "minimal.workflow.json"), &definition); err != nil {
		s.Fatal(err)
	}
	greet := definition.Steps[0]
	greet["node"] = "testkit.echo"
	delete(greet, "credentials")

	w := s.worker()
	run := s.start(definition)
	s.ends(run, "success")
	s.wantEvents(run, "run.created, scope.opened, step.queued, step.claimed, step.succeeded, scope.succeeded, run.succeeded")
	if got, want := s.one(`SELECT output->>'content' FROM steps WHERE run_id = $1`, run), "Hello from run "+run; got != want {
		s.Errorf("the output is %q, want %q", got, want)
	}
	s.stop(w)
	if got := s.one(`SELECT string_agg(type, ', ' ORDER BY id) FROM events WHERE type LIKE 'worker.%'`); got != "worker.started, worker.stopped" {
		s.Errorf("events of the worker: %s", got)
	}
}

func testTwoStepsAtOnce(s *system) {
	s.worker()
	nap := func(id string) object {
		return object{"id": id, "type": "node", "node": "testkit.sleep", "with": object{"for": "1s"}, "needs": []string{"a"}}
	}
	run := s.start(workflow(object{"id": "a", "type": "node", "node": "testkit.echo"}, nap("b"), nap("c")))
	s.ends(run, "success")
	if got := s.one(`SELECT (b.started_at < c.finished_at AND c.started_at < b.finished_at AND a.finished_at <= least(b.started_at, c.started_at))::text
		FROM steps a, steps b, steps c WHERE a.path = 'a' AND b.path = 'b' AND c.path = 'c'`); got != "true" {
		s.Error("b and c did not run at the same time, after a")
	}
}

func test300Steps(s *system) {
	workers := []*started{s.worker(), s.worker("--slots", "20"), s.worker()}
	s.until("3", `SELECT count(*)::text FROM events WHERE type = 'worker.started'`)
	var list []object
	for i := range 300 {
		list = append(list, object{"id": fmt.Sprintf("s%d", i), "type": "node", "node": "testkit.echo", "with": object{"n": i}, "needs": []string{}})
	}
	run := s.start(workflow(list...))
	s.ends(run, "success")
	for what, sql := range map[string]string{
		"steps that did not run exactly once": `SELECT count(*) FROM steps s WHERE status <> 'success' OR attempt <> 1 OR output->>'n' <> substr(step_key, 2)
			OR 1 <> (SELECT count(*) FROM events e WHERE e.step_id = s.id AND e.type = 'step.claimed')
			OR 1 <> (SELECT count(*) FROM events e WHERE e.step_id = s.id AND e.type = 'step.succeeded')`,
		"steps that are missing":     `SELECT 300 - count(*) FROM steps`,
		"workers without a step":     `SELECT count(*) FROM workers w WHERE NOT EXISTS (SELECT 1 FROM steps s WHERE s.worker_id = w.id)`,
		"runs that ended repeatedly": `SELECT count(*) - 1 FROM events WHERE type = 'run.succeeded'`,
	} {
		if n := s.one(`SELECT (` + sql + `)::text`); n != "0" {
			s.Errorf("%s: %s", what, n)
		}
	}
	for _, w := range workers {
		s.stop(w)
	}
}

func testCancel(s *system) {
	s.worker()
	run := s.start(workflow(
		object{"id": "a", "type": "node", "node": "testkit.sleep", "with": object{"for": "1h"}, "timeout": "2h"},
		object{"id": "b", "type": "node", "node": "testkit.echo"},
	))
	s.until("running", `SELECT status FROM steps WHERE path = 'a'`)
	began := time.Now()
	if got, want := s.engine("cancel", run), run+": being cancelled; steps still running: 1"; got != want {
		s.Errorf("printed %q, want %q", got, want)
	}
	s.ends(run, "canceled")
	if took := time.Since(began); took > 8*time.Second { // the heartbeat comes every 5
		s.Errorf("it took %v", took)
	}
	s.wantEvents(run, "run.created, scope.opened, step.queued, step.claimed, run.cancel_requested, step.canceled, scope.canceled, step.canceled, run.canceled")
}

// The sequences of docs/design/m3-running.md for a worker that dies.
const (
	lostOnce   = "run.created, scope.opened, step.queued, step.claimed, worker.lost, step.requeued, step.claimed, step.succeeded, scope.succeeded, run.succeeded"
	lostForAll = "run.created, scope.opened, step.queued, step.claimed, worker.lost, step.failed, scope.failed, run.failed"
)

func nap(d string) object {
	return object{"id": "a", "type": "node", "node": "testkit.sleep", "with": object{"for": d}}
}

// A worker is killed while it runs two steps. One has a safe node, and runs again. The other
// has an unsafe one: it is sending a message to a server that does not answer.
func testKilledWorker(s *system) {
	const token = "made-up-token"
	var mu sync.Mutex
	var pings []string
	refused := false
	release := make(chan struct{})
	discord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/silent/") {
			<-release
			return
		}
		var body struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !refused { // the first ping needs a second attempt, 10 seconds later
			refused = true
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		pings = append(pings, body.Content)
		fmt.Fprint(w, `{"id": "1"}`)
	}))
	s.Cleanup(func() {
		close(release)
		discord.Close()
	})
	for name, path := range map[string]string{"silent": "/silent/", "ops": "/ops/"} {
		s.engineWith(`{"url": "`+discord.URL+path+token+`"}`, "credentials", "add", name, "--type", "discord.webhook")
	}
	s.config(object{"notifier": object{"credential": "ops"}})

	reaper, victim := s.reaper(), s.worker()
	safe := s.start(workflow(nap("2s")))
	unsafe := s.start(workflow(object{"id": "a", "type": "node", "node": "discord.send_message", "timeout": "1h",
		"with": object{"content": "hello"}, "credentials": object{"webhook": "silent"}}))
	s.until("2", `SELECT count(*)::text FROM steps WHERE status = 'running'`)
	lost := s.one(`SELECT DISTINCT worker_id FROM steps`)
	s.kill(victim)
	s.worker()

	s.ends(safe, "success")
	s.wantEvents(safe, lostOnce)
	s.ends(unsafe, "failed")
	s.wantEvents(unsafe, lostForAll)
	if got := s.one(`SELECT error->>'code' || ', attempt ' || attempt FROM steps WHERE run_id = $1`, unsafe); got != "worker_lost, attempt 1" {
		s.Errorf("the unsafe step: %s", got)
	}
	if got := s.one(`SELECT (worker_id <> $2)::text || ', attempt ' || attempt FROM steps WHERE run_id = $1`, safe, lost); got != "true, attempt 2" {
		s.Errorf("the safe step, done by another worker: %s", got)
	}
	for run, want := range map[string]string{safe: "worker_lost", unsafe: "run_failed, worker_lost"} {
		if got := s.one(`SELECT string_agg(kind, ', ' ORDER BY kind) FROM notifications WHERE run_id = $1`, run); got != want {
			s.Errorf("pings in the outbox: %s, want %s", got, want)
		}
	}

	s.until("sent, sent, sent", `SELECT string_agg(status, ', ') FROM notifications`)
	if got := s.one(`SELECT max(attempts) || ' ' || (SELECT count(*) FROM events WHERE type = 'notification.sent') FROM notifications`); got != "2 3" {
		s.Errorf("most attempts, and events: %s", got)
	}
	message := "\n```\nworker " + lost + " stopped responding\n```"
	want := []string{
		"**A run of `flow` failed**\nRun: `" + unsafe + "`\nStep: `a`\nError: `worker_lost`" + message,
		"**A step of `flow` lost its worker** and has failed\nRun: `" + unsafe + "`\nStep: `a`, attempt 1\nError: `worker_lost`" + message,
		"**A step of `flow` lost its worker** and is in the queue again\nRun: `" + safe + "`\nStep: `a`, attempt 1\nError: `worker_lost`" + message,
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Sort(pings); !slices.Equal(pings, want) {
		s.Errorf("Discord got\n%s\nwant\n%s", strings.Join(pings, "\n"), strings.Join(want, "\n"))
	}
	s.stop(reaper)
	for _, table := range []string{"steps", "step_logs", "events", "runs", "notifications"} {
		if n := s.one(`SELECT count(*)::text FROM `+table+` x WHERE strpos(x::text, $1) > 0`, token); n != "0" {
			s.Errorf("%s rows of %s have the token of a webhook", n, table)
		}
	}
	if strings.Contains(reaper.out.String(), token) {
		s.Error("the engine printed the token of a webhook")
	}
}

// A worker that is only paused looks dead for as long. When it goes on, its step is done and
// belongs to someone else.
func testLateResult(s *system) {
	s.reaper()
	paused := s.worker()
	run := s.start(workflow(nap("2s")))
	s.until("running", `SELECT status FROM steps`)
	late := s.one(`SELECT worker_id FROM steps`)
	s.signal(paused, syscall.SIGSTOP)
	other := s.worker()
	s.ends(run, "success")
	const state = `SELECT to_jsonb(s)::text || (SELECT count(*) FROM events WHERE run_id = s.run_id) || (SELECT count(*) FROM step_logs) FROM steps s WHERE run_id = $1`
	before := s.one(state, run)
	s.stop(other)

	// It works on, as if nothing had happened.
	s.signal(paused, syscall.SIGCONT)
	second := s.start(workflow(nap("1s")))
	s.ends(second, "success")
	if got := s.one(`SELECT worker_id FROM steps WHERE run_id = $1`, second); got != late {
		s.Errorf("the second run was done by %s, want %s", got, late)
	}
	s.stop(paused)
	if out := paused.out.String(); !strings.Contains(out, "step "+run+"/a, attempt 1: the result came too late and was dropped") &&
		!strings.Contains(out, "step "+run+"/a, attempt 1: dropped: ") {
		s.Errorf("the worker dropped nothing:\n%s", out)
	}
	if after := s.one(state, run); after != before {
		s.Errorf("the late result changed the step from\n%s to\n%s", before, after)
	}
	s.wantEvents(run, lostOnce)
}

// A stop lets the running step finish. The next process does the rest.
func testStopAndStart(s *system) {
	first := s.launch("serve")
	run := s.start(workflow(nap("2s"), object{"id": "b", "type": "node", "node": "testkit.echo"}))
	s.until("running", `SELECT status FROM steps WHERE path = 'a'`)
	s.stop(first)
	if got := s.one(`SELECT string_agg(path || ' ' || status, ', ' ORDER BY seq) FROM steps`); got != "a success, b queued" {
		s.Errorf("after the stop: %s", got)
	}
	if out := first.out.String(); !strings.Contains(out, ": lanes default, timed, 10 slots\nthe config has no notifier, so no pings are sent. They wait until it has one\nthe config has no webhooks.listen, so no webhooks are received\n") {
		s.Errorf("printed %s", out)
	}
	second := s.launch("serve")
	s.ends(run, "success")
	s.stop(second)
	s.wantEvents(run, "run.created, scope.opened, step.queued, step.claimed, step.succeeded, step.queued, step.claimed, step.succeeded, scope.succeeded, run.succeeded")
	if got := s.one(`SELECT string_agg(type, ', ' ORDER BY id) FROM events WHERE type LIKE 'worker.%'`); got != "worker.started, worker.stopped, worker.started, worker.stopped" {
		s.Errorf("events of the two: %s", got)
	}
}

// Nothing is left to tell the next process what happened, but the database.
func testKillAndStart(s *system) {
	first := s.launch("serve")
	run := s.start(workflow(nap("2s"), object{"id": "b", "type": "node", "node": "testkit.echo"}))
	s.until("running", `SELECT status FROM steps WHERE path = 'a'`)
	s.kill(first)
	s.launch("serve")
	s.ends(run, "success")
	s.wantEvents(run, "run.created, scope.opened, step.queued, step.claimed, worker.lost, step.requeued, step.claimed, step.succeeded, step.queued, step.claimed, step.succeeded, scope.succeeded, run.succeeded")
	if got := s.one(`SELECT string_agg(path || ' ' || status || ' ' || attempt, ', ' ORDER BY seq) FROM steps`); got != "a success 2, b success 1" {
		s.Errorf("steps: %s", got)
	}
}

// The first signal waits for the step, and the second one does not.
func testSecondSignal(s *system) {
	p := s.launch("serve")
	s.start(workflow(object{"id": "a", "type": "node", "node": "testkit.sleep", "with": object{"for": "1h"}, "timeout": "2h"}))
	s.until("running", `SELECT status FROM steps`)
	s.signal(p, syscall.SIGTERM)
	time.Sleep(time.Second)
	if err := p.cmd.Process.Signal(syscall.Signal(0)); err != nil {
		s.Fatalf("it did not wait for its step: %v", err)
	}
	began := time.Now()
	s.signal(p, syscall.SIGTERM)
	p.cmd.Wait()
	if status := p.cmd.ProcessState.Sys().(syscall.WaitStatus); status.Signal() != syscall.SIGTERM || time.Since(began) > 5*time.Second {
		s.Errorf("it ended with %v after %v", p.cmd.ProcessState, time.Since(began))
	}
	if got := s.one(`SELECT status || ' ' || (SELECT count(*) FROM events WHERE type = 'worker.stopped') FROM steps`); got != "running 0" {
		s.Errorf("the step, and clean stops: %s", got)
	}
}

// Two workers have slots for all the items, and still only two are open at a time.
func test20Items(s *system) {
	s.worker()
	s.worker()
	s.until("2", `SELECT count(*)::text FROM events WHERE type = 'worker.started'`)
	run := s.start(workflow(object{"id": "f", "type": "foreach", "items": "${1..20}", "concurrency": 2, "steps": []object{
		{"id": "nap", "type": "node", "node": "testkit.sleep", "with": object{"for": "50ms"}},
		{"id": "say", "type": "node", "node": "testkit.echo", "with": object{"n": "${item}", "at": "${index}"}},
	}}))
	s.ends(run, "success")
	if got := s.one(`SELECT max(open)::text || ' ' || count(*) FROM (SELECT sum(CASE type WHEN 'scope.opened' THEN 1 ELSE -1 END) OVER (ORDER BY id) AS open
		FROM events WHERE run_id = $1 AND type LIKE 'scope.%' AND data->>'path' <> '') t`, run); got != "2 40" {
		s.Errorf("the most scopes open at once, and their events: %s, want 2 40", got)
	}
	// The same by the times of the steps: how many others ran when one began.
	if got := s.one(`SELECT max(n)::text FROM (SELECT (SELECT count(*) FROM steps o WHERE o.kind = 'node' AND o.started_at <= s.started_at AND o.finished_at > s.started_at) AS n
		FROM steps s WHERE kind = 'node') t`); got != "2" {
		s.Errorf("the most steps at once: %s, want 2", got)
	}
	if got := s.one(`SELECT bool_and(o->>'n' = i::text AND o->>'at' = (i - 1)::text)::text || ' ' || count(*) FROM steps, jsonb_array_elements(output) WITH ORDINALITY AS t(o, i)
		WHERE path = 'f'`); got != "true 20" {
		s.Errorf("the output has every item in its place: %s", got)
	}
}

// A switch in a loop in a foreach. All the processes are killed while a step at the bottom
// runs, and others take it from there. Then a step at the bottom fails.
func testThreeDeep(s *system) {
	deep := func(bottom object) object {
		return workflow(
			object{"id": "a", "type": "foreach", "items": []string{"x", "y"}, "concurrency": 2, "steps": []object{
				{"id": "b", "type": "loop", "max_iterations": 3, "until": "${steps.c.output.n == 1}", "steps": []object{
					{"id": "c", "type": "switch", "cases": []object{{"id": "yes", "when": "${item != ''}", "steps": []object{
						bottom, {"id": "e", "type": "node", "node": "testkit.echo", "with": object{"n": "${loop.iteration}", "item": "${item}"}},
					}}}},
				}},
			}},
			object{"id": "z", "type": "node", "node": "testkit.echo", "with": object{"a": "${steps.a.output}"}})
	}
	first := []*started{s.launch("serve"), s.launch("serve")}
	run := s.start(deep(object{"id": "d", "type": "node", "node": "testkit.sleep", "with": object{"for": "${loop.iteration == 1 ? '3s' : '10ms'}"}}))
	s.until("2", `SELECT count(*)::text FROM steps WHERE status = 'running' AND path LIKE 'a[_]/b[1]/c/yes/d'`)
	for _, p := range first {
		s.kill(p)
	}
	s.launch("serve")
	s.launch("serve")
	s.ends(run, "success")
	if got, want := s.one(`SELECT output->>'a' FROM steps WHERE run_id = $1 AND path = 'z'`, run), `[{"n": 1, "item": "x"}, {"n": 1, "item": "y"}]`; got != want {
		s.Errorf("the output is %s, want %s", got, want)
	}
	if got, want := s.one(`SELECT string_agg(path || ' ' || attempt, ', ' ORDER BY path) FROM steps WHERE run_id = $1 AND kind = 'node'`, run),
		"a[0]/b[0]/c/yes/d 1, a[0]/b[0]/c/yes/e 1, a[0]/b[1]/c/yes/d 2, a[0]/b[1]/c/yes/e 1, "+
			"a[1]/b[0]/c/yes/d 1, a[1]/b[0]/c/yes/e 1, a[1]/b[1]/c/yes/d 2, a[1]/b[1]/c/yes/e 1, z 1"; got != want {
		s.Errorf("the steps and their attempts:\n got %s\nwant %s", got, want)
	}

	run = s.start(deep(object{"id": "d", "type": "node", "node": "testkit.fail", "if": "${item == 'y' && loop.iteration == 0}", "with": object{"code": "broken", "message": "no luck"}}))
	s.ends(run, "failed")
	if got, want := s.one(`SELECT concat_ws(' ', error->>'code', error->>'message', error->>'step') FROM runs WHERE id = $1`, run), "broken no luck a[1]/b[0]/c/yes/d"; got != want {
		s.Errorf("the run failed with %q, want %q", got, want)
	}
	if got := s.one(`SELECT (SELECT count(*) FROM steps WHERE finished_at IS NULL) || ' ' || (SELECT count(*) FROM scopes WHERE finished_at IS NULL)`); got != "0 0" {
		s.Errorf("steps and scopes that are open: %s", got)
	}
}

// A wait and the delay of a loop hold no worker. They end while no process is there, and go on
// as soon as there is one again.
func testWaits(s *system) {
	first := []*started{s.launch("serve"), s.launch("serve")}
	run := s.start(workflow(
		object{"id": "w", "type": "wait", "for": "5s"},
		object{"id": "l", "type": "loop", "needs": []string{}, "max_iterations": 2, "delay": "5s", "steps": []object{{"id": "x", "type": "node", "node": "testkit.echo"}}},
		object{"id": "past", "type": "wait", "needs": []string{"w", "l"}, "until": "${run.started_at}"},
		object{"id": "last", "type": "node", "node": "testkit.echo"},
	))
	s.until("2", `SELECT count(*)::text FROM steps WHERE waiting_for = 'timer'`)
	if got := s.one(`SELECT count(*)::text FROM steps WHERE status = 'running'`); got != "0" {
		s.Errorf("%s steps are held by a worker during the wait", got)
	}
	for _, p := range first {
		s.kill(p)
	}
	s.until("2", `SELECT count(*)::text FROM steps WHERE waiting_for = 'timer' AND run_at <= now()`)
	began := time.Now()
	s.launch("serve")
	s.launch("serve")
	s.ends(run, "success")
	if took := time.Since(began); took > 10*time.Second {
		s.Errorf("it took %v to go on", took)
	}
	if got := s.one(`SELECT string_agg(path || ' ' || status, ', ' ORDER BY path) FROM steps`); got != "l success, l[0]/x success, l[1]/x success, last success, past success, w success" {
		s.Errorf("steps: %s", got)
	}
	if got := s.one(`SELECT (w.finished_at >= w.started_at + interval '5 seconds' AND b.started_at >= a.finished_at + interval '5 seconds')::text
		FROM steps w, steps a, steps b WHERE w.path = 'w' AND a.path = 'l[0]/x' AND b.path = 'l[1]/x'`); got != "true" {
		s.Error("the wait or the delay was too short")
	}
	if got := s.one(`SELECT string_agg(type || ' ' || (data->>'for'), ', ' ORDER BY id) FROM events WHERE type = 'step.waiting' AND data->>'path' = 'l'`); got != "step.waiting children, step.waiting timer, step.waiting children" {
		s.Errorf("events of the loop: %s", got)
	}
}

// Ten runs of a workflow that runs one at a time. Both engines are killed again and again, so
// some of these runs end without anyone to start the next one.
func testQueue(s *system) {
	flow := workflow(object{"id": "a", "type": "node", "node": "testkit.sleep", "with": object{"for": "20ms"}})
	flow["concurrency"] = object{"limit": 1}
	b, err := json.Marshal(flow)
	if err != nil {
		s.Fatal(err)
	}
	s.engine("apply", writeFile(s.T, s.dir, "flow.json", b))
	const runs = 10
	for range runs {
		s.engine("run", "flow")
	}
	if got := s.one(`SELECT string_agg(DISTINCT status, ' ') || ' ' || count(*) FILTER (WHERE status = 'running') FROM runs`); got != "queued running 1" {
		s.Fatalf("before the engines start: %s", got)
	}
	over := func() int {
		n, _ := strconv.Atoi(s.one(`SELECT count(*)::text FROM runs WHERE finished_at IS NOT NULL`))
		return n
	}
	for _, until := range []int{2, 5} {
		engines := []*started{s.launch("serve"), s.launch("serve")}
		for deadline := time.Now().Add(time.Minute); over() < until; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				s.Fatalf("only %d runs are over", over())
			}
		}
		for _, p := range engines {
			s.kill(p)
		}
	}
	s.launch("serve")
	s.launch("serve")
	s.until(strconv.Itoa(runs)+" success", `SELECT count(*) || ' ' || string_agg(DISTINCT status, ' ') FROM runs`)
	if got := s.one(`SELECT max(n)::text FROM (SELECT sum(CASE WHEN type IN ('run.succeeded', 'run.failed') THEN -1 WHEN type = 'run.started' OR data->>'status' = 'running' THEN 1 ELSE 0 END)
		OVER (ORDER BY id) AS n FROM events WHERE type LIKE 'run.%') t`); got != "1" {
		s.Errorf("%s runs at once", got)
	}
	if got := s.one(`SELECT CASE WHEN string_agg(run_id::text, ',' ORDER BY e.id) = (SELECT string_agg(id::text, ',' ORDER BY created_at) FROM runs) THEN 'yes' ELSE 'no' END FROM events e WHERE type = 'run.succeeded'`); got != "yes" {
		s.Error("the runs did not come in their order")
	}
}

// schedule saves a workflow with a schedule for every minute of these hours, in UTC, and makes a
// slot the next one.
func (s *system) schedule(hours string, next time.Time, more object) {
	s.Helper()
	flow := workflow(object{"id": "a", "type": "node", "node": "testkit.echo", "with": object{"slot": "${trigger.scheduled_for}", "type": "${trigger.type}"}})
	trigger := object{"id": "often", "type": "schedule", "cron": "* " + hours + " * * *"}
	maps.Copy(trigger, more)
	flow["triggers"] = []object{trigger}
	b, err := json.Marshal(flow)
	if err != nil {
		s.Fatal(err)
	}
	s.engine("apply", writeFile(s.T, s.dir, "flow.json", b))
	if _, err := s.conn.Exec(s.Context(), `UPDATE trigger_state SET next_fire_at = $1`, next); err != nil {
		s.Fatal(err)
	}
}

// Two engines wait for the same slot, in real time. It starts one run, when it comes.
func testSchedule(s *system) {
	engines := []*started{s.launch("serve"), s.launch("serve")}
	s.until("2", `SELECT count(*)::text FROM events WHERE type = 'worker.started'`)
	slot := time.Now().Add(3 * time.Second).Truncate(time.Second)
	// The hour is over, so that no other slot follows.
	s.schedule(strconv.Itoa(slot.UTC().Add(-2*time.Hour).Hour()), slot, nil)
	s.until("success", `SELECT max(status) FROM runs`)
	for _, p := range engines {
		s.stop(p)
	}
	if got := s.one(`SELECT count(*) || ' ' || bool_and(scheduled_for = $1 AND started_at >= scheduled_for AND started_at < scheduled_for + interval '10 seconds') FROM runs`, slot); got != "1 true" {
		s.Errorf("runs, and whether they have the slot and started on time: %s", got)
	}
	if got, want := s.one(`SELECT output::text FROM steps`), `{"slot": "`+slot.UTC().Format(time.RFC3339)+`", "type": "schedule"}`; got != want {
		s.Errorf("the step got %s, want %s", got, want)
	}
}

// 300 slots were missed. Both engines are killed twice while they catch up, and still each slot has
// one run.
func testCatchUp(s *system) {
	const slots = 300
	first := time.Now().UTC().Truncate(time.Hour).Add(-6 * time.Hour)
	var hours []string
	for i := range slots / 60 {
		hours = append(hours, strconv.Itoa(first.Add(time.Duration(i)*time.Hour).Hour()))
	}
	s.schedule(strings.Join(hours, ","), first, object{"catch_up": "unlimited"})
	made := func() int {
		n, _ := strconv.Atoi(s.one(`SELECT count(*)::text FROM runs`))
		return n
	}
	for _, until := range []int{30, 120} {
		engines := []*started{s.launch("serve"), s.launch("serve")}
		for deadline := time.Now().Add(time.Minute); made() < until; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				s.Fatalf("only %d runs were made", made())
			}
		}
		for _, p := range engines {
			s.kill(p)
		}
		if n := made(); n >= slots {
			s.Fatalf("all %d slots were done before the kill", n)
		}
	}
	s.launch("serve")
	s.launch("serve")
	s.until("300 300 success", `SELECT count(*) || ' ' || count(DISTINCT scheduled_for) || ' ' || string_agg(DISTINCT status, ' ') FROM runs`)
	if got := s.one(`SELECT (min(scheduled_for) = $1 AND max(scheduled_for) = $2)::text FROM runs`, first, first.Add((slots-1)*time.Minute)); got != "true" {
		s.Error("the runs are for other slots")
	}
	if got := s.one(`SELECT (next_fire_at > now())::text || (SELECT count(*) FROM events WHERE type = 'trigger.slots_skipped') FROM trigger_state`); got != "true0" {
		s.Errorf("the next slot is still to come, and events about skipped ones: %s", got)
	}
}

// A schedule that says nothing about it: 10 runs, unless the engine is told otherwise.
func testUsualCatchUp(s *system) {
	first := time.Now().UTC().Truncate(time.Hour).Add(-3 * time.Hour)
	again := func(when, want string) {
		s.Helper()
		p := s.launch("serve")
		s.until("true", `SELECT (next_fire_at > now())::text FROM trigger_state`)
		s.stop(p)
		if got := s.one(`SELECT count(*)::text || (SELECT ' ' || sum((data->>'count')::int) FROM events WHERE type = 'trigger.slots_skipped') FROM runs`); got != want {
			s.Errorf("%s: runs, and slots skipped: %s, want %s", when, got, want)
		}
	}
	s.schedule(strconv.Itoa(first.Hour()), first.Add(30*time.Minute), nil)
	again("without the setting", "10 20")
	// Another hour, and all its 60 slots.
	s.config(object{"defaults": object{"catch_up": 2}})
	first = first.Add(-time.Hour)
	s.schedule(strconv.Itoa(first.Hour()), first, nil)
	again("with it", "12 78")
}

// receiver starts an engine that receives webhooks, and returns where.
func (s *system) receiver() (*started, string) {
	s.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		s.Fatal(err)
	}
	address := l.Addr().String()
	l.Close()
	before := s.env
	s.config(object{"webhooks": object{"listen": address}})
	p := s.launch("serve")
	s.env = before
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if c, err := net.Dial("tcp", address); err == nil {
			c.Close()
			return p, "http://" + address + "/webhooks"
		}
		if time.Now().After(deadline) {
			s.Fatalf("nobody listens on %s", address)
		}
	}
}

// post sends a call, and returns the status and the body of the answer, or 0 if there was none.
func post(client *http.Client, url, body string, headers ...string) (int, string) {
	req, err := http.NewRequest("POST", url, strings.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, err.Error()
	}
	return res.StatusCode, strings.TrimSpace(string(b))
}

func (s *system) apply(definition object) {
	s.Helper()
	b, err := json.Marshal(definition)
	if err != nil {
		s.Fatal(err)
	}
	s.engine("apply", writeFile(s.T, s.dir, "flow.json", b))
}

// Two engines receive the same delivery, several times at once. It starts one run, and the caller
// gets its output. A wrong signature gets nobody in, and is in the log. The secret is nowhere.
func testWebhook(s *system) {
	secret := rand.Text()
	s.engineWith(`{"secret": "`+secret+`"}`, "credentials", "add", "hook_secret", "--type", "engine.webhook_secret")
	flow := workflow(object{"id": "a", "type": "node", "node": "testkit.echo", "with": object{"n": "${input.n}", "type": "${trigger.type}"}})
	flow["output"] = object{"n": "${steps.a.output.n}", "type": "${steps.a.output.type}"}
	flow["triggers"] = []object{{"id": "alert", "type": "webhook", "path": "/alert", "respond": "wait", "dedupe_header": "X-Id",
		"auth": object{"type": "hmac_sha256", "credential": "hook_secret"}}}
	s.apply(flow)
	first, one := s.receiver()
	second, two := s.receiver()

	const body = `{"n": 5}`
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(body))
	signature := "sha256=" + hex.EncodeToString(h.Sum(nil))
	if status, got := post(http.DefaultClient, one+"/alert", body, "X-Hub-Signature-256", "sha256="+strings.Repeat("0", 64), "X-Id", "1"); status != 401 || got != `{"error":"bad_signature"}` {
		s.Errorf("a wrong signature: %d %s", status, got)
	}
	var mu sync.Mutex
	var outputs, repeats int
	var all sync.WaitGroup
	for i := range 20 {
		all.Go(func() {
			status, got := post(http.DefaultClient, []string{one, two}[i%2]+"/alert", body, "X-Hub-Signature-256", signature, "X-Id", "1")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case status == 200 && got == `{"n":5,"type":"webhook"}`:
				outputs++
			case status == 200 && strings.HasPrefix(got, `{"run":"`):
				repeats++
			default:
				s.Errorf("a call: %d %s", status, got)
			}
		})
	}
	all.Wait()
	if outputs != 1 || repeats != 19 {
		s.Errorf("%d calls got the output and %d the run, want 1 and 19", outputs, repeats)
	}
	if got := s.one(`SELECT string_agg(concat_ws(' ', status, trigger_id, dedupe_key), ', ') FROM runs`); got != "success alert hook:flow:alert:1" {
		s.Errorf("runs: %s", got)
	}
	s.stop(first)
	s.stop(second)
	if got := s.one(`SELECT string_agg(data::text, ', ') FROM events WHERE type = 'webhook.rejected'`); got != `{"count": 1, "reason": "bad_signature", "trigger_id": "alert", "workflow_id": "flow"}` {
		s.Errorf("events about refused calls: %s", got)
	}
	out := first.out.String()
	for _, line := range []string{"webhooks are received on " + one + "\n", "webhook alert of workflow flow: refused 1 call: bad_signature\n"} {
		if !strings.Contains(out, line) {
			s.Errorf("the engine did not print %q", line)
		}
	}
	for _, table := range []string{"steps", "step_logs", "events", "runs", "workflow_versions", "notifications", "credentials"} {
		if n := s.one(`SELECT count(*)::text FROM `+table+` x WHERE strpos(x::text, $1) > 0`, secret); n != "0" {
			s.Errorf("%s rows of %s have the secret", n, table)
		}
	}
	if strings.Contains(out+second.out.String(), secret) {
		s.Error("an engine printed the secret")
	}
}

// For 20 seconds, 200 callers send as fast as they can: some with a wrong token, some with a body
// that is a lot of work to check. Meanwhile the engine runs steps. None of them may lose its
// worker, and their heartbeats may not come late. The limit for them is 30 seconds.
func testFloodOfCalls(s *system) {
	secret := rand.Text()
	s.engineWith(`{"secret": "`+secret+`"}`, "credentials", "add", "hook_secret", "--type", "engine.webhook_secret")
	flow := workflow(object{"id": "a", "type": "node", "node": "testkit.sleep", "with": object{"for": "22s"}})
	flow["input"] = object{"type": "object", "properties": object{"list": object{"items": object{"type": "integer"}}}}
	flow["concurrency"] = object{"limit": 5, "on_limit": "skip"}
	flow["triggers"] = []object{{"id": "h", "type": "webhook", "path": "/h", "auth": object{"type": "bearer", "credential": "hook_secret"}}}
	s.apply(flow)
	p, url := s.receiver()
	for range 5 {
		s.engine("run", "flow")
	}
	s.until("5", `SELECT count(*)::text FROM steps WHERE status = 'running'`)

	heavy := `{"list": [` + strings.TrimSuffix(strings.Repeat("123456,", 1<<20/7-3), ",") + `]}`
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 200}, Timeout: time.Minute}
	var mu sync.Mutex
	answers := map[int]int{}
	var all sync.WaitGroup
	flood := time.Now().Add(20 * time.Second)
	for i := range 200 {
		all.Go(func() {
			for time.Now().Before(flood) {
				body, token := `{}`, secret
				switch i % 4 {
				case 0:
					token = "wrong"
				case 1:
					body = heavy
				}
				status, _ := post(client, url+"/h", body, "Authorization", "Bearer "+token)
				mu.Lock()
				answers[status]++
				mu.Unlock()
			}
		})
	}
	latest := 0.0
	for time.Now().Before(flood) {
		age, _ := strconv.ParseFloat(s.one(`SELECT COALESCE(max(extract(epoch FROM now() - last_ping)), 0)::text FROM steps WHERE status = 'running'`), 64)
		latest = max(latest, age)
		time.Sleep(200 * time.Millisecond)
	}
	all.Wait()
	s.Logf("answers: %v. The oldest heartbeat was %.1f seconds old", answers, latest)
	if latest > 12 { // they come every 5
		s.Errorf("a heartbeat was %.1f seconds late", latest-5)
	}
	if answers[202] == 0 || answers[401] == 0 || answers[503] == 0 {
		s.Errorf("the flood was none: %v", answers)
	}
	// A call can start another run, once one of these five is over.
	s.until("5", `SELECT count(*)::text FROM runs WHERE trigger_id IS NULL AND finished_at IS NOT NULL`)
	if got := s.one(`SELECT string_agg(DISTINCT status || ' ' || attempt, ', ') || ' ' || (SELECT count(*) FROM events WHERE type = 'worker.lost')
		FROM steps WHERE run_id IN (SELECT id FROM runs WHERE trigger_id IS NULL)`); got != "success 1 0" {
		s.Errorf("the steps with their attempts, and lost workers: %s, want success 1 0", got)
	}
	if got := s.one(`SELECT (count(*) <= 2)::text FROM events WHERE type = 'webhook.rejected'`); got != "true" { // it takes under two minutes
		s.Error("too many events about refused calls")
	}
	s.stop(p)
}

// With defaults.restarts at 0, a step whose worker died fails, though its node is safe.
func testNoRestarts(s *system) {
	s.config(object{"defaults": object{"restarts": 0}})
	s.reaper()
	victim := s.worker()
	run := s.start(workflow(nap("1h")))
	s.until("running", `SELECT status FROM steps`)
	s.kill(victim)
	s.ends(run, "failed")
	s.wantEvents(run, lostForAll)
}

// The file's policy does not come into force by itself. Until it is applied no engine starts with it,
// and none of them touches a run.
func testAnotherPolicy(s *system) {
	before := s.env
	s.config(object{"policy": object{"require_approval": object{"external.delete": "always"}}})
	run := s.start(workflow(object{"id": "a", "type": "node", "node": "testkit.echo"}))
	refused := func(want string) {
		s.Helper()
		ctx, cancel := context.WithTimeout(s.Context(), 20*time.Second) // one that is not refused goes on
		defer cancel()
		cmd := exec.CommandContext(ctx, s.binary, "serve")
		cmd.Env = s.env
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "engine: the config file has another policy than the database, where "+want+" is in force.") {
			s.Errorf("serve ended with %v and printed %s", err, out)
		}
	}
	refused("version 1")
	if got := s.one(`SELECT status || (SELECT count(*) FROM events WHERE type LIKE 'worker.%') FROM steps`); got != "queued0" {
		s.Errorf("the step, and events of workers: %s", got)
	}
	if got := s.engine("policy", "apply"); got != "policy: version 2 is in force (was version 1)" {
		s.Errorf("printed %q", got)
	}
	s.stop(s.launchUntil("serve", run))

	// An engine whose file says nothing about the policy takes any. One with an empty policy does not.
	s.env = before
	s.stop(s.launchUntil("serve", s.engine("run", "flow")))
	s.config(object{"policy": object{}})
	refused("version 2")
	if got := s.one(`SELECT string_agg(p.version::text, ' ' ORDER BY r.created_at) FROM runs r JOIN policy_versions p ON p.id = r.policy_version_id`); got != "1 2" {
		s.Errorf("the policies of the two runs: %s, want 1 2", got)
	}
}

// launchUntil starts an engine that carries a run to its end.
func (s *system) launchUntil(command, run string) *started {
	s.Helper()
	p := s.launch(command)
	s.ends(run, "success")
	return p
}

// request waits until a step of a run has asked, and returns the id of its request.
func (s *system) request(run, path string) string {
	s.Helper()
	s.until("waiting", `SELECT status FROM steps WHERE run_id = $1 AND path = $2`, run, path)
	return s.one(`SELECT a.id::text FROM approvals a JOIN steps s ON s.id = a.step_id WHERE a.run_id = $1 AND s.path = $2`, run, path)
}

// The policy asks before any message is sent. What "show" showed is what goes out after a yes, and
// nothing does after a no. The engine's own ping about a request goes out without asking anyone.
func testApproval(s *system) {
	var mu sync.Mutex
	got := map[string][]string{} // by the path of the webhook
	discord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		got[r.URL.Path] = append(got[r.URL.Path], body.Content)
		fmt.Fprint(w, `{"id": "1"}`)
	}))
	s.Cleanup(discord.Close)
	for _, name := range []string{"news", "ops"} {
		s.engineWith(`{"url": "`+discord.URL+"/"+name+`"}`, "credentials", "add", name, "--type", "discord.webhook")
	}
	s.config(object{"policy": object{"require_approval": object{"message.send": "always"}}, "notifier": object{"credential": "ops"}})
	if out := s.engine("policy", "apply"); out != "policy: version 1 is in force" {
		s.Errorf("printed %q", out)
	}
	p := s.launch("serve")
	flow := workflow(object{"id": "a", "type": "node", "node": "testkit.echo", "with": object{"disk": "/dev/sda\u202e"}},
		object{"id": "tell", "type": "node", "node": "discord.send_message", "require_approval": false,
			"with": object{"content": "${steps.a.output.disk} is full"}, "credentials": object{"webhook": "news"}})
	yes, no := s.start(flow), s.engine("run", "flow")
	idYes, idNo := s.request(yes, "tell"), s.request(no, "tell")

	shown := s.engine("approvals", "show", idYes)
	_, will, _ := strings.Cut(shown, "What will run:\n")
	if !strings.Contains(will, `"/dev/sda\u202e is full"`) || strings.ContainsRune(shown, 0x202e) {
		s.Errorf("shown:\n%s", shown)
	}
	if list := s.engine("approvals", "list"); strings.Count(list, "\n") != 2 || !strings.Contains(list, idYes) || !strings.Contains(list, idNo) || !strings.Contains(list, "the policy (message.send)") {
		s.Errorf("the list:\n%s", list)
	}
	if out := s.engine("approvals", "approve", idYes); out != idYes+": approved" {
		s.Errorf("printed %q", out)
	}
	if out := s.engine("approvals", "deny", idNo, "--comment", "too loud"); out != idNo+": denied" {
		s.Errorf("printed %q", out)
	}
	s.ends(yes, "success")
	s.ends(no, "failed")
	s.wantEvents(yes, "run.created, scope.opened, step.queued, step.claimed, step.succeeded, step.waiting, approval.requested, approval.decided, step.queued, step.claimed, step.succeeded, scope.succeeded, run.succeeded")
	if want := s.one(`SELECT ($2::text::jsonb->'with' = input->'with')::text FROM steps WHERE run_id = $1 AND path = 'tell'`, yes, will); want != "true" {
		s.Error("another input was shown than the one that ran")
	}
	if got := s.one(`SELECT concat_ws(' ', error->>'code', error->>'message') FROM runs WHERE id = $1`, no); got != "denied denied by admin: too loud" {
		s.Errorf("the run ended with %s", got)
	}
	s.until("sent 3", `SELECT string_agg(DISTINCT status, ' ') || ' ' || count(*) FROM notifications`)
	s.stop(p)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got["/news"], []string{"/dev/sda\u202e is full"}) {
		s.Errorf("the channel got %q", got["/news"])
	}
	for run, id := range map[string]string{yes: idYes, no: idNo} {
		want := "**`flow` needs your approval**\nRun: `" + run + "`\nStep: `tell`\nUntil: " +
			s.one(`SELECT to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI "UTC"') FROM approvals WHERE id = $1`, id) + "\n`engine approvals show " + id + "`"
		if !slices.Contains(got["/ops"], want) {
			s.Errorf("the pings %q lack %q", got["/ops"], want)
		}
	}
}

// Both engines are killed while three runs wait for a person. One is approved while nothing runs, the
// time of the second ends, and the third is answered later. The next engine goes on with all three,
// and a late answer is refused even while there is none.
func testKillWhileItWaits(s *system) {
	first := []*started{s.launch("serve"), s.launch("serve")}
	s.until("2", `SELECT count(*)::text FROM events WHERE type = 'worker.started'`)
	gated := workflow(object{"id": "g", "type": "node", "node": "testkit.echo", "with": object{"n": 5}, "require_approval": true})
	approved, later := s.start(gated), s.engine("run", "flow")
	late := s.start(workflow(object{"id": "ask", "type": "approval", "message": "Go on?", "timeout": "4s"}))
	idApproved, idLater, idLate := s.request(approved, "g"), s.request(later, "g"), s.request(late, "ask")
	for _, p := range first {
		s.kill(p)
	}
	if got := s.one(`SELECT string_agg(DISTINCT status, ' ') FROM approvals`); got != "pending" {
		s.Fatalf("the requests are %s after the kill", got)
	}
	s.engine("approvals", "approve", idApproved)
	s.until("true", `SELECT (expires_at <= now())::text FROM approvals WHERE id = $1`, idLate)
	cmd := exec.CommandContext(s.Context(), s.binary, "approvals", "approve", idLate)
	cmd.Env = s.env
	if out, err := cmd.CombinedOutput(); err == nil || !strings.HasPrefix(string(out), "engine: approval "+idLate+" could be answered until ") {
		s.Errorf("a late answer printed %q, error %v", out, err)
	}
	if got := s.one(`SELECT string_agg(status, ' ' ORDER BY created_at) FROM runs`); got != "running running running" {
		s.Errorf("the runs are %s while nothing is there", got)
	}
	s.launch("serve")
	s.launch("serve")
	s.ends(approved, "success")
	s.ends(late, "failed")
	if got := s.one(`SELECT error->>'code' FROM runs WHERE id = $1`, late); got != "timed_out" {
		s.Errorf("the run that nobody answered: %s", got)
	}
	s.engine("approvals", "approve", idLater)
	s.ends(later, "success")
	if got := s.one(`SELECT string_agg(DISTINCT attempt || ' ' || output::text, ', ') FROM steps WHERE kind = 'node'`); got != `1 {"n": 5}` {
		s.Errorf("the gated steps: %s", got)
	}
	s.wantEvents(late, "run.created, scope.opened, step.waiting, approval.requested, approval.timed_out, step.failed, scope.failed, run.failed")
}

// Two people answer the same request at the same moment, one yes and one no, 20 times. One of them
// counts, and the other one is told.
func testYesAgainstNo(s *system) {
	s.apply(workflow(object{"id": "ask", "type": "approval", "message": "Go on?"}))
	for range 20 {
		run := s.engine("run", "flow")
		id := s.request(run, "ask")
		type result struct{ command, out string }
		results := make(chan result, 2)
		for _, command := range []string{"approve", "deny"} {
			go func() {
				cmd := exec.Command(s.binary, "approvals", command, id)
				cmd.Env = s.env
				out, _ := cmd.CombinedOutput()
				results <- result{command, strings.TrimSpace(string(out))}
			}()
		}
		both := map[string]string{}
		for range 2 {
			r := <-results
			both[r.command] = r.out
		}
		decision := s.one(`SELECT status FROM approvals WHERE id = $1`, id)
		closed := "engine: approval " + id + " is closed already: " + decision
		want := map[string]map[string]string{
			"approved": {"approve": id + ": approved", "deny": closed},
			"denied":   {"approve": closed, "deny": id + ": denied"},
		}[decision]
		if !maps.Equal(both, want) {
			s.Errorf("the request is %s, and they were told %q", decision, both)
		}
		s.ends(run, map[string]string{"approved": "success", "denied": "failed"}[decision])
	}
	if got := s.one(`SELECT (SELECT count(*) FROM users) || ' ' || (SELECT count(*) FROM events WHERE type = 'approval.decided')`); got != "1 20" {
		s.Errorf("users, and events about answers: %s", got)
	}
}
