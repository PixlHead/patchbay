package run

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	texts "github.com/PixlHead/patchbay/core/internal/text"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// Attempt is one attempt at a step, as Claim handed it to a worker.
type Attempt struct {
	Run, Step pgtype.UUID
	Path      string // of the step
	Worker    string
	Number    int32
	Restarts  int32 // how many of the attempts before were lost with their worker
}

// Key is the idempotency key, the same for every attempt at the step.
func (a Attempt) Key() string { return a.Run.String() + "/" + a.Path }

// ErrNotYours means that the step was taken from the worker, which must drop the result.
var ErrNotYours = errors.New("the step no longer belongs to this worker")

// Complete stores the output of a step, a JSON object, and moves the run along. Everything
// a node returned must have passed the filter for secrets before.
//
// An output that cannot be stored, or not read back, fails the step with bad_output. That
// is a result like any other, so the error is nil then. Trying again would not help: the
// node has run, and the output stays what it is.
func (e *Engine) Complete(ctx context.Context, conn Database, a Attempt, output []byte) error {
	output = storableJSON(output)
	refused := readable(output)
	if refused == nil {
		err := e.report(ctx, conn, a, false, func(m *move) (pgtype.UUID, error) {
			s, err := m.q.CompleteStep(ctx, db.CompleteStepParams{ID: a.Step, WorkerID: text(a.Worker), Attempt: a.Number, Output: output})
			if err != nil {
				refused = refusedByPostgres(err)
				return s.ScopeID, err
			}
			return s.ScopeID, m.event(ctx, "step.succeeded", subject{s.ScopeID, a.Step}, by("worker", a.Worker), data{"path": s.Path, "attempt": a.Number})
		})
		if refused == nil {
			return err
		}
	}
	return e.Fail(ctx, conn, a, &sdk.Error{Code: "bad_output", Message: refused.Error()})
}

// refusedByPostgres says why Postgres cannot hold an output, or gives nil if err is about
// anything else, such as the connection. Only Postgres knows all its limits: half of a
// surrogate pair and a number that is too large are data exceptions (class 22), and lists
// nested too deeply exceed a limit of the program (class 54).
func refusedByPostgres(err error) error {
	pg, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || !strings.HasPrefix(pg.Code, "22") && !strings.HasPrefix(pg.Code, "54") {
		return nil
	}
	why := pg.Message
	if pg.Detail != "" {
		why += ": " + pg.Detail
	}
	return fmt.Errorf("the database cannot store the output: %s", why)
}

// mostWritten is how long the numbers of an output may be together with all their digits.
// An output of 4 MiB stays below it if its numbers fit in 64 bits.
const mostWritten = 256 << 20

