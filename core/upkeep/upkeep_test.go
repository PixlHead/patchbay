package upkeep

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// quick takes steps from their workers from the first look on, unless a test changes that.
var quick = timing{
	every: 10 * time.Millisecond, tick: 10 * time.Millisecond, calm: 0, pause: 20 * time.Second, silent: 30 * time.Second, grace: time.Minute,
	answer: 20 * time.Second, send: 20 * time.Second, once: 20 * time.Second, lease: time.Minute, again: 10 * time.Millisecond,
}

// The nodes are never run: a test plays the worker.
const manifestOfNodes = `{
  "manifest_version": "v1alpha1", "module": "t", "version": "1.0.0", "title": "Test",
  "nodes": [
    {"name": "safe", "title": "Safe", "description": "Can run twice.", "params": {"type": "object"}, "capabilities": [], "idempotency": "safe"},
    {"name": "unsafe", "title": "Unsafe", "description": "Runs once.", "params": {"type": "object"}, "capabilities": [], "idempotency": "unsafe"}
  ]
}`

type env struct {
	*testing.T
	cfg  migrate.Config
	conn *pgx.Conn
	Config
	engine *run.Engine
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	idle := testnodes.Idle[sdk.None]()
	nodes := testnodes.Catalog(t, sdk.Module{Manifest: []byte(manifestOfNodes), Nodes: map[string]sdk.Node{"safe": idle, "unsafe": idle}})
	e := &env{T: t, cfg: testdb.New(t), Config: Config{Nodes: nodes, Restarts: run.DefaultRestarts}, engine: run.New(nodes)}
	e.conn = testdb.Engine(t, e.cfg)
	return e
}

func (e *env) ok(err error) {
	e.Helper()
	if err != nil {
		e.Fatal(err)
	}
}

func (e *env) exec(sql string, args ...any) {
	e.Helper()
	_, err := e.conn.Exec(e.Context(), sql, args...)
	e.ok(err)
}

func (e *env) one(sql string, args ...any) string {
	e.Helper()
	var s *string
	e.ok(e.conn.QueryRow(e.Context(), sql, args...).Scan(&s))
	if s == nil {
		return "null"
	}
	return *s
}

func (e *env) until(want, sql string, args ...any) {
	e.Helper()
	got := ""
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if got = e.one(sql, args...); got == want {
			return
		}
	}
	e.Fatalf("%s gave %s, want %s", sql, got, want)
}

// start starts a run of one step and claims the step.
func (e *env) start(node string) (string, run.Attempt) {
	e.Helper()
	_, err := save.Definition(e.Context(), e.conn, []byte(`{"schema_version": "v1alpha1", "id": "flow", "steps": [{"id": "a", "type": "node", "node": "`+node+`"}]}`), e.Nodes, "tester")
	e.ok(err)
	started, err := e.engine.Start(e.Context(), e.conn, "flow", []byte(`{}`), "wf_engine")
	e.ok(err)
	c, err := run.Claim(e.Context(), e.conn, "w1", []string{"default"})
	e.ok(err)
	return started.ID, c.Attempt
}

// outbox makes this many runs fail, so that there is a ping for each.
func (e *env) outbox(n int) (runs []string) {
	e.Helper()
	for range n {
		id, a := e.start("t.safe")
		e.ok(e.engine.Fail(e.Context(), e.conn, a, &sdk.Error{Code: "busy", Message: "no"}))
		runs = append(runs, id)
	}
	return runs
}

// started is an Upkeep that works until the test ends, or until stop.
type started struct {
	stop context.CancelFunc
	over chan struct{}

	mu    sync.Mutex
	said  []string
	down  bool
	conns []net.Conn
}

func (s *started) says() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.said, "\n")
}

// hear waits until it has said a line that ends like this. After an outage each loop says
// that it is over, in any order.
func (e *env) hear(s *started, end string) {
	e.Helper()
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(s.says()+"\n", end+"\n"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.Fatalf("said %q, want the end %q", s.says(), end)
		}
	}
}

