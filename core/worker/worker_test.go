package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const manifestOfNodes = `{
  "manifest_version": "v1alpha1", "module": "t", "version": "1.0.0", "title": "Test",
  "credential_types": {"key": {"title": "K", "schema": {"type": "object", "properties": {"token": {"type": "string"}, "pem": {"type": "string"}}}}},
  "nodes": [
    {"name": "safe", "title": "Safe", "description": "Does what the test says.", "params": {"type": "object"}, "capabilities": [], "idempotency": "safe"},
    {"name": "unsafe", "title": "Unsafe", "description": "The same, once.", "params": {"type": "object"}, "capabilities": [], "idempotency": "unsafe"},
    {"name": "secret", "title": "Secret", "description": "Has a credential.", "params": {"type": "object"}, "credentials": {"key": "key"}, "capabilities": [], "idempotency": "safe"}
  ]
}`

type object = map[string]any

type key struct {
	Key struct {
		Token sdk.Secret `json:"token"`
		PEM   sdk.Secret `json:"pem"`
	} `json:"key"`
}

type (
	safeCall   = sdk.Call[object, sdk.None]
	secretCall = sdk.Call[object, key]
)

// env is a database, and the nodes that do what the test says.
type env struct {
	*testing.T
	cfg    migrate.Config
	conn   *pgx.Conn
	engine *run.Engine
	nodes  *catalog.Catalog
	keys   *credentials.Keys

	// What the node of a step does, by the path of the step. The others return {"ok": true}.
	does   map[string]func(context.Context, safeCall) (object, error)
	secret func(secretCall) (object, error)
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	return newEnvOn(t, testdb.New(t))
}

func newEnvOn(t *testing.T, cfg migrate.Config) *env {
	t.Helper()
	e := &env{T: t, cfg: cfg, does: map[string]func(context.Context, safeCall) (object, error){}}
	e.conn = testdb.Engine(t, e.cfg)
	does := sdk.New(func(ctx context.Context, call safeCall) (object, error) {
		_, path, _ := strings.Cut(call.Key, "/")
		if do := e.does[path]; do != nil {
			return do(ctx, call)
		}
		return object{"ok": true}, nil
	})
	var err error
	e.nodes, err = catalog.New(sdk.Module{Manifest: []byte(manifestOfNodes), Nodes: map[string]sdk.Node{
		"safe": does, "unsafe": does,
		"secret": sdk.New(func(_ context.Context, call secretCall) (object, error) { return e.secret(call) }),
	}})
	e.ok(err)
	e.engine = run.New(e.nodes)
	file := filepath.Join(t.TempDir(), "keys")
	e.ok(os.WriteFile(file, []byte("k1 "+base64.StdEncoding.EncodeToString(make([]byte, 32))), 0o600))
	e.keys, err = credentials.ReadKeys(file)
	e.ok(err)
	return e
}

func (e *env) ok(err error) {
	e.Helper()
	if err != nil {
		e.Fatal(err)
	}
}

// line is the way to the database. A test can cut it.
type line struct {
	mu    sync.Mutex
	down  bool
	conns []net.Conn
}

func (l *line) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down {
		return nil, errors.New("the line is cut")
	}
	conn, err := new(net.Dialer).DialContext(ctx, network, addr)
	if err == nil {
		l.conns = append(l.conns, conn)
	}
	return conn, err
}

func (l *line) cut() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = true
	for _, c := range l.conns {
		c.Close()
	}
	l.conns = nil
}

func (l *line) mend() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.down = false
}

// started is a worker that runs until the test ends, or until stop.
type started struct {
	*Worker
	line line
	stop context.CancelFunc
	end  chan error

	mu   sync.Mutex
	said []string
}

func (s *started) says() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.said, "\n")
}

// quick has a second look at the queue only after an hour, so that a test hangs if the
// worker is not told of a step.
var quick = timing{
	poll: time.Hour, heartbeat: 20 * time.Millisecond, silence: 20 * time.Second, grace: 10 * time.Second,
	drain: 20 * time.Second, answer: 20 * time.Second, once: 20 * time.Second, again: 10 * time.Millisecond, logs: 10 * time.Millisecond, upkeep: time.Hour,
}

