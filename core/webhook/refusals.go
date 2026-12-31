package webhook

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/PixlHead/patchbay/core/run"
)

// refusals counts the calls that were refused. Anyone can call, and the event log is kept forever.
// So the first call of its kind gives an event at once, and after that one a minute has the count.
type refusals struct {
	mu    sync.Mutex
	kinds map[kind]*tally
	wake  chan struct{} // there is something to tell
}

// kind is a reason that a trigger had to refuse calls. The trigger is empty if it is not known,
// and then there is a line for the operator but no event. So strangers cannot make many kinds.
type kind struct{ workflow, trigger, reason string }

type tally struct {
	count  int       // of calls that nobody has been told of
	detail string    // about the last one
	due    time.Time // when to tell
}

func (r *refusals) add(k kind, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.kinds[k]
	if t == nil {
		t = &tally{due: time.Now()}
		r.kinds[k] = t
		signal(r.wake)
	}
	t.count++
	t.detail = detail
}

// take returns what is due, and forgets the kinds that have been quiet for long enough.
func (r *refusals) take(now time.Time, all bool, quiet time.Duration) map[kind]tally {
	r.mu.Lock()
	defer r.mu.Unlock()
	due := map[kind]tally{}
	for k, t := range r.kinds {
		switch {
		case !all && now.Before(t.due):
		case t.count == 0:
			delete(r.kinds, k)
		default:
			due[k] = *t
			t.count, t.due = 0, now.Add(quiet)
		}
	}
	return due
}

// giveBack is for an event that could not be stored.
func (r *refusals) giveBack(k kind, t tally, due time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := r.kinds[k]
	if kept == nil {
		kept = &tally{detail: t.detail}
		r.kinds[k] = kept
	}
	kept.count += t.count
	kept.due = due
}

// tell writes the events and lines until ctx ends, and then those that are left.
func (r *Receiver) tell(ctx context.Context) {
	trouble := ""
	for {
		select {
		case <-ctx.Done():
			last, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.times.last)
			defer cancel()
			for k, t := range r.refused.take(time.Now(), true, 0) {
				if err := r.note(last, k, t); err != nil {
					r.Say("%s, and this could not be stored: %v", lineOf(k, t), err)
				}
			}
			return
		case <-r.refused.wake:
		case <-time.After(r.times.again):
		}
		for k, t := range r.refused.take(time.Now(), false, r.times.quiet) {
			err := r.note(ctx, k, t)
			switch {
			case err != nil:
				r.refused.giveBack(k, t, time.Now().Add(r.times.again))
				if ctx.Err() == nil && err.Error() != trouble { // once, and not every second
					trouble = err.Error()
					r.Say("could not store which calls of webhooks were refused: %v", err)
				}
			case k.trigger != "" && trouble != "":
				trouble = ""
				r.Say("could not store which calls of webhooks were refused: this is over")
			}
		}
	}
}

// note stores the event and says the same to the operator.
func (r *Receiver) note(ctx context.Context, k kind, t tally) error {
	if k.trigger != "" {
		ctx, cancel := context.WithTimeout(ctx, r.times.answer)
		defer cancel()
		if err := run.HookRejected(ctx, r.Pool, k.workflow, k.trigger, k.reason, t.count); err != nil {
			return err
		}
	}
	r.Say("%s", lineOf(k, t))
	return nil
}

func lineOf(k kind, t tally) string {
	where, calls, detail := "webhooks", "calls", ""
	if k.trigger != "" {
		where = "webhook " + k.trigger + " of workflow " + k.workflow
	}
	if t.count == 1 {
		calls = "call"
	}
	if t.detail != "" {
		detail = ": " + t.detail
	}
	return fmt.Sprintf("%s: refused %d %s: %s%s", where, t.count, calls, k.reason, detail)
}
