//go:build testkit

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
				"PATCHBAY_DB_ADMIN_PASSWORD=", "PATCHBAY_DB_OWNER_PASSWORD=")
			test(s)
		})
	}
}

// engine runs a command to its end and returns what it printed.
func (s *system) engine(args ...string) string {
	s.Helper()
	cmd := exec.CommandContext(s.Context(), s.binary, args...)
	cmd.Env = s.env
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

// process is a worker that runs until the test ends.
type process struct {
	cmd *exec.Cmd
	out bytes.Buffer // to be read after the end only
}

func (s *system) worker(args ...string) *process {
	s.Helper()
	p := &process{cmd: exec.Command(s.binary, append([]string{"worker", "--lanes", "default"}, args...)...)}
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
			s.Logf("worker %d:\n%s", p.cmd.Process.Pid, &p.out)
		}
	})
	return p
}

// stop asks the worker to stop, as a service manager does.
func (s *system) stop(p *process) {
	s.Helper()
	p.cmd.Process.Signal(syscall.SIGTERM)
	if err := p.cmd.Wait(); err != nil {
		s.Errorf("the worker ended with %v", err)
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
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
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
	workers := []*process{s.worker(), s.worker("--slots", "20"), s.worker()}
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
