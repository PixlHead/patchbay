package webhook

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/PixlHead/patchbay/core/run"
)

// waiting has the calls that wait for the end of their run. None of them holds a connection to
// the database: one query asks for all the runs.
type waiting struct {
	mu   sync.Mutex
	runs map[string]chan run.Finished
	wake chan struct{} // there may be one again
}

// add returns nil if too many are waiting already.
func (w *waiting) add(id string) <-chan run.Finished {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.runs) >= mostWaiting {
		return nil
	}
	over := make(chan run.Finished, 1)
	w.runs[id] = over
	signal(w.wake)
	return over
}

func (w *waiting) remove(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.runs, id)
}

func (w *waiting) ids() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Collect(maps.Keys(w.runs))
}

func (w *waiting) finish(f run.Finished) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if over := w.runs[f.ID]; over != nil {
		over <- f
		delete(w.runs, f.ID)
	}
}

// await gives the answer about the end of the run, or a as it is if that takes too long.
func (r *Receiver) await(ctx context.Context, a answer) answer {
	over := r.waiting.add(a.wait)
	if over == nil {
		return a
	}
	defer r.waiting.remove(a.wait)
	select {
	case f := <-over:
		if f.Status == "success" {
			return answer{status: http.StatusOK, body: json.RawMessage(f.Output)}
		}
		e := ended{began: began{f.ID, f.Status}}
		if f.Code != "" {
			e.Error = &f.Code
		}
		return answer{status: http.StatusInternalServerError, body: e}
	case <-time.After(r.times.wait):
	case <-r.stopping:
	case <-ctx.Done(): // the caller has hung up
	}
	return a
}

// watch looks for the runs that calls wait for, until ctx ends.
func (r *Receiver) watch(ctx context.Context) {
	trouble := ""
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.waiting.wake:
		}
		for sleep(ctx, r.times.look) {
			ids := r.waiting.ids()
			if len(ids) == 0 {
				break
			}
			asking, cancel := context.WithTimeout(ctx, r.times.answer)
			list, err := run.ListFinished(asking, r.Pool, ids)
			cancel()
			switch {
			case ctx.Err() != nil:
				return
			case err != nil && err.Error() != trouble: // once, and not five times a second
				trouble = err.Error()
				r.Say("could not look for the runs that webhooks wait for: %v", err)
			case err == nil && trouble != "":
				trouble = ""
				r.Say("could not look for the runs that webhooks wait for: this is over")
			}
			for _, f := range list {
				r.waiting.finish(f)
			}
		}
	}
}

func signal(c chan<- struct{}) {
	select {
	case c <- struct{}{}:
	default: // nobody has looked since the last time
	}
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
