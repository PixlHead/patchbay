package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Why the context of a node ended, besides errStopped.
var (
	errTimeout  = errors.New("the time limit was reached")
	errCanceled = errors.New("the run is being cancelled")
	errTaken    = errors.New("the step was taken from this worker")
	errSilent   = errors.New("the database could not be reached for too long")
)

// result is what came out of one attempt.
type result struct {
	output []byte     // set if the node returned one
	err    *sdk.Error // set if it returned an error. Without secrets
	ended  error      // why the context had ended by then, or nil
	log    *stepLog   // nil if the node was not started
}

// carryOut runs the node of a step and reports the result. The heartbeat goes on until the
// result is stored, so that nobody takes the step in the meantime.
func (w *Worker) carryOut(alive context.Context, s *run.Claimed, claimed time.Time) {
	ctx, stop := context.WithCancelCause(alive)
	defer stop(nil)
	beating, rest := context.WithCancel(alive)
	heart := make(chan struct{})
	go func() {
		defer close(heart)
		w.heartbeat(beating, s.Attempt, claimed, stop)
	}()
	defer func() { rest(); <-heart }()

	limited, cancel := context.WithDeadlineCause(ctx, claimed.Add(s.Timeout), errTimeout)
	defer cancel()
	r := w.try(limited, alive, s)
	report := w.reportOf(s, r)
	if r.log != nil {
		if report == nil { // what the node said is still worth one try
			answer, cancel := context.WithTimeout(alive, w.times.once)
			_ = r.log.flush(answer)
			cancel()
		} else if err := w.insist(alive, r.log.flush); err != nil {
			w.Say("step %s: could not store the end of its log: %v", s.Key(), err)
		}
	}
	if report == nil {
		w.Say("step %s, attempt %d: dropped: %v", s.Key(), s.Number, r.ended)
		return
	}
	switch err := w.insist(alive, report); {
	case err == nil:
	case errors.Is(err, run.ErrNotYours):
		w.Say("step %s, attempt %d: the result came too late and was dropped", s.Key(), s.Number)
	default:
		// Without a heartbeat it counts as lost, and D13 says what happens then.
		w.Say("step %s, attempt %d: could not store the result: %v", s.Key(), s.Number, err)
	}
}

// reportOf decides what to report, or gives nil if there is nothing to.
func (w *Worker) reportOf(s *run.Claimed, r result) func(context.Context) error {
	fail := func(err *sdk.Error) func(context.Context) error {
		return func(ctx context.Context) error { return w.engine.Fail(ctx, w.Pool, s.Attempt, err) }
	}
	switch {
	case r.err == nil && r.output != nil: // it counts, whatever happened meanwhile
		return func(ctx context.Context) error { return w.engine.Complete(ctx, w.Pool, s.Attempt, r.output) }
	case r.ended == nil:
		return fail(r.err)
	case r.ended == errTimeout:
		return fail(&sdk.Error{Code: "timeout", Message: fmt.Sprintf("the step did not finish within %v", s.Timeout), Retryable: true})
	case r.ended == errCanceled:
		return func(ctx context.Context) error { return w.engine.Canceled(ctx, w.Pool, s.Attempt) }
	}
	// The step belongs to someone else, or will soon count as lost.
	return nil
}

// try makes one attempt. ctx ends at the time limit, or when the node must stop. The log
// is stored for as long as alive lasts.
func (w *Worker) try(ctx, alive context.Context, s *run.Claimed) result {
	failed := func(err error) result {
		failure, ok := errors.AsType[*sdk.Error](err)
		if !ok {
			failure = &sdk.Error{Code: "bad_params", Message: err.Error()}
		}
		return result{err: failure, ended: context.Cause(ctx)}
	}
	node, known := w.Nodes.Node(s.Node)
	if !known {
		return failed(sdk.Fail("unknown_node", "this build of the engine has no node %q", s.Node))
	}
	params, names, err := s.Call()
	if err != nil {
		return failed(err)
	}
	// An error that is not of the type *sdk.Error is a fault of the database, which may pass.
	slots, filter, err := w.store.Read(ctx, node, names)
	for err != nil {
		if _, ok := errors.AsType[*sdk.Error](err); ok || !sleep(ctx, w.times.again) {
			return failed(err)
		}
		slots, filter, err = w.store.Read(ctx, node, names)
	}

	log := newStepLog(filter, func(ctx context.Context, streams, lines []string) error {
		ctx, cancel := context.WithTimeout(ctx, w.times.answer)
		defer cancel()
		return db.New(w.Pool).InsertStepLogs(ctx, db.InsertStepLogsParams{Column1: s.Step, Column2: s.Number, Column3: streams, Column4: lines})
	})
	over, finish := context.WithCancel(alive)
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		log.keep(over, alive, w.times.logs)
	}()
	defer func() { finish(); <-saved }()

	done := make(chan result, 1)
	go func() {
		// Unless Run returns: a node can end its goroutine.
		r := result{err: &sdk.Error{Code: "node_error", Message: "the node ended without a result"}}
		defer func() {
			r.ended = context.Cause(ctx)
			done <- r
		}()
		output, err := node.Func.Run(ctx, sdk.Request{Params: params, Credentials: slots, Key: s.Key(), Log: log.writers()})
		r.output, r.err = output, nil
		if err != nil {
			r.output, r.err = nil, err.(*sdk.Error) // Run promises the type
		}
	}()
	var r result
	select {
	case r = <-done:
	case <-ctx.Done():
		grace := w.times.grace
		if errors.Is(context.Cause(ctx), errStopped) {
			grace = 0 // the process is about to end
		}
		select {
		case r = <-done:
		case <-time.After(grace):
			r.ended = context.Cause(ctx)
			log.note(fmt.Sprintf("the node did not stop within %v and was abandoned. It may still be running", grace))
			w.Say("step %s, attempt %d: the node %s did not stop within %v and was abandoned", s.Key(), s.Number, s.Node, grace)
		}
	}
	log.close()
	r.log = log
	// Nothing below this line has a secret in it that the filter can find.
	if r.err != nil {
		r.err = filter.Error(r.err)
	} else if r.output != nil {
		if r.output, err = filter.Output(r.output); err != nil {
			r.output, r.err = nil, &sdk.Error{Code: "bad_output", Message: err.Error()}
		}
	}
	return r
}

// heartbeat says that the step is still being worked on, until ctx ends. It calls stop with
// the reason when the node must not go on.
func (w *Worker) heartbeat(ctx context.Context, a run.Attempt, claimed time.Time, stop context.CancelCauseFunc) {
	silence := time.AfterFunc(time.Until(claimed.Add(w.times.silence)), func() { stop(errSilent) })
	defer silence.Stop()
	for sleep(ctx, w.times.heartbeat) {
		sent := time.Now()
		answer, cancel := context.WithTimeout(ctx, w.times.heartbeat)
		canceling, err := db.New(w.Pool).Heartbeat(answer, db.HeartbeatParams{ID: a.Step, WorkerID: pgtype.Text{String: a.Worker, Valid: true}, Attempt: a.Number})
		cancel()
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			stop(errTaken)
			return
		case err == nil:
			silence.Reset(time.Until(sent.Add(w.times.silence)))
			if canceling {
				stop(errCanceled)
			}
		}
	}
}
