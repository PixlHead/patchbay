// Package upkeep is what "engine serve" does besides carrying out steps, as
// docs/design/m3-running.md and m4-containers.md describe: it finds the steps of workers that
// died and those past their time limit, sends the engine's own pings, and is the clock for
// timers, for the time limits of containers and for requests that nobody answers. It also starts the runs of schedules, and runs
// that wait for a place, if whoever made that place did not. docs/design/m5-triggers.md has the
// reasons. Any number of processes can do so at once.
package upkeep

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/run"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Send sends one ping. The error must have no secret in it: it is stored.
type Send func(context.Context, run.Ping) error

// Config is what the upkeep needs.
type Config struct {
	Pool  *pgxpool.Pool // signed in as wf_engine
	Nodes *catalog.Catalog

	// Sender gives the way to send pings, and is asked again each time, so that a new
	// credential is used from then on. While it returns an error the pings wait, and none of
	// their attempts is used up. They also wait when there is no Sender.
	Sender func(context.Context) (Send, error)

	// CatchUp is how many missed slots are run for a schedule that does not say so itself.
	CatchUp definition.CatchUp

	// Restarts is how often a step goes back to the queue because its worker was lost. With 0 it
	// always fails.
	Restarts int32

	// Say takes one line at a time for the operator, from any goroutine.
	Say func(format string, args ...any)
}

// timing holds every interval. The tests use shorter ones.
type timing struct {
	every  time.Duration // between two looks at the steps, and at the pings
	tick   time.Duration // between two looks of the clock, when there is nothing to do
	calm   time.Duration // that the database must have been there before a step is taken from its worker
	pause  time.Duration // between two looks, after which the database counts as having been away
	silent time.Duration // without a heartbeat, after which a worker counts as lost
	grace  time.Duration // past its time limit that a step gets
	answer time.Duration // that the database gets for one transaction
	send   time.Duration // that a ping gets to go out
	once   time.Duration // that the database gets to store what became of it, before that is tried again
	lease  time.Duration // after which another process may send a ping
	again  time.Duration // before the result of a ping is stored again
}

// grace is longer than silent, so that the step of a dead worker is recorded as lost. pause
// is so short that a heartbeat still gets through in time after an interruption that long.
var normal = timing{
	every: 5 * time.Second, tick: time.Second, calm: 30 * time.Second, pause: 20 * time.Second, silent: 30 * time.Second, grace: time.Minute,
	answer: time.Minute, send: 15 * time.Second, once: 5 * time.Second, lease: time.Minute, again: time.Second,
}

// Upkeep keeps runs moving that no worker moves along.
type Upkeep struct {
	Config
	engine *run.Engine
	times  timing
}

// New makes an Upkeep.
func New(c Config) *Upkeep {
	return &Upkeep{Config: c, engine: run.New(c.Nodes), times: normal}
}

// Run works until ctx ends, and finishes what it has begun by then.
func (u *Upkeep) Run(ctx context.Context) {
	var all sync.WaitGroup
	all.Go(func() {
		calm := unknown
		u.repeat(ctx, u.times.every, look{failed: "could not look for lost steps", at: func() (bool, error) {
			err := u.takeSteps(ctx, &calm)
			if err != nil {
				calm = unknown
			}
			return false, err
		}})
	})
	// Apart, because it looks more often. And it need not wait after the database was away: a
	// timer that is due stays due.
	all.Go(func() {
		u.repeat(ctx, u.times.tick, look{failed: "could not move on what waits for a time", at: func() (bool, error) { return u.lookAtClock(ctx) }})
	})
	// Apart, so that a long queue or a long catch-up does not hold up the timers, nor the other
	// way round.
	all.Go(func() {
		u.repeat(ctx, u.times.tick,
			look{failed: "could not start the runs that wait", at: func() (bool, error) { return u.lookAtQueues(ctx) }},
			look{failed: "could not start the runs of schedules", at: func() (bool, error) { return u.lookAtSchedules(ctx) }})
	})
	// Apart, because Discord can be slow.
	if u.Sender != nil {
		all.Go(func() {
			u.repeat(ctx, u.times.every, look{failed: "no pings are sent", at: func() (bool, error) { return false, u.sendPings(ctx) }})
		})
	}
	all.Wait()
}

