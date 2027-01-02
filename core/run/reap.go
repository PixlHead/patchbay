package run

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5/pgtype"
)

// DefaultRestarts is how often a step goes back to the queue because its worker was lost, unless
// the engine is told otherwise (D13).
const DefaultRestarts = 3

// Taken is a step that the engine took from its worker.
type Taken struct {
	Attempt       // Restarts and, after a time limit, Worker are not set
	Requeued bool // or else the step has failed

	scope pgtype.UUID
	code  string
}

// Reap takes the steps whose workers have been silent for this long, and moves their runs
// along. A step goes back to the queue if its node can run twice and it was lost fewer than
// this many times before. Otherwise it fails (D13). There is a ping for each one.
//
// Call it only when the workers had time for a heartbeat since the database was last away.
func (e *Engine) Reap(ctx context.Context, conn Database, silence time.Duration, restarts int32) ([]Taken, error) {
	return e.take(ctx, conn, func(q *db.Queries) ([]Taken, error) { return lostSteps(ctx, q, silence, restarts) })
}

func lostSteps(ctx context.Context, q *db.Queries, silence time.Duration, restarts int32) ([]Taken, error) {
	rows, err := q.ReapLostSteps(ctx, db.ReapLostStepsParams{Column1: interval(silence), Column2: restarts})
	steps := make([]Taken, len(rows))
	for i, s := range rows {
		steps[i] = Taken{
			Attempt:  Attempt{Run: s.RunID, Step: s.ID, Path: s.Path, Worker: s.LostWorker.String, Number: s.Attempt},
			Requeued: s.Status == "queued", scope: s.ScopeID, code: codeWorkerLost,
		}
	}
	return steps, err
}

// Expire fails the steps that are this far past their time limit, and moves their runs
// along. A worker reports a time limit itself, so this is for those that did not.
func (e *Engine) Expire(ctx context.Context, conn Database, grace time.Duration) ([]Taken, error) {
	return e.take(ctx, conn, func(q *db.Queries) ([]Taken, error) {
		rows, err := q.ExpireOverdueSteps(ctx, interval(grace))
		steps := make([]Taken, len(rows))
		for i, s := range rows {
			steps[i] = Taken{Attempt: Attempt{Run: s.RunID, Step: s.ID, Path: s.Path, Number: s.Attempt}, scope: s.ScopeID, code: "timeout"}
		}
		return steps, err
	})
}

const codeWorkerLost = "worker_lost"

// take runs one transaction: a statement takes steps from their workers, and the rest
// follows from that.
func (e *Engine) take(ctx context.Context, conn Database, statement func(*db.Queries) ([]Taken, error)) (steps []Taken, err error) {
	var moved []*move
	err = transactOn(ctx, conn, terms{}, func(q *db.Queries, on terms) error {
		if steps, err = statement(q); err != nil { // the second time it may find others
			return err
		}
		moved, err = e.follow(ctx, q, steps, on)
		return err
	})
	if err != nil {
		return nil, err
	}
	e.fillPlaces(ctx, conn, moved...)
	return steps, nil
}

// follow moves the runs along whose steps were taken from their workers. It needs all the
// rows that the statement returned, in the same transaction: what follows from one step
// depends on the others. It returns errAlone or errFew if it has to begin again.
func (e *Engine) follow(ctx context.Context, q *db.Queries, steps []Taken, on terms) (moved []*move, err error) {
	runs := map[pgtype.UUID][]Taken{}
	for _, s := range steps {
		runs[s.Run] = append(runs[s.Run], s)
	}
	together := &budget{few: on.few} // it is one transaction for all of them
	// In a fixed order, so that two reapers do not wait for each other.
	for _, run := range slices.SortedFunc(maps.Keys(runs), byID) {
		m, err := e.followRun(ctx, q, run, runs[run], on, together)
		if err != nil {
			return nil, err
		}
		moved = append(moved, m)
	}
	return moved, nil
}

func (e *Engine) followRun(ctx context.Context, q *db.Queries, run pgtype.UUID, steps []Taken, on terms, together *budget) (*move, error) {
	m, err := e.open(ctx, q, run, on)
	if err != nil {
		return nil, err
	}
	if m.row.CancelRequested && !on.alone {
		// If two transactions want this lock at once, Postgres ends one of them, and transact
		// runs it again.
		if m, err = e.open(ctx, q, run, terms{alone: true}); err != nil {
			return nil, err
		}
	}
	m.budget = together
	slices.SortFunc(steps, func(a, b Taken) int { return cmp.Compare(a.Path, b.Path) })
	scopes := map[pgtype.UUID]string{} // with their paths
	for _, s := range steps {
		scopes[s.scope] = s.Path[:max(strings.LastIndexByte(s.Path, '/'), 0)]
		if err := m.taken(ctx, s); err != nil {
			return nil, err
		}
	}
	if m.row.CancelRequested {
		_, err := m.stop(ctx)
		return m, err
	}
	// The inner ones first, as every other transaction takes their locks.
	return m, m.work(ctx, slices.SortedFunc(maps.Keys(scopes), func(a, b pgtype.UUID) int {
		return cmp.Or(cmp.Compare(len(scopes[b]), len(scopes[a])), cmp.Compare(scopes[a], scopes[b]))
	})...)
}

// taken writes the events of one step that was taken from its worker, and the ping if the
// worker was lost.
func (m *move) taken(ctx context.Context, s Taken) error {
	about := subject{s.scope, s.Step}
	if s.code == codeWorkerLost {
		if err := m.event(ctx, "worker.lost", about, theEngine, data{"path": s.Path, "attempt": s.Number, "worker": s.Worker}); err != nil {
			return err
		}
		if err := m.ping(ctx, Ping{
			Kind: "worker_lost", Step: s.Path, Attempt: s.Number, Requeued: s.Requeued,
			Code: s.code, Message: fmt.Sprintf("worker %s stopped responding", s.Worker),
		}, pgtype.UUID{}); err != nil {
			return err
		}
	}
	kind, d := "step.failed", data{"path": s.Path, "attempt": s.Number, "code": s.code}
	if s.Requeued {
		kind, d["delay_ms"] = "step.requeued", 0
	}
	return m.event(ctx, kind, about, theEngine, d)
}

func byID(a, b pgtype.UUID) int { return bytes.Compare(a.Bytes[:], b.Bytes[:]) }