// line cuts the way to the database, or mends it.
func (s *started) line(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down = down; down {
		for _, c := range s.conns {
			c.Close()
		}
		s.conns = nil
	}
}

func (s *started) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return nil, errors.New("the line is cut")
	}
	conn, err := new(net.Dialer).DialContext(ctx, network, addr)
	if err == nil {
		s.conns = append(s.conns, conn)
	}
	return conn, err
}

func (e *env) upkeep(sender func(context.Context) (Send, error), change func(*timing)) *started {
	e.Helper()
	s := &started{over: make(chan struct{})}
	c, err := pgxpool.ParseConfig(e.cfg.URL(migrate.EngineUser, e.cfg.EnginePassword, e.cfg.Database))
	e.ok(err)
	c.MaxConns, c.ConnConfig.DialFunc = 3, s.dial
	pool, err := pgxpool.NewWithConfig(e.Context(), c)
	e.ok(err)
	u := New(Config{Pool: pool, Nodes: e.Nodes, CatchUp: e.CatchUp, Restarts: e.Restarts, Sender: sender, Say: func(format string, args ...any) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.said = append(s.said, fmt.Sprintf(format, args...))
	}})
	u.times = quick
	if change != nil {
		change(&u.times)
	}
	ctx, stop := context.WithCancel(context.Background())
	s.stop = stop
	go func() {
		defer close(s.over)
		u.Run(ctx)
	}()
	e.Cleanup(func() {
		stop()
		<-s.over
		pool.Close()
	})
	return s
}

const (
	statusOf = `SELECT status || ' ' || coalesce(error->>'code', '-') FROM steps WHERE run_id = $1`
	silent   = `UPDATE steps SET last_ping = now() - interval '31 seconds' WHERE status = 'running'`
	overdue  = `UPDATE steps SET timeout_at = now() - interval '61 seconds' WHERE status = 'running'`
)

func TestCalm(t *testing.T) {
	var c calm
	at := func(second int) time.Duration { return c.at(time.Unix(int64(1000+second), 0), 20*time.Second) }
	for _, tc := range []struct{ now, want int }{
		{0, 0}, {5, 5}, {25, 25}, {30, 30}, // a gap of 20 is no break
		{51, 0}, {56, 5}, // one of 21 is
		{40, 0}, {45, 5}, // and so is a clock that was set back
	} {
		if got := at(tc.now); got != time.Duration(tc.want)*time.Second {
			t.Errorf("at %d: %v, want %d seconds", tc.now, got, tc.want)
		}
	}
	c = calm{}
	if got := at(46); got != 0 {
		t.Errorf("after an error: %v", got)
	}
}

// The numbers of the design, and what they have to do with each other.
func TestIntervals(t *testing.T) {
	n := normal
	if n.every != 5*time.Second || n.silent != 30*time.Second || n.grace != time.Minute || n.calm != 30*time.Second || n.tick != time.Second {
		t.Errorf("%+v", n)
	}
	// A worker's heartbeat comes every 5 seconds.
	if n.pause+2*5*time.Second > n.silent || n.send+n.once >= n.lease || n.send+n.once >= 30*time.Second {
		t.Errorf("%+v", n)
	}
}