// look is something that is done again and again.
type look struct {
	at      func() (more bool, err error)
	failed  string // what to say before an error
	trouble string // the error of the last time
}

// repeat takes these looks in turn until ctx ends, and again at once while one of them returns
// true. It says what goes wrong once, and not every few seconds.
func (u *Upkeep) repeat(ctx context.Context, pause time.Duration, looks ...look) {
	for {
		again := false
		for i := range looks {
			l := &looks[i]
			more, err := l.at()
			switch {
			case ctx.Err() != nil:
				return
			case err == nil && l.trouble != "":
				u.Say("%s: this is over", l.failed)
				l.trouble = ""
			case err != nil && err.Error() != l.trouble:
				u.Say("%s: %v", l.failed, err)
				l.trouble = err.Error()
			}
			again = again || more
		}
		if !again && !sleep(ctx, pause) {
			return
		}
	}
}

// mostDue is how many timers, how many containers and how many requests one look of the clock takes.
const mostDue = 100

// lookAtClock lets the waits go on whose time has come, and fails the containers past their
// time limit and the steps that nobody has approved in time. It returns true if there may be more to do at once. Each one has its own
// transaction, so that a run with a fault does not hold up the others.
func (u *Upkeep) lookAtClock(ctx context.Context) (more bool, err error) {
	asking, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	due, err := run.ListDue(asking, u.Pool, mostDue)
	if err != nil {
		return false, err
	}
	var first error
	for _, d := range due {
		if ctx.Err() != nil {
			break
		}
		woken, err := u.wake(ctx, d)
		if err != nil && first == nil {
			first = fmt.Errorf("step %s/%s: %w", d.Run, d.Path, err)
		}
		more = more || woken
	}
	return more, first
}

func (u *Upkeep) wake(ctx context.Context, d run.Due) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	woken, err := u.engine.Wake(ctx, u.Pool, d)
	switch {
	case woken && d.Late:
		u.Say("step %s/%s: its time limit was reached, and the step failed", d.Run, d.Path)
	case woken && d.Unanswered:
		u.Say("step %s/%s: nobody answered its request for approval in time, and the step failed", d.Run, d.Path)
	}
	return woken, err
}

// mostQueues is how many workflows one look at the queues takes.
const mostQueues = 100

// lookAtQueues starts the next run of each workflow that has both one that waits and a place for
// it. Usually whoever ends a run has done so. This is for a process that died in between, and for
// a limit that was raised. It returns true if there may be more to do at once. Each run has its
// own transaction, and each workflow its turn.
func (u *Upkeep) lookAtQueues(ctx context.Context) (more bool, err error) {
	asking, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	workflows, err := run.ListRoom(asking, u.Pool, mostQueues)
	if err != nil {
		return false, err
	}
	var first error
	for _, workflow := range workflows {
		if ctx.Err() != nil {
			break
		}
		started, err := u.startNext(ctx, workflow)
		if err != nil && first == nil {
			first = fmt.Errorf("workflow %s: %w", workflow, err)
		}
		more = more || started
	}
	return more, first
}

func (u *Upkeep) startNext(ctx context.Context, workflow string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	return u.engine.StartNext(ctx, u.Pool, workflow)
}

// mostSchedules is how many schedules one look takes. The longest overdue come first, and one that
// cannot go on stays there. So it takes this many of those to keep the others waiting.
const mostSchedules = 1000

// lookAtSchedules starts the runs of the slots that have come. Each schedule gets one transaction
// and then the next one has its turn, so that a long catch-up holds up no other. It returns true
// if there may be more to do at once.
func (u *Upkeep) lookAtSchedules(ctx context.Context) (more bool, err error) {
	asking, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	due, err := run.ListSchedules(asking, u.Pool, mostSchedules)
	if err != nil {
		return false, err
	}
	var first error
	for _, d := range due {
		if ctx.Err() != nil {
			break
		}
		fired, err := u.fire(ctx, d)
		if err != nil && first == nil {
			first = fmt.Errorf("trigger %s of workflow %s: %w", d.Trigger, d.Workflow, err)
		}
		more = more || fired
	}
	return more, first
}

func (u *Upkeep) fire(ctx context.Context, d run.DueSchedule) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	return u.engine.Fire(ctx, u.Pool, d, u.CatchUp)
}