// readable says why the engine could not read an output back that Postgres may well store.
// Every later step of the run reads it, so the run could never go on.
//
//   - The decoder reads lists and objects nested up to 10,000 deep. Postgres stores more.
//   - Postgres stores 1e131071 in a few bytes and gives it back with all its digits. The
//     longest text it can give is 1 GB, which 8,000 of these reach.
func readable(output []byte) error {
	// What else the decoder could object to does no harm, or is for Postgres to refuse.
	d := jsontext.NewDecoder(bytes.NewReader(output), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	written := 0
	for {
		var err error
		if d.PeekKind() == '0' { // any number
			var n jsontext.Value
			n, err = d.ReadValue()
			written += digits(string(n))
		} else {
			_, err = d.ReadToken()
		}
		switch {
		case err == io.EOF:
			return nil
		case err != nil:
			return fmt.Errorf("the engine cannot read the output: %w", err)
		case written > mostWritten:
			return fmt.Errorf("the numbers of the output have more than %d digits together", mostWritten)
		}
	}
}

// digits is about how long a number is without its exponent.
func digits(n string) int {
	i := strings.IndexAny(n, "eE")
	if i < 0 {
		return len(n)
	}
	e, err := strconv.Atoi(n[i+1:])
	if err != nil || max(e, -e) > 1_000_000 {
		return len(n) // Postgres refuses it
	}
	return i + max(e, -e)
}

// Fail stores the error of a step and moves the run along. The step goes back to the queue
// if the error is retryable and it has attempts left, and can be claimed again after the
// delay that its retry policy gives.
func (e *Engine) Fail(ctx context.Context, conn Database, a Attempt, failure *sdk.Error) error {
	return e.fail(ctx, conn, a, failure, func(m *move) time.Duration { return m.backoff(a) })
}

func (e *Engine) fail(ctx context.Context, conn Database, a Attempt, failure *sdk.Error, backoff func(*move) time.Duration) error {
	return e.report(ctx, conn, a, false, func(m *move) (pgtype.UUID, error) {
		_, stored, err := storedError(failure)
		if err != nil {
			return pgtype.UUID{}, err
		}
		delay := backoff(m)
		s, err := m.q.FailStep(ctx, db.FailStepParams{
			ID: a.Step, WorkerID: text(a.Worker), Attempt: a.Number, Error: stored,
			Column5: failure.Retryable && !m.row.CancelRequested, Column6: interval(delay),
		})
		if err != nil {
			return s.ScopeID, err
		}
		kind, d := "step.failed", data{"path": s.Path, "attempt": a.Number, "code": failure.Code}
		if s.Status == "queued" {
			kind, d["delay_ms"] = "step.requeued", delay.Milliseconds()
		}
		return s.ScopeID, m.event(ctx, kind, subject{s.ScopeID, a.Step}, by("worker", a.Worker), d)
	})
}

// Canceled says that the worker stopped the node because the run is being cancelled.
func (e *Engine) Canceled(ctx context.Context, conn Database, a Attempt) error {
	return e.report(ctx, conn, a, true, func(m *move) (pgtype.UUID, error) {
		if !m.row.CancelRequested {
			return pgtype.UUID{}, errors.New("nobody asked to cancel the run")
		}
		s, err := m.q.CancelStep(ctx, db.CancelStepParams{ID: a.Step, WorkerID: text(a.Worker), Attempt: a.Number})
		if err != nil {
			return s.ScopeID, err
		}
		return s.ScopeID, m.event(ctx, "step.canceled", subject{s.ScopeID, a.Step}, by("worker", a.Worker), data{"path": s.Path, "attempt": a.Number})
	})
}

// terms are how a transaction that moves runs along begins.
type terms struct {
	alone bool // it has the run to itself
	few   bool // it opens only a few scopes
	again bool // Postgres stopped it before, to end a deadlock
}

// A transaction ends with one of these when it has to begin again on other terms.
var (
	// The run is being cancelled, or something inside a container has to be closed.
	errAlone = errors.New("the transaction needs the run to itself")
	// The scopes that it has opened are too much work.
	errFew = errors.New("the transaction has to open fewer scopes")
)

// transactOn runs f in a transaction, and again if it turns out to need other terms.
func transactOn(ctx context.Context, conn Database, on terms, f func(*db.Queries, terms) error) error {
	for {
		first := true
		err := transact(ctx, conn, func(q *db.Queries) error {
			on.again = on.again || !first
			first = false
			return f(q, on)
		})
		switch {
		case errors.Is(err, errAlone) && !on.alone:
			on.alone = true
		case errors.Is(err, errFew) && !on.few:
			on.few = true
		default:
			return err
		}
	}
}

var errNoRun = errors.New("the run was pruned")

// moving runs one transaction that moves a run along. After a deadlock it asks for the run
// alone. Then it waits in line and holds nothing that the others need. If it shared the run
// again, two such transactions could take turns to hold it, and a reaper that wants it alone
// would wait until they give up. If the run is over now, the next one that waits for its turn
// starts.
func (e *Engine) moving(ctx context.Context, conn Database, run pgtype.UUID, alone bool, f func(*move) error) error {
	var m *move
	err := transactOn(ctx, conn, terms{alone: alone}, func(q *db.Queries, on terms) (err error) {
		on.alone = on.alone || on.again
		m, err = e.open(ctx, q, run, on)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoRun
		}
		if err != nil {
			return err
		}
		return f(m)
	})
	if err == nil {
		e.fillPlaces(ctx, conn, m)
	}
	return err
}

// report runs one transaction: the run is locked, store stores what happened to the step,
// and the rest follows from that. store returns the scope of the step.
func (e *Engine) report(ctx context.Context, conn Database, a Attempt, alone bool, store func(*move) (pgtype.UUID, error)) error {
	err := e.moving(ctx, conn, a.Run, alone, func(m *move) error {
		if m.row.CancelRequested && !m.alone {
			return errAlone
		}
		scope, err := store(m)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotYours
		}
		if err != nil {
			return err
		}
		if m.row.CancelRequested {
			_, err := m.stop(ctx)
			return err
		}
		return m.work(ctx, scope)
	})
	if errors.Is(err, errNoRun) {
		return ErrNotYours
	}
	return err
}

// longestMessage is how many bytes of an error's message are kept. on_failure reads it, and
// a page shows it, so it is for a few lines and not for a log.
const longestMessage = 16 << 10

// storedError is an error as steps.error holds it, without what Postgres refuses, and the
// JSON of it.
func storedError(e *sdk.Error) (*sdk.Error, []byte, error) {
	kept := &sdk.Error{Code: e.Code, Message: texts.Storable(texts.Cut(e.Message, longestMessage)), Retryable: e.Retryable}
	b, err := json.Marshal(kept)
	return kept, b, err
}

// storableJSON writes each \u0000 as \ufffd, because Postgres has no text with a NUL in it,
// and does the same with bytes that are not UTF-8. Otherwise the result of a command that
// has run could not be stored.
func storableJSON(b []byte) []byte {
	b = bytes.ToValidUTF8(b, []byte("\uFFFD"))
	if !bytes.Contains(b, []byte(`\u0000`)) {
		return b
	}
	out := bytes.Clone(b)
	for i := 0; i < len(out); i++ {
		if out[i] != '\\' {
			continue
		}
		if bytes.HasPrefix(out[i:], []byte(`\u0000`)) {
			copy(out[i:], `\ufffd`)
		}
		i++ // what follows a backslash is not the start of anything
	}
	return out
}
