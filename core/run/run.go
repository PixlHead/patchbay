// Package run starts runs and moves them along, as docs/design/m3-running.md describes. A
// run moves only inside database transactions. Each one stores what happened, everything
// that follows from it and the events of both, or nothing.
package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/policy"
	"github.com/PixlHead/patchbay/sdk/manifest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// Database is a connection or a pool, signed in as wf_engine.
type Database interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// Engine moves runs along. Any number of goroutines and processes can do so at once.
type Engine struct {
	nodes *catalog.Catalog

	mu       sync.Mutex
	versions map[int64]*version       // a version never changes, so each is read once
	policies map[int64]*policy.Policy // the same
}

// New makes an Engine for the nodes of this build.
func New(nodes *catalog.Catalog) *Engine {
	return &Engine{nodes: nodes, versions: map[int64]*version{}, policies: map[int64]*policy.Policy{}}
}

// version is a definition that runs were started with.
type version struct {
	workflow *definition.Workflow
	err      error // why this build cannot read it. The workflow has no more than a priority then
	name     string
}

func readVersion(workflow string, number int32, stored []byte) *version {
	name := fmt.Sprintf("version %d of workflow %s", number, workflow)
	w, err := definition.Read(stored)
	if err != nil {
		return &version{&definition.Workflow{Priority: new(definition.DefaultPriority)}, err, name}
	}
	return &version{w, nil, name}
}

func (v *version) unreadable() string {
	return fmt.Sprintf("%s cannot be read by this build of the engine: %v", v.name, v.err)
}

func (e *Engine) version(ctx context.Context, q *db.Queries, id int64) (*version, error) {
	e.mu.Lock()
	v := e.versions[id]
	e.mu.Unlock()
	if v != nil {
		return v, nil
	}
	row, err := q.GetVersion(ctx, id)
	if err != nil {
		return nil, err
	}
	v = readVersion(row.WorkflowID, row.Version, row.Definition)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.versions[id] = v
	return v, nil
}

// policy returns the policy with this id in the database.
func (e *Engine) policy(ctx context.Context, q *db.Queries, id int64) (*policy.Policy, error) {
	e.mu.Lock()
	p := e.policies[id]
	e.mu.Unlock()
	if p != nil {
		return p, nil
	}
	row, err := q.GetPolicy(ctx, id)
	if err != nil {
		return nil, err
	}
	p = policy.FromStored(row.Document)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.policies[id] = p
	return p, nil
}

// mostRetries is how often a transaction is run again after a deadlock.
const mostRetries = 10

// longestPause is how long a pause can be before the first of those times. It grows with each.
const longestPause = 50 * time.Millisecond

// transact runs f in a transaction, and again if Postgres stopped it to end a deadlock. The
// pause before that is random, so that two of them do not meet again and again.
func transact(ctx context.Context, conn Database, f func(*db.Queries) error) error {
	for retries := 0; ; retries++ {
		err := pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			return f(db.New(tx))
		})
		pg, ok := errors.AsType[*pgconn.PgError](err)
		if !ok || pg.Code != "40P01" || retries == mostRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(rand.N(longestPause * time.Duration(retries+1))):
		}
	}
}

// Refused says why a run was not started or not cancelled. It is not a fault of the engine.
type Refused struct{ Reasons []string }

func (r *Refused) Error() string { return strings.Join(r.Reasons, "\n") }

func refuse(format string, args ...any) error {
	return &Refused{[]string{fmt.Sprintf(format, args...)}}
}

// Started is a run that Start has stored.
type Started struct {
	ID     string
	Status string // running, or what the workflow's limit left it: queued, skipped or failed
	Limit  int    // of the workflow, or 0
}

// ErrOtherVersion means that a workflow was saved after its definition had been read.
var ErrOtherVersion = errors.New("the workflow has another version now")