// calm knows for how long the database has been there without a break. It uses the clock of
// the database, which also shows when the whole machine was asleep.
type calm struct{ since, last time.Time }

// unknown is what is known at the start, and after an error.
var unknown calm

// at notes that the database was there now, and returns for how long.
func (c *calm) at(now time.Time, pause time.Duration) time.Duration {
	if away := now.Sub(c.last); c.last.IsZero() || away > pause || away < 0 {
		c.since = now
	}
	c.last = now
	return now.Sub(c.since)
}

// takeSteps takes the steps from their workers that are lost or past their time limit. When
// the database was away every heartbeat is old, though the workers are fine. So it first
// gives them time for another one.
func (u *Upkeep) takeSteps(ctx context.Context, c *calm) error {
	asking, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	now, err := db.New(u.Pool).DatabaseNow(asking)
	if err != nil {
		return err
	}
	if c.at(now.Time, u.times.pause) < u.times.calm {
		return nil
	}
	// In this order: the step of a dead worker can be past its time limit as well.
	lost, err := u.transact(ctx, func(ctx context.Context) ([]run.Taken, error) {
		return u.engine.Reap(ctx, u.Pool, u.times.silent, u.Restarts)
	})
	for _, s := range lost {
		what := "failed"
		if s.Requeued {
			what = "is in the queue again"
		}
		u.Say("step %s, attempt %d: worker %s stopped responding, and the step %s", s.Key(), s.Number, s.Worker, what)
	}
	if err != nil {
		return err
	}
	late, err := u.transact(ctx, func(ctx context.Context) ([]run.Taken, error) {
		return u.engine.Expire(ctx, u.Pool, u.times.grace)
	})
	for _, s := range late {
		u.Say("step %s, attempt %d: no worker reported on it in time, and the step failed", s.Key(), s.Number)
	}
	return err
}

func (u *Upkeep) transact(ctx context.Context, f func(context.Context) ([]run.Taken, error)) ([]run.Taken, error) {
	ctx, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	return f(ctx)
}

// sendPings sends what is due. After a ping that did not go out it stops for now: the others
// would probably use up their attempts for nothing, and Discord limits how many it takes.
func (u *Upkeep) sendPings(ctx context.Context) error {
	asking, cancel := context.WithTimeout(ctx, u.times.answer)
	defer cancel()
	send, err := u.Sender(asking)
	if err != nil {
		return err
	}
	for ctx.Err() == nil {
		if more, err := u.sendPing(ctx, send); err != nil || !more {
			return err
		}
	}
	return nil
}

// sendPing sends the oldest ping that is due, and says whether to go on with the next one.
// It is not broken off when ctx ends, or the ping would be sent again.
func (u *Upkeep) sendPing(ctx context.Context, send Send) (more bool, err error) {
	alive := context.WithoutCancel(ctx)
	claiming, cancel := context.WithTimeout(alive, u.times.answer)
	defer cancel()
	p, err := run.ClaimPing(claiming, u.Pool, u.times.lease)
	if err != nil || p == nil {
		return false, err
	}
	claimed := time.Now()
	sending, cancel := context.WithTimeout(alive, u.times.send)
	defer cancel()
	refused := send(sending, p.Ping)

	givenUp := false
	report := func(ctx context.Context) error { return run.PingSent(ctx, u.Pool, p) }
	if refused != nil {
		report = func(ctx context.Context) (err error) {
			givenUp, err = run.PingFailed(ctx, u.Pool, p, refused.Error())
			return err
		}
	}
	for {
		answer, cancel := context.WithTimeout(alive, u.times.once)
		err = report(answer)
		cancel()
		if err == nil || errors.Is(err, run.ErrPingTaken) || time.Since(claimed) >= u.times.lease || !sleep(ctx, u.times.again) {
			break
		}
	}
	switch {
	case err != nil && refused == nil:
		u.Say("ping %d was sent, but this could not be stored: %v", p.ID, err)
	case refused != nil && givenUp:
		u.Say("ping %d about run %s was given up after %d attempts: %v", p.ID, p.Run, p.Number, refused)
	case refused != nil:
		u.Say("ping %d about run %s was not sent in attempt %d: %v", p.ID, p.Run, p.Number, refused)
	}
	return err == nil && refused == nil, nil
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