func (e *env) worker(slots int, change func(*timing)) *started {
	e.Helper()
	s := &started{end: make(chan error, 1)}
	c, err := pgxpool.ParseConfig(e.cfg.URL(migrate.EngineUser, e.cfg.EnginePassword, e.cfg.Database))
	e.ok(err)
	c.MaxConns, c.ConnConfig.DialFunc = 5, s.line.dial
	pool, err := pgxpool.NewWithConfig(e.Context(), c)
	e.ok(err)
	s.Worker, err = New(Config{Pool: pool, Nodes: e.nodes, Keys: e.keys, Version: "test", Lanes: []string{"default"}, Slots: slots, Say: func(format string, args ...any) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.said = append(s.said, fmt.Sprintf(format, args...))
	}})
	e.ok(err)
	s.times = quick
	if change != nil {
		change(&s.times)
	}
	ctx, stop := context.WithCancel(context.Background())
	s.stop = stop
	over := make(chan struct{})
	go func() {
		defer close(over)
		s.end <- s.Run(ctx)
	}()
	e.Cleanup(func() {
		stop()
		<-over
		pool.Close()
	})
	return s
}

func (e *env) start(body string) string {
	e.Helper()
	_, err := save.Definition(e.Context(), e.conn, []byte(`{"schema_version": "v1alpha1", "id": "flow", `+body+`}`), e.nodes, "tester")
	e.ok(err)
	run, err := e.engine.Start(e.Context(), e.conn, "flow", []byte(`{}`), "wf_engine")
	e.ok(err)
	return run.ID
}

// one reads a single text.
func (e *env) one(sql string, args ...any) string {
	e.Helper()
	var s *string
	e.ok(e.conn.QueryRow(e.Context(), sql, args...).Scan(&s))
	if s == nil {
		return "null"
	}
	return *s
}

// until waits for a query to give a value.
func (e *env) until(want, sql string, args ...any) {
	e.Helper()
	got := ""
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if got = e.one(sql, args...); got == want {
			return
		}
	}
	e.Fatalf("%s gave %s, want %s", sql, got, want)
}

func (e *env) ends(run, status string) {
	e.Helper()
	e.until("true", `SELECT (finished_at IS NOT NULL)::text FROM runs WHERE id = $1`, run)
	if got := e.one(`SELECT status || ' ' || coalesce(error::text, '') FROM runs WHERE id = $1`, run); !strings.HasPrefix(got, status+" ") {
		e.Fatalf("the run ended with %s, want %s", got, status)
	}
}

func (e *env) step(run, path, column string) string {
	e.Helper()
	return e.one(`SELECT `+column+`::text FROM steps WHERE run_id = $1 AND path = $2`, run, path)
}

func (e *env) wantError(run, path, code, message string, retryable bool) {
	e.Helper()
	var got sdk.Error
	e.ok(json.Unmarshal([]byte(e.step(run, path, "error")), &got))
	if got.Code != code || got.Message != message || got.Retryable != retryable {
		e.Errorf("%s failed with %+v, want %s: %s, retryable %v", path, got, code, message, retryable)
	}
}

// events are those of one step, without the "step." in front.
func (e *env) wantEvents(run, path, want string) {
	e.Helper()
	if got := e.one(`SELECT string_agg(replace(e.type, 'step.', ''), ', ' ORDER BY e.id) FROM events e JOIN steps s ON s.id = e.step_id WHERE s.run_id = $1 AND s.path = $2`, run, path); got != want {
		e.Errorf("events of %s: %s, want %s", path, got, want)
	}
}

func (e *env) logs(run, path string) string {
	e.Helper()
	return e.one(`SELECT string_agg(l.attempt || ' ' || l.stream || ': ' || l.line, E'\n' ORDER BY l.id) FROM step_logs l JOIN steps s ON s.id = l.step_id WHERE s.run_id = $1 AND s.path = $2`, run, path)
}

func node(id, more string) string {
	if more != "" {
		more = ", " + more
	}
	if !strings.Contains(more, `"node":`) {
		more += `, "node": "t.safe"`
	}
	return `{"id": "` + id + `", "type": "node"` + more + `}`
}

func steps(list ...string) string { return `"steps": [` + strings.Join(list, ", ") + `]` }