// Start stores a run of the workflow's current version. Workers do the rest, or whoever ends a
// run of the workflow if this one has to wait. The events name operator, a database role, as the
// one who asked for it. The error is of type *Refused when this workflow cannot be started, and
// definition.Problems when the input is wrong. Then nothing is stored.
func (e *Engine) Start(ctx context.Context, conn Database, workflow string, input []byte, operator string) (Started, error) {
	for {
		// The check of the input can take a while, so nobody has to wait for it.
		var current db.GetWorkflowRow
		if err := transact(ctx, conn, func(q *db.Queries) (err error) {
			current, err = findWorkflow(ctx, q, workflow)
			return err
		}); err != nil {
			return Started{}, err
		}
		v := readVersion(workflow, current.Version.Int32, current.Definition)
		if missing := v.missing(); len(missing) > 0 {
			return Started{}, &Refused{missing}
		}
		stored, err := v.workflow.RunInput(input)
		if err != nil {
			return Started{}, err
		}
		b := beginning{workflow: workflow, version: current, definition: v.workflow, input: stored, who: by("operator", operator), lane: "default"}
		var s Started
		alone := terms{alone: true} // nobody else can see the run yet
		err = transactOn(ctx, conn, alone, func(q *db.Queries, on terms) (err error) {
			if err := lockVersion(ctx, q, workflow, current.CurrentVersionID); err != nil {
				return err
			}
			s, _, err = e.create(ctx, q, on, b)
			return err
		})
		switch {
		case err == nil:
			return s, nil
		case !errors.Is(err, ErrOtherVersion):
			return Started{}, err
		}
	}
}

// beginning is a run that is about to be stored.
type beginning struct {
	workflow   string
	version    db.GetWorkflowRow    // the current one, as it was when the input was checked
	definition *definition.Workflow // of this version
	input      []byte
	who        actor // who asked for it
	lane       string

	// For a trigger.
	trigger string
	key     string    // there is at most one run with it
	slot    time.Time // of a schedule
	broken  *failure  // why the run fails before it begins, or nil
}

// lockVersion locks a workflow, and gives ErrOtherVersion if this is not its current version.
func lockVersion(ctx context.Context, q *db.Queries, workflow string, version pgtype.Int8) error {
	if err := q.LockWorkflow(ctx, workflow); err != nil {
		return err
	}
	current, err := findWorkflow(ctx, q, workflow)
	if err == nil && current.CurrentVersionID != version {
		return ErrOtherVersion
	}
	return err
}

// create stores a run, and starts it if the limit leaves a place. The transaction must have the
// workflow locked, with the version of the run as the current one. It returns false if there is a
// run with the same key already.
func (e *Engine) create(ctx context.Context, q *db.Queries, on terms, b beginning) (s Started, created bool, err error) {
	policy, err := currentPolicy(ctx, q)
	if err != nil {
		return s, false, err
	}
	n, err := q.CountRunningRuns(ctx, b.workflow)
	if err != nil {
		return s, false, err
	}
	s.Status = "running"
	why := b.broken
	// A run that waits has a claim to the next place, so a new one does not overtake it.
	if c := b.definition.Concurrency; c != nil {
		s.Limit = c.Limit
		if why == nil && n.Running+n.Queued >= int64(c.Limit) {
			if s.Status = statusAtLimit[c.OnLimit]; s.Status == "failed" {
				why = &failure{Code: codeConcurrencyLimit, Message: fmt.Sprintf("the limit on runs at once, %d, is reached", c.Limit)}
			}
		}
	}
	var stored []byte
	if why != nil {
		s.Status = "failed"
		if stored, err = json.Marshal(why); err != nil {
			return s, false, err
		}
	}
	id := newID()
	s.ID = id.String()
	if _, err := q.CreateRun(ctx, db.CreateRunParams{
		ID: id, WorkflowID: b.workflow, VersionID: b.version.CurrentVersionID.Int64, PolicyVersionID: policy,
		Status: s.Status, Lane: b.lane, Priority: int16(*b.definition.Priority), Input: b.input, Error: stored,
		TriggerID: text(b.trigger), DedupeKey: text(b.key), ScheduledFor: pgtype.Timestamptz{Time: b.slot, Valid: !b.slot.IsZero()},
	}); errors.Is(err, pgx.ErrNoRows) {
		return s, false, nil
	} else if err != nil {
		return s, false, err
	}
	m, err := e.open(ctx, q, id, on)
	if err != nil {
		return s, false, err
	}
	d := data{"workflow_id": b.workflow, "version": b.version.Version.Int32, "status": s.Status}
	if !b.slot.IsZero() {
		d["scheduled_for"] = b.slot.UTC().Format(time.RFC3339)
	}
	if err := m.event(ctx, "run.created", subject{}, b.who, d); err != nil {
		return s, false, err
	}
	switch s.Status {
	case "queued":
	case "skipped":
		err = m.event(ctx, "run.skipped", subject{}, theEngine, data{"limit": s.Limit})
	case "failed":
		err = m.tellEnd(ctx, s.Status, why)
	default:
		err = m.openRun(ctx)
	}
	return s, true, err
}

