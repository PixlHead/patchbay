// Package worker carries out the steps of runs, as docs/design/m3-running.md describes. It
// takes steps from the queue, runs their nodes and reports what came out. What follows from
// a result is up to core/run.
package worker

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Config is what a worker needs.
type Config struct {
	Pool    *pgxpool.Pool // signed in as wf_engine. The worker makes one more connection, to listen
	Nodes   *catalog.Catalog
	Keys    *credentials.Keys
	Version string   // of the engine
	Lanes   []string // the lanes to take steps from
	Slots   int      // how many steps to run at once

	// Say takes one line at a time for the operator, from any goroutine. No line has an
	// input, an output or the message of a node in it.
	Say func(format string, args ...any)
}

// timing holds every interval of a worker. The tests use shorter ones.
type timing struct {
	poll      time.Duration // between two looks at the queue when nobody says that there is work
	heartbeat time.Duration
	silence   time.Duration // without a heartbeat that got through, after which nodes are stopped
	grace     time.Duration // that a node gets to stop
	drain     time.Duration // that running steps get when the worker stops
	answer    time.Duration // that the database gets for one transaction
	once      time.Duration // that it gets for something that is tried only once
	again     time.Duration // before something that failed is tried again
	logs      time.Duration // between two batches of log lines
	upkeep    time.Duration // between two looks at the partitions of the event log
}

// silence and grace are 30 seconds together. After those a step counts as lost, and by then
// its node must have stopped.
var normal = timing{
	poll: 2 * time.Second, heartbeat: 5 * time.Second, silence: 20 * time.Second, grace: 10 * time.Second,
	drain: 30 * time.Second, answer: time.Minute, once: 5 * time.Second, again: time.Second, logs: time.Second, upkeep: 24 * time.Hour,
}

// Worker takes steps from the queue and carries them out.
type Worker struct {
	Config
	self   run.Worker
	engine *run.Engine
	store  *credentials.Store
	times  timing
}

// New makes a worker. Its id is new each time: a worker that starts again is another one.
func New(c Config) (*Worker, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	self := run.Worker{Hostname: host, PID: os.Getpid(), Version: c.Version, Lanes: c.Lanes}
	self.ID = fmt.Sprintf("%s/%d/%s", host, self.PID, rand.Text()[:8])
	return &Worker{
		Config: c, self: self, engine: run.New(c.Nodes), times: normal,
		store: &credentials.Store{Conn: c.Pool, Nodes: c.Nodes, Keys: c.Keys},
	}, nil
}

// ID is the name of this worker in the database.
func (w *Worker) ID() string { return w.self.ID }

// errStopped ends the steps that are still running when the worker has waited long enough.
var errStopped = errors.New("the worker stopped")

// Run works until ctx ends. It then takes no more steps, and waits for those that are
// running. The error says why it could not start, or how many steps it had to leave.
func (w *Worker) Run(ctx context.Context) error {
	if err := save.Prepare(ctx, w.Pool); err != nil {
		return err
	}
	// Before the first claim, so that nothing is queued unnoticed between the two.
	listener, err := w.listen(ctx)
	if err != nil {
		return err
	}
	if err := run.WorkerStarted(ctx, w.Pool, w.self); err != nil {
		listener.Close(context.WithoutCancel(ctx))
		return err
	}

	// Everything but the claiming goes on after ctx has ended.
	alive, kill := context.WithCancelCause(context.WithoutCancel(ctx))
	defer kill(nil)
	wake := make(chan struct{}, 1)
	var others sync.WaitGroup
	others.Go(func() { w.hear(alive, listener, wake) })
	others.Go(func() { w.upkeep(alive) })

	steps := w.work(ctx, alive, wake)
	left := w.drain(steps)
	if left > 0 {
		kill(errStopped)
		steps.wait()
	} else {
		answer, cancel := context.WithTimeout(alive, w.times.once)
		if err := run.WorkerStopped(answer, w.Pool, w.self); err != nil { // once: nothing depends on it
			w.Say("could not store that the worker stopped: %v", err)
		}
		cancel()
	}
	kill(nil)
	others.Wait()
	if left > 0 {
		return fmt.Errorf("%d steps were still running after %v, and now count as lost", left, w.times.drain)
	}
	return nil
}

// running counts the steps that the worker has.
type running struct {
	slots chan struct{} // has an entry for each
	group sync.WaitGroup
}

func (r *running) wait() { r.group.Wait() }