func waitFor(ctx context.Context, c <-chan struct{}) error {
	select {
	case <-c:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestRunOfTwoSteps(t *testing.T) {
	e := newEnv(t)
	e.does["a"] = func(_ context.Context, call safeCall) (object, error) {
		fmt.Fprint(call.Log.Stdout, "one\ntwo\r\n\nno end")
		call.Log.Printf("a note")
		return object{"n": call.Params["n"]}, nil
	}
	w := e.worker(2, nil)
	e.until("1", `SELECT count(*)::text FROM events WHERE type = 'worker.started'`)
	run := e.start(steps(node("a", `"with": {"n": 5}`), node("b", `"if": "${steps.a.output.n == 5}"`)) + `, "output": {"b": "${steps.b.output.ok}"}`)
	e.ends(run, "success")
	if got := e.one(`SELECT output::text FROM runs`); got != `{"b": true}` {
		t.Errorf("output %s", got)
	}
	e.wantEvents(run, "a", "queued, claimed, succeeded")
	if got, want := e.logs(run, "a"), "1 stdout: one\n1 stdout: two\n1 stdout: \n1 engine: a note\n1 stdout: no end"; got != want {
		t.Errorf("log:\n%s\nwant:\n%s", got, want)
	}
	if got := e.step(run, "a", "worker_id"); got != w.ID() {
		t.Errorf("done by %s, not by %s", got, w.ID())
	}
	w.stop()
	e.ok(<-w.end)
	e.until("worker.started, worker.stopped", `SELECT string_agg(type, ', ' ORDER BY id) FROM events WHERE actor_id = $1 AND type LIKE 'worker.%'`, w.ID())
	// The run is over a moment before the worker is done with its last step: it still looks for
	// a run that waits. A stop within that moment waits for it, and says so.
	said := strings.TrimPrefix(w.says(), "stopping: waiting up to 20s for 1 running steps")
	if got := e.one(`SELECT (stopped_at IS NOT NULL)::text FROM workers`); got != "true" || said != "" {
		t.Errorf("stopped: %s, said %q", got, w.says())
	}
}

// Each of the two waits until the other one runs too.
func TestTwoStepsAtOnce(t *testing.T) {
	e := newEnv(t)
	b, c := make(chan struct{}), make(chan struct{})
	e.does["b"] = func(ctx context.Context, _ safeCall) (object, error) { close(b); return nil, waitFor(ctx, c) }
	e.does["c"] = func(ctx context.Context, _ safeCall) (object, error) { close(c); return nil, waitFor(ctx, b) }
	e.worker(2, nil)
	e.ends(e.start(steps(node("a", ""), node("b", `"needs": ["a"], "timeout": "20s"`), node("c", `"needs": ["a"], "timeout": "20s"`))), "success")
}

func TestEachStepRunsOnce(t *testing.T) {
	e := newEnv(t)
	const n = 300
	var list []string
	var ran [n]atomic.Int32
	var now, most atomic.Int32
	for i := range n {
		id := fmt.Sprintf("s%d", i)
		list = append(list, node(id, `"needs": []`))
		e.does[id] = func(context.Context, safeCall) (object, error) {
			if at := now.Add(1); at > most.Load() {
				most.Store(at)
			}
			defer now.Add(-1)
			ran[i].Add(1)
			time.Sleep(time.Millisecond)
			return nil, nil
		}
	}
	for range 4 {
		e.worker(5, nil)
	}
	run := e.start(steps(list...))
	e.ends(run, "success")
	for i := range ran {
		if times := ran[i].Load(); times != 1 {
			t.Errorf("step %d ran %d times", i, times)
		}
	}
	if got := e.one(`SELECT count(*) || ' ' || count(*) FILTER (WHERE status = 'success' AND attempt = 1) || ' ' || (count(DISTINCT worker_id) > 1) FROM steps`); got != "300 300 true" {
		t.Errorf("steps, those that succeeded at once, more than one worker: %s", got)
	}
	if got := e.one(`SELECT count(*) || ' ' || count(DISTINCT step_id) FROM events WHERE type = 'step.claimed'`); got != "300 300" {
		t.Errorf("claims, and steps claimed: %s", got)
	}
	if m := most.Load(); m > 20 || m < 2 {
		t.Errorf("%d steps at once in 20 slots", m)
	}
}

func TestRetry(t *testing.T) {
	e := newEnv(t)
	var keys []string
	e.does["a"] = func(_ context.Context, call safeCall) (object, error) {
		keys = append(keys, call.Key)
		call.Log.Printf("try %d", len(keys))
		if len(keys) < 3 {
			return nil, sdk.Retry("busy", "not now")
		}
		return nil, nil
	}
	e.worker(1, func(t *timing) { t.poll = 10 * time.Millisecond }) // nobody says when a delay is over
	run := e.start(steps(node("a", `"retry": {"max_attempts": 3, "initial_delay": "20ms"}`)))
	e.ends(run, "success")
	e.wantEvents(run, "a", "queued, claimed, requeued, claimed, requeued, claimed, succeeded")
	if want := []string{run + "/a", run + "/a", run + "/a"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("keys %v", keys)
	}
	if got, want := e.logs(run, "a"), "1 engine: try 1\n2 engine: try 2\n3 engine: try 3"; got != want {
		t.Errorf("log: %s", got)
	}
}

// What a step fails with, besides what the node returns.
func TestFailures(t *testing.T) {
	e := newEnv(t)
	e.does["panics"] = func(context.Context, safeCall) (object, error) { panic("oh") }
	e.does["quits"] = func(context.Context, safeCall) (object, error) { runtime.Goexit(); return nil, nil }
	e.does["unstorable"] = func(context.Context, safeCall) (object, error) { return object{"n": json.Number("1e200000")}, nil }
	never := func(ctx context.Context, _ safeCall) (object, error) { <-ctx.Done(); return nil, ctx.Err() }
	e.does["slow"] = never
	e.does["late"] = func(ctx context.Context, _ safeCall) (object, error) { <-ctx.Done(); return object{"late": true}, nil }
	e.does["fails"] = func(context.Context, safeCall) (object, error) { return nil, sdk.Fail("nope", "no\x00") }
	e.secret = func(secretCall) (object, error) { t.Error("a node ran without its credential"); return nil, nil }
	e.worker(10, nil)
	const alone = `"needs": [], "on_error": "continue"`
	run := e.start(steps(node("panics", alone), node("quits", alone), node("unstorable", alone), node("fails", alone),
		node("slow", alone+`, "timeout": "100ms"`), node("late", alone+`, "timeout": "100ms"`),
		node("locked", alone+`, "node": "t.secret", "credentials": {"key": "gone"}`)))
	e.ends(run, "success")
	e.wantError(run, "panics", "panic", "the node panicked: oh", false)
	e.wantError(run, "quits", "node_error", "the node ended without a result", false)
	e.wantError(run, "fails", "nope", "no\uFFFD", false)
	e.wantError(run, "slow", "timeout", "the step did not finish within 100ms", true)
	e.wantError(run, "locked", "bad_credential", `the credential "gone" for the slot "key": it does not exist`, false)
	if got := e.step(run, "unstorable", "error->>'code'"); got != "bad_output" {
		t.Errorf("an output that cannot be stored: %s", got)
	}
	if got := e.step(run, "late", "status || output"); got != `success{"late": true}` {
		t.Errorf("an output after the time limit: %s", got)
	}
	if got := e.logs(run, "panics"); !strings.HasPrefix(got, "1 engine: panic: oh\n1 engine: goroutine ") {
		t.Errorf("the log of a panic: %s", got)
	}
}

// Another build started the run.
func TestUnknownNode(t *testing.T) {
	e := newEnv(t)
	other := testnodes.Catalog(t, sdk.Module{
		Manifest: []byte(strings.Replace(manifestOfNodes, `"module": "t"`, `"module": "x"`, 1)),
		Nodes:    map[string]sdk.Node{"safe": testnodes.Idle[sdk.None](), "unsafe": testnodes.Idle[sdk.None](), "secret": testnodes.Idle[key]()},
	})
	_, err := save.Definition(t.Context(), e.conn, []byte(`{"schema_version": "v1alpha1", "id": "flow", "steps": [{"id": "a", "type": "node", "node": "x.safe"}]}`), other, "tester")
	e.ok(err)
	started, err := run.New(other).Start(t.Context(), e.conn, "flow", []byte(`{}`), "wf_engine")
	e.ok(err)
	e.worker(1, nil)
	e.ends(started.ID, "failed")
	e.wantError(started.ID, "a", "unknown_node", `this build of the engine has no node "x.safe"`, false)
}

// Go cannot stop a node that does not look at its context. The step ends without it, and
// its slot is free.
func TestNodeThatDoesNotStop(t *testing.T) {
	e := newEnv(t)
	release, wrote := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	e.does["a"] = func(_ context.Context, call safeCall) (object, error) {
		call.Log.Printf("before")
		<-release
		call.Log.Printf("after")
		close(wrote)
		return nil, nil
	}
	w := e.worker(1, func(t *timing) { t.grace = 50 * time.Millisecond })
	run := e.start(steps(node("a", `"timeout": "50ms", "on_error": "continue"`), node("b", "")))
	e.ends(run, "success")
	e.wantError(run, "a", "timeout", "the step did not finish within 50ms", true)
	if got, want := e.logs(run, "a"), "1 engine: before\n1 engine: the node did not stop within 50ms and was abandoned. It may still be running"; got != want {
		t.Errorf("log:\n%s", got)
	}
	release <- struct{}{}
	<-wrote // it can still write, and nothing comes of it
	if got := w.says(); !strings.Contains(got, "step "+run+"/a, attempt 1: the node t.safe did not stop within 50ms and was abandoned") {
		t.Errorf("said %q", got)
	}
}

func TestCancel(t *testing.T) {
	e := newEnv(t)
	running := make(chan struct{})
	hold := func(output object) func(context.Context, safeCall) (object, error) {
		return func(ctx context.Context, _ safeCall) (object, error) {
			running <- struct{}{}
			<-ctx.Done()
			if output != nil {
				return output, nil
			}
			return nil, sdk.Retry("cut_off", "the context ended")
		}
	}
	e.does["stops"], e.does["finishes"] = hold(nil), hold(object{"done": true})
	e.worker(2, nil)
	run := e.start(steps(node("stops", `"needs": [], "retry": {"max_attempts": 5}`), node("finishes", `"needs": []`), node("next", "")))
	<-running
	<-running
	if left, err := e.engine.Cancel(t.Context(), e.conn, run, "wf_engine"); left != 2 || err != nil {
		t.Fatalf("%d left, %v", left, err)
	}
	e.ends(run, "canceled")
	e.wantEvents(run, "stops", "queued, claimed, canceled")
	e.wantEvents(run, "finishes", "queued, claimed, succeeded")
	e.wantEvents(run, "next", "canceled")
}

// Someone else has the step now. The node must stop, and its result must not count.
func TestStepThatWasTaken(t *testing.T) {
	e := newEnv(t)
	running := make(chan struct{}, 1)
	e.does["a"] = func(ctx context.Context, _ safeCall) (object, error) {
		running <- struct{}{}
		return nil, waitFor(ctx, nil)
	}
	w := e.worker(1, nil)
	run := e.start(steps(node("a", `"timeout": "1h"`)))
	<-running
	_, err := e.conn.Exec(t.Context(), `UPDATE steps SET worker_id = 'other'`)
	e.ok(err)
	for i := 0; !strings.Contains(w.says(), "step "+run+"/a, attempt 1: dropped: the step was taken from this worker"); i++ {
		if time.Sleep(5 * time.Millisecond); i > 4000 {
			t.Fatalf("said %q", w.says())
		}
	}
	e.wantEvents(run, "a", "queued, claimed")
	if got := e.step(run, "a", "status || ' ' || worker_id"); got != "running other" {
		t.Errorf("the step is %s", got)
	}
}

// The database goes away while a step runs, and comes back. The result is stored then.
func TestOutage(t *testing.T) {
	e := newEnv(t)
	running, finish := make(chan struct{}, 1), make(chan struct{})
	e.does["a"] = func(ctx context.Context, call safeCall) (object, error) {
		call.Log.Printf("begun")
		running <- struct{}{}
		err := waitFor(ctx, finish)
		call.Log.Printf("finished")
		return object{"n": 1}, err
	}
	w := e.worker(2, nil)
	run := e.start(steps(node("a", ""), node("b", "")))
	<-running
	w.line.cut()
	close(finish)
	time.Sleep(200 * time.Millisecond) // many tries, more than mostTries
	if got := e.step(run, "a", "status"); got != "running" {
		t.Fatalf("the step is %s", got)
	}
	w.line.mend()
	e.ends(run, "success") // the worker also hears of b again
	e.wantEvents(run, "a", "queued, claimed, succeeded")
	if got := e.logs(run, "a"); got != "1 engine: begun\n1 engine: finished" {
		t.Errorf("log: %s", got)
	}
}

// Without a heartbeat the step will count as lost, so its node must be gone by then. After
// that the worker leaves the step alone, even if the database is back.
func TestLongOutage(t *testing.T) {
	e := newEnv(t)
	running, stopped := make(chan struct{}, 1), make(chan struct{})
	e.does["a"] = func(ctx context.Context, _ safeCall) (object, error) {
		running <- struct{}{}
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	}
	w := e.worker(1, func(t *timing) { t.heartbeat, t.silence = 100*time.Millisecond, time.Second })
	run := e.start(steps(node("a", `"timeout": "1h"`)))
	<-running
	time.Sleep(1200 * time.Millisecond)
	select {
	case <-stopped:
		t.Fatal("the node was stopped though the heartbeat got through")
	default:
	}
	w.line.cut()
	<-stopped
	w.line.mend()
	for i := 0; !strings.Contains(w.says(), "dropped: the database could not be reached for too long"); i++ {
		if time.Sleep(5 * time.Millisecond); i > 4000 {
			t.Fatalf("said %q", w.says())
		}
	}
	ping := e.step(run, "a", "last_ping")
	time.Sleep(300 * time.Millisecond)
	if got := e.step(run, "a", "last_ping"); got != ping {
		t.Error("the heartbeat goes on, so the step would never count as lost")
	}
	e.wantEvents(run, "a", "queued, claimed")
	// The worker itself goes on.
	e.ends(e.start(steps(node("b", ""))), "success")
}

// Notifications are only a shortcut: nobody sends one when a delay is over.
func TestPolling(t *testing.T) {
	e := newEnv(t)
	run := e.start(steps(node("a", "")))
	_, err := e.conn.Exec(t.Context(), `UPDATE steps SET run_at = now() + interval '300 milliseconds'`)
	e.ok(err)
	e.worker(1, func(t *timing) { t.poll = 20 * time.Millisecond })
	e.ends(run, "success")
}

func TestStop(t *testing.T) {
	e := newEnv(t)
	running, finish := make(chan struct{}, 1), make(chan struct{})
	e.does["a"] = func(ctx context.Context, _ safeCall) (object, error) {
		running <- struct{}{}
		return nil, waitFor(ctx, finish)
	}
	w := e.worker(2, nil)
	run := e.start(steps(node("a", ""), node("b", "")))
	<-running
	w.stop()
	time.Sleep(100 * time.Millisecond) // heartbeats go on
	close(finish)
	e.ok(<-w.end)
	if got := e.one(`SELECT string_agg(path || ' ' || status, ', ' ORDER BY seq) FROM steps WHERE run_id = $1`, run); got != "a success, b queued" {
		t.Errorf("steps: %s", got)
	}
	if got := e.one(`SELECT count(*)::text FROM events WHERE type = 'worker.stopped'`); got != "1" || w.says() != "stopping: waiting up to 20s for 1 running steps" {
		t.Errorf("%s events, said %q", got, w.says())
	}
}

// A step that needs longer stays as it is, for the reaper.
func TestStopWithoutWaiting(t *testing.T) {
	e := newEnv(t)
	running := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	e.does["a"] = func(context.Context, safeCall) (object, error) { running <- struct{}{}; <-release; return nil, nil }
	w := e.worker(1, func(t *timing) { t.drain = 50 * time.Millisecond })
	run := e.start(steps(node("a", "")))
	<-running
	w.stop()
	began := time.Now()
	if err := <-w.end; err == nil || err.Error() != "1 steps were still running after 50ms, and now count as lost" {
		t.Errorf("error %v", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("it took %v: the node got its 10 seconds as well", took)
	}
	e.wantEvents(run, "a", "queued, claimed")
	if got := e.one(`SELECT count(*)::text FROM events WHERE type = 'worker.stopped'`); got != "0" {
		t.Error("the worker says that it stopped cleanly")
	}
}

// A worker that is stopping has free slots, and there is work. It must not take any.
func TestNothingIsClaimedAfterTheEnd(t *testing.T) {
	e := newEnv(t)
	run := e.start(steps(node("a", "")))
	w := e.worker(1, nil)
	e.ends(run, "success")
	over, cancel := context.WithCancel(t.Context())
	cancel()
	w.stop()
	e.ok(<-w.end)
	run = e.start(steps(node("a", "")))
	for range 50 { // Go picks at random when both are possible
		w.work(over, t.Context(), nil).wait()
	}
	e.wantEvents(run, "a", "queued")
}

func TestUpkeep(t *testing.T) {
	e := newEnv(t)
	owner := testdb.Owner(t, e.cfg)
	const last = `to_char((now() AT TIME ZONE 'UTC') + interval '3 months', '"events_"YYYY_MM')`
	e.worker(1, func(t *timing) { t.upkeep = 50 * time.Millisecond })
	e.until("1", `SELECT count(*)::text FROM events WHERE type = 'worker.started'`)
	if _, err := owner.Exec(t.Context(), `DROP TABLE `+e.one(`SELECT `+last)); err != nil {
		t.Fatal(err)
	}
	e.until("true", `SELECT (to_regclass(`+last+`) IS NOT NULL)::text`)
	e.until("true", `SELECT (last_seen_at > started_at)::text FROM workers`)
}

func TestInsist(t *testing.T) {
	e := newEnv(t)
	w := e.worker(1, nil)
	refused := errors.New("refused")
	for _, tc := range []struct {
		name  string
		fails int // how often
		with  error
		tries int
		want  error
	}{
		{"works", 0, nil, 1, nil},
		{"works in the end", 3, refused, 4, nil},
		{"never works", 100, refused, mostTries, refused},
		{"not ours", 100, run.ErrNotYours, 1, run.ErrNotYours},
	} {
		tries := 0
		err := w.insist(t.Context(), func(context.Context) error {
			if tries++; tries <= tc.fails {
				return tc.with
			}
			return nil
		})
		if err != tc.want || tries != tc.tries {
			t.Errorf("%s: %d tries, error %v", tc.name, tries, err)
		}
	}
	// While the database is away it goes on, until it may not any more.
	w.line.cut()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	tries := 0
	if err := w.insist(ctx, func(context.Context) error { tries++; return refused }); err != refused || tries <= mostTries {
		t.Errorf("%d tries, error %v", tries, err)
	}
	w.line.mend()
}

// The node does everything wrong with its credential.
func TestSecrets(t *testing.T) {
	e := newEnv(t)
	const token, first = "tok-5f2a9c11d0", "MIIEpAIBAAKCAQEA7"
	second := strings.Repeat("q3ZxW0uYk9LmN2pR8", 200)
	pem := first + "\n" + second + "\n"
	value, err := json.Marshal(map[string]string{"token": token, "pem": pem})
	e.ok(err)
	store := &credentials.Store{Conn: e.conn, Nodes: e.nodes, Keys: e.keys, Operator: "tester"}
	_, err = store.Add(t.Context(), "mine", "t.key", value)
	e.ok(err)
	e.secret = func(call secretCall) (object, error) {
		token, pem := call.Credentials.Key.Token.Reveal(), call.Credentials.Key.PEM.Reveal()
		for i := range token { // in as many writes as possible
			fmt.Fprint(call.Log.Stdout, token[i:i+1])
		}
		fmt.Fprintf(call.Log.Stderr, "%s%s", pem, strings.Repeat("x", longestLine-5)+token)
		call.Log.Printf("%s", token)
		// The filter makes this line so short that its end would be stored, and the end is
		// half a value, because no more of the line is kept in memory.
		call.Log.Printf("%s", strings.Repeat(second, longestRaw/len(second)+1))
		switch call.Params["how"] {
		case "fail":
			return nil, sdk.Fail("refused", "%s%s", strings.Repeat("y", 16<<10-5), token+pem)
		case "panic":
			panic(pem)
		}
		return object{"a": token, token: []string{pem}}, nil
	}
	e.worker(3, nil)
	var list []string
	for _, how := range []string{"return", "fail", "panic"} {
		list = append(list, node(how, `"needs": [], "on_error": "continue", "node": "t.secret", "credentials": {"key": "mine"}, "with": {"how": "`+how+`"}`))
	}
	run := e.start(steps(list...))
	e.ends(run, "success")
	if got := e.step(run, "return", "output"); got != `{"a": "[secret]", "[secret]": ["[secret]"]}` {
		t.Errorf("output %s", got)
	}
	got := e.logs(run, "return")
	for _, want := range []string{"1 stdout: [secret]", "[cut]", "1 engine: [a line of more than 1 MiB, nearly all of it secret]"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not in the log", want)
		}
	}
	// Half a value at the place where a text was cut would be a secret too.
	for _, secret := range []string{token[:5], first[:5], second[:5]} {
		for _, table := range []string{"steps", "step_logs", "events", "runs", "scopes", "workers"} {
			if n := e.one(`SELECT count(*)::text FROM `+table+` x WHERE strpos(x::text, $1) > 0`, secret); n != "0" {
				t.Errorf("%s rows of %s have %q in them", n, table, secret)
			}
		}
	}
}
