package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Claimed is a step that a worker has to carry out.
type Claimed struct {
	Attempt
	Node    string        // such as ssh.exec
	Timeout time.Duration // counts from the claim
	input   []byte
}

// Key is the idempotency key, the same for every attempt.
func (c *Claimed) Key() string { return c.Run.String() + "/" + c.Path }

// Call returns what the node is called with: its parameters, and the names of its
// credentials by slot.
func (c *Claimed) Call() (params []byte, credentials map[string]string, err error) {
	var stored struct {
		With        json.RawMessage   `json:"with"`
		Credentials map[string]string `json:"credentials"`
	}
	if err := json.Unmarshal(c.input, &stored); err != nil {
		return nil, nil, fmt.Errorf("the input of the step cannot be read: %w", err)
	}
	return stored.With, stored.Credentials, nil
}

// Claim takes the next step of these lanes for a worker. It returns nil when there is
// nothing to do.
func Claim(ctx context.Context, conn Database, worker string, lanes []string) (*Claimed, error) {
	var c *Claimed
	err := transact(ctx, conn, func(q *db.Queries) error {
		c = nil
		s, err := q.ClaimStep(ctx, db.ClaimStepParams{WorkerID: text(worker), Column2: lanes})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		c = &Claimed{
			Attempt: Attempt{Run: s.RunID, Step: s.ID, Path: s.Path, Worker: worker, Number: s.Attempt, Restarts: s.Restarts},
			Node:    s.Node.String, Timeout: time.Duration(s.Timeout.Microseconds) * time.Microsecond, input: s.Input,
		}
		return appendEvent(ctx, q, "step.claimed", s.RunID, subject{s.ScopeID, s.ID}, by("worker", worker), data{"path": s.Path, "attempt": s.Attempt})
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Worker is one worker process, as the table workers has it.
type Worker struct {
	ID       string
	Hostname string
	PID      int
	Version  string // of the engine
	Lanes    []string
}

// WorkerStarted stores that a worker begins.
func WorkerStarted(ctx context.Context, conn Database, w Worker) error {
	return transact(ctx, conn, func(q *db.Queries) error {
		if err := q.RegisterWorker(ctx, db.RegisterWorkerParams{
			ID: w.ID, Hostname: w.Hostname, Pid: pgtype.Int4{Int32: int32(w.PID), Valid: true}, EngineVersion: w.Version, Lanes: w.Lanes,
		}); err != nil {
			return err
		}
		return workerEvent(ctx, q, "worker.started", w)
	})
}

// WorkerStopped stores that a worker has ended and left nothing behind.
func WorkerStopped(ctx context.Context, conn Database, w Worker) error {
	return transact(ctx, conn, func(q *db.Queries) error {
		if err := q.WorkerStopped(ctx, w.ID); err != nil {
			return err
		}
		return workerEvent(ctx, q, "worker.stopped", w)
	})
}

func workerEvent(ctx context.Context, q *db.Queries, kind string, w Worker) error {
	return appendEvent(ctx, q, kind, pgtype.UUID{}, subject{}, by("worker", w.ID),
		data{"hostname": w.Hostname, "pid": w.PID, "lanes": w.Lanes, "version": w.Version})
}

// backoff is how long a step waits before its next attempt, as its definition says.
func (m *move) backoff(a Attempt) time.Duration {
	w := m.version.workflow
	steps, id := w.Steps, a.Path
	if rest, ok := strings.CutPrefix(a.Path, onFailurePath+"/"); ok {
		steps, id = w.OnFailure, rest
	}
	i := slices.IndexFunc(steps, func(s definition.Step) bool { return s.ID == id })
	if i < 0 {
		return 0 // this build cannot read the definition
	}
	r := retryOf(w, steps[i])
	if r == nil {
		return 0
	}
	return delay(r, int(a.Number-a.Restarts)-1, rand.Float64())
}

// retryOf is the retry policy of a step, or nil if it has none.
func retryOf(w *definition.Workflow, s definition.Step) *definition.Retry {
	if s.Retry != nil {
		return s.Retry
	}
	return w.Defaults.Retry
}

// delay is the wait after a step has failed earlier times before this one. chance is a
// random number from 0 to 1, for the jitter.
func delay(r *definition.Retry, earlier int, chance float64) time.Duration {
	d := float64(r.InitialDelay)
	if r.Backoff == "exponential" {
		d *= math.Pow(r.Factor, float64(earlier))
	}
	d = min(d, float64(r.MaxDelay))
	if *r.Jitter {
		d *= 0.5 + chance/2
	}
	return time.Duration(d)
}