// findWorkflow reads a workflow that is about to start a run.
func findWorkflow(ctx context.Context, q *db.Queries, workflow string) (db.GetWorkflowRow, error) {
	current, err := q.GetWorkflow(ctx, workflow)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && !current.CurrentVersionID.Valid:
		return current, refuse("there is no workflow %q", workflow)
	case err == nil && !current.Enabled:
		return current, refuse("workflow %s is switched off", workflow)
	}
	return current, err
}

// missing says why this build cannot run a version of a workflow, or gives nothing.
func (v *version) missing() []string {
	if v.err != nil {
		return []string{v.unreadable()}
	}
	return unsupported(v.workflow)
}

// unsupported lists what a definition uses that the engine cannot do yet.
func unsupported(w *definition.Workflow) []string {
	var found []string
	var check func(steps []definition.Step, scope string)
	check = func(steps []definition.Step, scope string) {
		for _, s := range steps {
			path := pathOf(scope, s.ID) // as in the messages of the checks, so without a number
			switch s.Type {
			case definition.NodeStep, definition.SwitchStep, definition.ForeachStep, definition.LoopStep, definition.ApprovalStep, definition.WaitStep:
			default:
				found = append(found, fmt.Sprintf("%s: type: this version of the engine cannot run a step of the type %q", path, s.Type))
			}
			for _, c := range s.Cases {
				check(c.Steps, pathOf(path, c.ID))
			}
			check(s.Default, pathOf(path, definition.DefaultBranch))
			check(s.Steps, path)
		}
	}
	check(w.Steps, "")
	check(w.OnFailure, onFailurePath)
	return found
}

// currentPolicy returns the policy that a new run follows, and makes the first one, which
// has no rule, if there is none.
func currentPolicy(ctx context.Context, q *db.Queries) (int64, error) {
	p, err := q.CurrentPolicy(ctx)
	if !errors.Is(err, pgx.ErrNoRows) {
		return p.ID, err
	}
	id, err := q.InsertPolicyVersion(ctx, db.InsertPolicyVersionParams{Version: 1, Document: []byte(`{}`)})
	if errors.Is(err, pgx.ErrNoRows) { // another engine was faster, and has committed by now
		p, err := q.CurrentPolicy(ctx)
		return p.ID, err
	}
	if err != nil {
		return 0, err
	}
	return id, appendEvent(ctx, q, "policy.changed", pgtype.UUID{}, subject{}, theEngine, data{"version": 1, "previous_version": nil})
}