func TestLostAndOverdueSteps(t *testing.T) {
	e := newEnv(t)
	// A dead worker is recorded as one, also when the time limit has passed.
	id, _ := e.start("t.unsafe")
	e.exec(silent)
	e.exec(overdue)
	s := e.upkeep(nil, nil)
	e.until("failed worker_lost", statusOf, id)
	want := []string{"step " + id + "/a, attempt 1: worker w1 stopped responding, and the step failed"}

	id, _ = e.start("t.safe")
	e.exec(silent)
	e.until("queued worker_lost", statusOf, id)
	want = append(want, "step "+id+"/a, attempt 1: worker w1 stopped responding, and the step is in the queue again")
	_, err := e.engine.Cancel(t.Context(), e.conn, id, "wf_engine")
	e.ok(err)

	id, _ = e.start("t.unsafe")
	e.exec(silent)
	e.until("failed worker_lost", statusOf, id)
	want = append(want, "step "+id+"/a, attempt 1: worker w1 stopped responding, and the step failed")

	id, _ = e.start("t.safe")
	e.exec(overdue)
	e.until("failed timeout", statusOf, id)
	want = append(want, "step "+id+"/a, attempt 1: no worker reported on it in time, and the step failed")

	e.hear(s, want[3])
	if got := s.says(); got != strings.Join(want, "\n") {
		t.Errorf("said:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

// Nobody is lost right after a start: every worker may just have lost the database too.
func TestNothingIsTakenAtTheStart(t *testing.T) {
	e := newEnv(t)
	id, _ := e.start("t.safe")
	e.exec(silent)
	began := time.Now()
	e.upkeep(nil, func(t *timing) { t.calm = 700 * time.Millisecond })
	e.until("queued worker_lost", statusOf, id)
	if took := time.Since(began); took < 700*time.Millisecond {
		t.Errorf("the step was taken after %v", took)
	}
}

// While the database is away no heartbeat gets through. When it is back, the reaper can be
// faster than the workers.
func TestOutage(t *testing.T) {
	e := newEnv(t)
	const calm = 2 * time.Second
	s := e.upkeep(nil, func(t *timing) { t.calm = calm })
	id, _ := e.start("t.unsafe")
	time.Sleep(calm + 100*time.Millisecond) // calm enough by now
	s.line(true)
	for i := 0; !strings.Contains(s.says(), "could not look for lost steps: "); i++ {
		if time.Sleep(5 * time.Millisecond); i > 4000 {
			t.Fatal("it did not notice")
		}
	}
	e.exec(silent)
	s.line(false)
	time.Sleep(200 * time.Millisecond) // many looks
	e.exec(`UPDATE steps SET last_ping = now()`)
	e.hear(s, "could not look for lost steps: this is over")
	time.Sleep(calm + 100*time.Millisecond)
	if got := e.one(statusOf, id); got != "running -" {
		t.Fatalf("a worker that was fine lost its step: %s", got)
	}
	// It goes on after that.
	e.exec(silent)
	e.until("failed worker_lost", statusOf, id)
}

// inbox is a fake Discord.
type inbox struct {
	mu    sync.Mutex
	runs  []string
	fails error
}

func (b *inbox) send(_ context.Context, p run.Ping) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fails != nil {
		return b.fails
	}
	b.runs = append(b.runs, p.Run)
	return nil
}

func (b *inbox) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fails = err
}

func (b *inbox) sender(context.Context) (Send, error) { return b.send, nil }

const (
	outbox = `SELECT string_agg(status || ' ' || attempts, ', ' ORDER BY id) FROM notifications`
	events = `SELECT count(*)::text FROM events WHERE type = $1`
)

func TestPings(t *testing.T) {
	e := newEnv(t)
	runs := e.outbox(3)
	var b inbox
	s := e.upkeep(b.sender, nil)
	e.until("sent 1, sent 1, sent 1", outbox)
	e.until("3", events, "notification.sent")
	runs = append(runs, e.outbox(1)...)
	e.until("sent 1, sent 1, sent 1, sent 1", outbox)
	s.stop()
	<-s.over
	if !slices.Equal(b.runs, runs) || s.says() != "" {
		t.Errorf("sent %v, want %v; said %q", b.runs, runs, s.says())
	}
}

// Several processes share the outbox.
func TestPingsOfSeveralSenders(t *testing.T) {
	e := newEnv(t)
	runs := e.outbox(20)
	var b inbox
	for range 4 {
		e.upkeep(b.sender, nil)
	}
	e.until("20", events, "notification.sent")
	b.mu.Lock()
	defer b.mu.Unlock()
	slices.Sort(b.runs)
	slices.Sort(runs)
	if !slices.Equal(b.runs, runs) {
		t.Errorf("%d pings for %d runs", len(b.runs), len(runs))
	}
}

// Discord refuses. The first ping waits for its next attempt, and each look tries one other.
func TestPingThatDoesNotGoOut(t *testing.T) {
	e := newEnv(t)
	runs := e.outbox(2)
	b := inbox{fails: errors.New("Discord answered 503")}
	s := e.upkeep(b.sender, nil)
	e.until("Discord answered 503, Discord answered 503", `SELECT string_agg(last_error, ', ') FROM notifications`)
	if got := e.one(outbox); got != "pending 1, pending 1" {
		t.Errorf("the outbox: %s", got)
	}
	b.fail(nil)
	e.exec(`UPDATE notifications SET next_attempt_at = now()`) // as after 10 seconds
	e.until("sent 2, sent 2", outbox)
	var want []string
	for i, id := range runs {
		want = append(want, fmt.Sprintf("ping %d about run %s was not sent in attempt 1: Discord answered 503", i+1, id))
	}
	if got := s.says(); got != strings.Join(want, "\n") {
		t.Errorf("said:\n%s", got)
	}

	b.fail(errors.New("Discord answered 404"))
	e.outbox(1)
	e.exec(`UPDATE notifications SET attempts = 9, next_attempt_at = now() WHERE status = 'pending'`)
	e.until("failed 10", `SELECT status || ' ' || attempts FROM notifications ORDER BY id DESC LIMIT 1`)
	e.until("1", events, "notification.failed")
}

// One look must not use up an attempt of every ping there is.
func TestOneFailureEndsTheLook(t *testing.T) {
	e := newEnv(t)
	e.outbox(3)
	b := inbox{fails: errors.New("no")}
	e.upkeep(b.sender, func(t *timing) { t.every = time.Hour })
	e.until("pending 1, pending 0, pending 0", outbox)
	time.Sleep(200 * time.Millisecond)
	if got := e.one(outbox); got != "pending 1, pending 0, pending 0" {
		t.Errorf("the outbox: %s", got)
	}
}

// Without its credential nothing can be sent. That is said once, and the pings wait.
func TestNoWayToSend(t *testing.T) {
	e := newEnv(t)
	e.outbox(1)
	var b inbox
	var mu sync.Mutex
	looks := 0
	s := e.upkeep(func(context.Context) (Send, error) {
		mu.Lock()
		defer mu.Unlock()
		if looks++; looks < 5 {
			return nil, errors.New("the credential is gone")
		}
		return b.send, nil
	}, nil)
	e.until("sent 1", outbox) // the first attempt
	e.hear(s, "this is over")
	if got := s.says(); got != "no pings are sent: the credential is gone\nno pings are sent: this is over" {
		t.Errorf("said %q", got)
	}
}

// A ping that is on its way when the engine stops is noted, or the next one would send it
// again. And a slow Discord does not hold up the reaper.
func TestPingOnItsWay(t *testing.T) {
	e := newEnv(t)
	e.outbox(2)
	sending, finish := make(chan struct{}), make(chan struct{})
	s := e.upkeep(func(context.Context) (Send, error) {
		return func(ctx context.Context, _ run.Ping) error {
			sending <- struct{}{}
			<-finish
			return ctx.Err()
		}, nil
	}, nil)
	<-sending
	id, _ := e.start("t.safe")
	e.exec(silent)
	e.until("queued worker_lost", statusOf, id)
	s.stop()
	time.Sleep(50 * time.Millisecond)
	close(finish)
	<-s.over
	if got := e.one(outbox); got != "sent 1, pending 0, pending 0" {
		t.Errorf("the outbox: %s", got)
	}
}

// The database goes away while a ping is on its way. It is stored as sent when it is back.
func TestOutageDuringAPing(t *testing.T) {
	e := newEnv(t)
	e.outbox(1)
	sending, finish := make(chan struct{}), make(chan struct{})
	s := e.upkeep(func(context.Context) (Send, error) {
		return func(context.Context, run.Ping) error {
			sending <- struct{}{}
			<-finish
			return nil
		}, nil
	}, nil)
	<-sending
	s.line(true)
	close(finish)
	time.Sleep(100 * time.Millisecond)
	s.line(false)
	e.until("sent 1", outbox)
	e.until("1", events, "notification.sent")
}
