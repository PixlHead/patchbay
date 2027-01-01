package run

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// The limit on runs at once, as docs/design/m5-triggers.md describes. A run that is over makes
// room for the next one, which starts in a transaction of its own: whoever holds a run never asks
// for the lock of a workflow, or two reapers could each wait for the other.

const (
	codeConcurrencyLimit = "concurrency_limit"
	codeCannotStart      = "cannot_start"
)

// statusAtLimit is what becomes of a new run when the limit is reached, by on_limit.
var statusAtLimit = map[string]string{"queue": "queued", "skip": "skipped", "fail": "failed"}

// longestFilling is how long the process that ended a run goes on with starting others.
const longestFilling = 10 * time.Second

// fillPlaces starts runs that wait for their turn, if one of these transactions has ended a run.
// What it does not get done, or cannot do, is left to the clock, which also says what is wrong.
// Whatever happens here, the transactions before it are stored.
func (e *Engine) fillPlaces(ctx context.Context, conn Database, moved ...*move) {
	var workflows []string
	for _, m := range moved {
		if m.over && !slices.Contains(workflows, m.row.WorkflowID) {
			workflows = append(workflows, m.row.WorkflowID)
		}
	}
	if workflows == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, longestFilling)
	defer cancel()
	for _, workflow := range workflows {
		for more := true; more; {
			more, _ = e.StartNext(ctx, conn, workflow)
		}
	}
}

// ListRoom returns workflows that have both a run that waits and a place for it, at most this
// many. It locks nothing.
func ListRoom(ctx context.Context, conn Database, most int32) (workflows []string, err error) {
	err = transact(ctx, conn, func(q *db.Queries) error {
		workflows, err = q.QueuesWithRoom(ctx, most)
		return err
	})
	return workflows, err
}

// StartNext starts the run of a workflow that is next in line, if the limit of its current
// version leaves a place. It returns whether it did, so that there may be more to do.
func (e *Engine) StartNext(ctx context.Context, conn Database, workflow string) (started bool, err error) {
	err = transactOn(ctx, conn, terms{alone: true}, func(q *db.Queries, on terms) error {
		started = false
		if err := q.LockWorkflow(ctx, workflow); err != nil {
			return err
		}
		id, err := e.next(ctx, q, workflow)
		if err != nil || !id.Valid {
			return err
		}
		policy, err := currentPolicy(ctx, q) // it may have changed while the run waited
		if err != nil {
			return err
		}
		if _, err := q.StartQueuedRun(ctx, db.StartQueuedRunParams{ID: id, PolicyVersionID: policy}); err != nil {
			return err
		}
		started = true
		m, err := e.open(ctx, q, id, on)
		if err != nil {
			return err
		}
		if err := m.event(ctx, "run.started", subject{}, theEngine, nil); err != nil {
			return err
		}
		// Start has checked this, but maybe in another build.
		if missing := m.version.missing(); len(missing) > 0 {
			return m.finishRun(ctx, "failed", nil, &failure{Code: codeCannotStart, Message: strings.Join(missing, "\n")})
		}
		return m.openRun(ctx)
	})
	return started && err == nil, err
}

// next returns the run that is next in line, or none if the workflow has no place for it.
func (e *Engine) next(ctx context.Context, q *db.Queries, workflow string) (none pgtype.UUID, err error) {
	current, err := q.GetWorkflow(ctx, workflow)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!current.Enabled || !current.CurrentVersionID.Valid) {
		return none, nil
	}
	if err != nil {
		return none, err
	}
	n, err := q.CountRunningRuns(ctx, workflow)
	if err != nil || n.Queued == 0 {
		return none, err
	}
	v := readVersion(workflow, current.Version.Int32, current.Definition)
	if v.err != nil { // so the limit is not known
		return none, errors.New(v.unreadable())
	}
	if c := v.workflow.Concurrency; c != nil && n.Running >= int64(c.Limit) {
		return none, nil
	}
	id, err := q.NextQueuedRun(ctx, workflow)
	if errors.Is(err, pgx.ErrNoRows) { // someone is cancelling it
		return none, nil
	}
	return id, err
}