// Cancel asks for the end of a run. What has not started is closed at once, and a run that still
// waits for its turn never starts. It returns how many steps are still running: the worker of
// each one stops it at its next heartbeat, and the last of them ends the run.
func (e *Engine) Cancel(ctx context.Context, conn Database, run, operator string) (running int, err error) {
	parsed, err := uuid.Parse(run)
	if err != nil {
		return 0, refuse("%q is not the id of a run", run)
	}
	id := pgtype.UUID{Bytes: parsed, Valid: true}
	var m *move
	err = transact(ctx, conn, func(q *db.Queries) (err error) {
		m, err = e.open(ctx, q, id, terms{alone: true})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return refuse("there is no run %s", run)
		case err != nil:
			return err
		case m.row.Status != "running" && m.row.Status != "queued":
			return refuse("run %s is over already: %s", run, m.row.Status)
		case m.row.CancelRequested:
			return refuse("run %s is being cancelled already", run)
		}
		if _, err := q.RequestCancel(ctx, id); err != nil {
			return err
		}
		if err := m.event(ctx, "run.cancel_requested", subject{}, by("operator", operator), nil); err != nil {
			return err
		}
		running, err = m.stop(ctx)
		return err
	})
	if err == nil {
		e.fillPlaces(ctx, conn, m)
	}
	return running, err
}

func newID() pgtype.UUID { return pgtype.UUID{Bytes: uuid.NewV7(), Valid: true} }

const onFailurePath = "@on_failure"

func pathOf(scope, step string) string { return strings.TrimPrefix(scope+"/"+step, "/") }

// lastResort is the time limit of a node step when nothing else sets one.
const lastResort = 10 * time.Minute

// newStep is a step as it is stored when its scope opens.
func (m *move) newStep(scope pgtype.UUID, scopePath string, s definition.Step) db.InsertStepParams {
	w := m.version.workflow
	p := db.InsertStepParams{
		ID: newID(), ScopeID: scope, RunID: m.run, StepKey: s.ID, Path: pathOf(scopePath, s.ID), Kind: s.Type,
		Node: text(s.Node), Status: "pending", MaxAttempts: 1, Lane: m.row.Lane, Priority: m.row.Priority,
	}
	if s.Type != definition.NodeStep {
		if s.Timeout > 0 { // or else it has no limit: the defaults are for nodes
			p.Timeout = interval(time.Duration(s.Timeout))
		}
		return p
	}
	limits := []time.Duration{time.Duration(s.Timeout), time.Duration(w.Defaults.Timeout)}
	// A node that this build does not have fails its step when the turn comes to it.
	if n, known := m.engine.nodes.Node(s.Node); known {
		module, _, _ := strings.Cut(s.Node, ".")
		p.NodeVersion = text(m.engine.nodes.Modules()[module])
		p.RerunSafe = n.Idempotency == manifest.Safe || n.Idempotency == manifest.Keyed
		limits = append(limits, time.Duration(n.DefaultTimeout))
	}
	if retry := retryOf(w, s); retry != nil && p.RerunSafe { // D14
		p.MaxAttempts = int32(retry.MaxAttempts)
	}
	limits = append(limits, lastResort)
	p.Timeout = interval(limits[slices.IndexFunc(limits, func(d time.Duration) bool { return d > 0 })])
	return p
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: s != ""} }

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

// actor is who an event names.
type actor struct{ kind, id string }

func by(kind, id string) actor { return actor{kind, id} }

var theEngine = actor{kind: "engine"}

// subject is what an event is about, besides the run.
type subject struct{ scope, step pgtype.UUID }

// data is what an event says. It never holds the message of an error, an input or an
// output: the log cannot be changed, so a secret in it could never be taken out.
type data map[string]any

func appendEvent(ctx context.Context, q *db.Queries, kind string, run pgtype.UUID, about subject, who actor, d data) error {
	if d == nil {
		d = data{}
	}
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	err = q.AppendEvent(ctx, db.AppendEventParams{
		Type: kind, RunID: run, ScopeID: about.scope, StepID: about.step, ActorType: who.kind, ActorID: text(who.id), Data: b,
	})
	if err != nil {
		return fmt.Errorf("event %s: %w", kind, err)
	}
	return nil
}