// work takes steps until ctx ends. Each one is carried out while alive lasts.
func (w *Worker) work(ctx, alive context.Context, wake <-chan struct{}) *running {
	r := &running{slots: make(chan struct{}, w.Slots)}
	trouble := ""
	for {
		select {
		case <-ctx.Done():
			return r
		case r.slots <- struct{}{}:
		}
		if ctx.Err() != nil { // both were possible
			<-r.slots
			return r
		}
		// The time limit and the silence count from here, a moment before the database
		// begins to count. The claim itself ignores that ctx ends: the step could be taken
		// and nobody would know.
		claimed := time.Now()
		answer, cancel := context.WithTimeout(alive, w.times.answer)
		step, err := run.Claim(answer, w.Pool, w.self.ID, w.Lanes)
		cancel()
		if step != nil {
			trouble = ""
			r.group.Go(func() {
				defer func() { <-r.slots }()
				w.carryOut(alive, step, claimed)
			})
			continue
		}
		<-r.slots
		switch {
		case err == nil && trouble != "":
			w.Say("the queue can be read again")
			trouble = ""
		case err != nil && err.Error() != trouble: // once, and not every two seconds
			w.Say("could not take a step: %v", err)
			trouble = err.Error()
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-time.After(w.times.poll):
		}
	}
}

// drain waits for the running steps and returns how many are left when the time is up.
func (w *Worker) drain(r *running) (left int) {
	if n := len(r.slots); n > 0 {
		w.Say("stopping: waiting up to %v for %d running steps", w.times.drain, n)
	}
	done := make(chan struct{})
	go func() {
		r.wait()
		close(done)
	}()
	select {
	case <-done:
		return 0
	case <-time.After(w.times.drain):
		return len(r.slots)
	}
}

// listen makes the connection that hears of new steps.
func (w *Worker) listen(ctx context.Context) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, w.times.answer)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, w.Pool.Config().ConnConfig)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "LISTEN step_queued"); err != nil {
		conn.Close(ctx)
		return nil, err
	}
	return conn, nil
}

// hear wakes the worker when a step is queued in one of its lanes. When the connection
// breaks it makes another one. Until then the worker finds steps by looking.
func (w *Worker) hear(ctx context.Context, conn *pgx.Conn, wake chan<- struct{}) {
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			conn.Close(closing)
			cancel()
			for conn = nil; conn == nil; {
				if !sleep(ctx, w.times.again) {
					return
				}
				conn, _ = w.listen(ctx) // the claims say what is wrong with the database
			}
		} else if !slices.Contains(w.Lanes, n.Payload) {
			continue
		}
		select {
		case wake <- struct{}{}:
		default: // it has not looked since the last time
		}
	}
}

// upkeep says that the worker is there, and gives the event log its next months. Without
// that a worker that runs for a few months could store nothing any more.
func (w *Worker) upkeep(ctx context.Context) {
	prepared := time.Now()
	for sleep(ctx, w.times.heartbeat) {
		answer, cancel := context.WithTimeout(ctx, w.times.answer)
		_ = db.New(w.Pool).WorkerSeen(answer, w.self.ID) // the next one may get through
		if time.Since(prepared) >= w.times.upkeep {
			if err := save.Prepare(answer, w.Pool); err == nil {
				prepared = time.Now()
			} else if ctx.Err() == nil {
				w.Say("could not prepare the event log for the next months: %v", err)
			}
		}
		cancel()
	}
}

// mostTries is how often something is tried that the database refuses.
const mostTries = 5

// insist runs f, one transaction, until it succeeds. While the database cannot be reached
// it goes on for as long as ctx lasts. It gives up on ErrNotYours, and after mostTries if
// the database is there and f fails all the same.
func (w *Worker) insist(ctx context.Context, f func(context.Context) error) error {
	for tries := 1; ; tries++ {
		answer, cancel := context.WithTimeout(ctx, w.times.answer)
		err := f(answer)
		cancel()
		if err == nil || errors.Is(err, run.ErrNotYours) || ctx.Err() != nil {
			return err
		}
		if !w.reachable(ctx) {
			tries = 0
		}
		if tries == mostTries || !sleep(ctx, w.times.again) {
			return err
		}
	}
}

func (w *Worker) reachable(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, w.times.once)
	defer cancel()
	return w.Pool.Ping(ctx) == nil
}

// sleep returns false when ctx ends first.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
