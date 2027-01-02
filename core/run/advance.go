package run

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5/pgtype"
)

// move is one transaction that moves a run along.
type move struct {
	engine  *Engine
	q       *db.Queries
	run     pgtype.UUID
	alone   bool // no other transaction can move the run along before this one ends
	row     db.ReadRunRow
	version *version
	todo    []pgtype.UUID // the scopes that work has to move along
	over    bool          // this transaction ends the run
	budget  *budget
}

// open locks and reads the run. It must come first in the transaction. Others can move the
// run along at the same time, unless this one wants it alone.
func (e *Engine) open(ctx context.Context, q *db.Queries, run pgtype.UUID, on terms) (*move, error) {
	var row db.ReadRunRow
	var err error
	if on.alone {
		var locked db.LockRunRow
		locked, err = q.LockRun(ctx, run)
		row = db.ReadRunRow(locked)
	} else {
		row, err = q.ReadRun(ctx, run)
	}
	if err != nil {
		return nil, err
	}
	v, err := e.version(ctx, q, row.VersionID)
	return &move{engine: e, q: q, run: run, alone: on.alone, row: row, version: v, budget: &budget{few: on.few}}, err
}

// openRun opens the top scope of a new run and starts its first steps.
func (m *move) openRun(ctx context.Context) error {
	if err := m.openScope(ctx, pgtype.UUID{}, "", nil, m.version.workflow.Steps); err != nil {
		return err
	}
	return m.work(ctx)
}

func (m *move) event(ctx context.Context, kind string, about subject, who actor, d data) error {
	return appendEvent(ctx, m.q, kind, m.run, about, who, d)
}

// stop closes everything in a cancelled run that is not running, and ends the run if
// nothing is. The transaction must have the run alone.
func (m *move) stop(ctx context.Context) (running int, err error) {
	steps, err := m.q.CancelOpenSteps(ctx, m.run)
	if err != nil {
		return 0, err
	}
	// The database returns them in no fixed order.
	slices.SortFunc(steps, func(a, b db.CancelOpenStepsRow) int { return cmp.Compare(a.Path, b.Path) })
	for _, s := range steps {
		if err := m.event(ctx, "step.canceled", subject{s.ScopeID, s.ID}, theEngine, data{"path": s.Path}); err != nil {
			return 0, err
		}
	}
	if err := m.closeRequests(ctx); err != nil {
		return 0, err
	}
	scopes, err := m.q.CancelOpenScopes(ctx, m.run)
	if err != nil {
		return 0, err
	}
	slices.SortFunc(scopes, func(a, b db.CancelOpenScopesRow) int { return cmp.Compare(a.Path, b.Path) })
	for _, s := range scopes {
		if err := m.event(ctx, "scope.canceled", subject{scope: s.ID}, theEngine, data{"path": s.Path}); err != nil {
			return 0, err
		}
	}
	left, err := m.q.CountRunningSteps(ctx, m.run)
	if err != nil || left > 0 {
		return int(left), err
	}
	return 0, m.finishRun(ctx, "canceled", nil, nil)
}

// openScope stores a scope with all its steps, and leaves it to work to start those that wait
// for nothing. opener is the container it is in, and not valid for the run's own scopes. vars
// are what the container lets the expressions inside read, or nil.
func (m *move) openScope(ctx context.Context, opener pgtype.UUID, path string, vars []byte, steps []definition.Step) error {
	id := newID()
	if err := m.q.CreateScope(ctx, db.CreateScopeParams{ID: id, RunID: m.run, ParentStepID: opener, Path: path, Vars: vars}); err != nil {
		return err
	}
	m.budget.opened++
	ids := make([]string, len(steps))
	for i, s := range steps {
		ids[i] = s.ID
		if err := m.q.InsertStep(ctx, m.newStep(id, path, s)); err != nil {
			return err
		}
	}
	if err := m.event(ctx, "scope.opened", subject{scope: id}, theEngine, data{"path": path, "steps": ids}); err != nil {
		return err
	}
	m.todo = append(m.todo, id)
	return nil
}

// work moves these scopes along, and then every scope that has to follow because of that. It
// is a list, and advance never calls itself: each scope is read when its turn comes, and not
// before something else in this transaction has changed it. It returns errFew if this takes too
// long.
func (m *move) work(ctx context.Context, scopes ...pgtype.UUID) error {
	m.todo = append(m.todo, scopes...)
	for len(m.todo) > 0 {
		next := m.todo[0]
		m.todo = m.todo[1:]
		if err := m.advance(ctx, next); err != nil {
			return err
		}
		if m.budget.overdrawn() {
			return errFew
		}
	}
	return nil
}

// step is one step of the scope that is moved along.
type step struct {
	db.ListStepsInScopeRow
	def   definition.Step
	known bool // whether the definition, as this build reads it, has the step
	busy  bool // it is a container that has failed, and steps inside it still run
}

// broke says that the step has failed and takes its scope with it.
func (s *step) broke() bool {
	return s.Status == "failed" && s.def.OnError != "continue" && !s.ranOut()
}

// ranOut says that the step is a loop that has used up its iterations, and may do so. An error
// that names a step is that of another loop inside this one.
func (s *step) ranOut() bool {
	if s.Kind != definition.LoopStep || s.def.OnExhausted != "continue" {
		return false
	}
	var why stepError
	return json.Unmarshal(s.Error, &why) == nil && why.Code == codeExhausted && why.Step == nil
}

func (s *step) ended() bool {
	return s.Status == "success" || s.Status == "skipped" || s.Status == "failed" && !s.broke() && !s.busy
}

// scope is the scope that is moved along.
type scope struct {
	id     pgtype.UUID
	opener pgtype.UUID // the container it is in. Not valid for the run's own scopes
	path   string
	steps  []*step // in the order of the definition

	// What its expressions read, which m.resolver and m.readSteps fill in when one is evaluated.
	resolver *definition.Resolver
	around   []pgtype.UUID   // the scopes whose steps can be read, the nearest first
	read     map[string]bool // the names of the steps that the resolver has as they are now
}

func (s *scope) broken() *step {
	if i := slices.IndexFunc(s.steps, (*step).broke); i >= 0 {
		return s.steps[i]
	}
	return nil
}

// ready says whether a step has nothing left to wait for.
func (s *scope) ready(i int) bool {
	needs := s.steps[i].def.Needs
	if needs == nil && i > 0 {
		return s.steps[i-1].ended()
	}
	return !slices.ContainsFunc(s.steps, func(other *step) bool {
		return slices.Contains(needs, other.StepKey) && !other.ended()
	})
}

// advance decides from what is stored what a scope does next, and does it. Calling it once
// too often does no harm. Only the database can make it fail: anything that is wrong with
// the run itself becomes a failed step, or one bad run could hold up all others.
func (m *move) advance(ctx context.Context, id pgtype.UUID) error {
	locked, err := m.q.LockScope(ctx, id)
	if err != nil {
		return err
	}
	if locked.Status != "running" {
		return m.passOn(ctx, id)
	}
	s, err := m.loadScope(ctx, locked)
	if err != nil {
		return err
	}
	for changed := true; changed && s.broken() == nil; { // a skipped step can make another one ready
		changed = false
		for i, step := range s.steps {
			if step.Status != "pending" || !s.ready(i) {
				continue
			}
			if err := m.start(ctx, s, step); err != nil {
				return err
			}
			changed = true
			if step.broke() {
				break
			}
		}
	}
	if s.broken() != nil {
		return m.failScope(ctx, s)
	}
	if slices.ContainsFunc(s.steps, func(s *step) bool { return !s.ended() }) {
		return nil
	}
	return m.completeScope(ctx, s)
}

func (m *move) loadScope(ctx context.Context, locked db.LockScopeRow) (*scope, error) {
	s := &scope{id: locked.ID, opener: locked.ParentStepID, path: locked.Path}
	rows, err := m.q.ListStepsInScope(ctx, locked.ID)
	if err != nil {
		return nil, err
	}
	defined := m.version.workflow.StepsOf(locked.Path)
	for _, r := range rows {
		next := &step{ListStepsInScopeRow: r}
		if i := slices.IndexFunc(defined, func(d definition.Step) bool { return d.ID == r.StepKey }); i >= 0 {
			next.def, next.known = defined[i], true
		}
		if next.Status == "failed" && !next.broke() && opensScopes(next.Kind) {
			if next.busy, err = m.runsInside(ctx, insideOf(next)); err != nil {
				return nil, err
			}
		}
		s.steps = append(s.steps, next)
	}
	return s, nil
}

// resolver returns what evaluates the expressions of one step of a scope, or the output of
// the run. It knows no step until readSteps has read it.
func (m *move) resolver(ctx context.Context, s *scope) (*definition.Resolver, error) {
	if s.resolver != nil {
		return s.resolver.ForStep(), nil
	}
	facts := definition.Facts{
		Now: m.row.DbNow.Time, Input: m.row.Input, RunID: m.run.String(), StartedAt: m.row.StartedAt.Time,
		TriggerID: m.row.TriggerID.String, TriggerType: m.triggerType(), ScheduledFor: m.row.ScheduledFor.Time, Spent: &m.budget.spent,
	}
	scopes, err := m.q.EnclosingScopes(ctx, s.id)
	if err != nil {
		return nil, err
	}
	var around []pgtype.UUID
	outermost := ""
	for _, e := range scopes {
		around, facts.Vars, outermost = append(around, e.ID), append(facts.Vars, e.Vars), e.Path
	}
	if outermost == onFailurePath {
		top, failure, err := m.topScope(ctx)
		if err != nil {
			return nil, err
		}
		around, facts.Error = append(around, top.ID), top.Error
		if failure.Step != nil {
			facts.FailedStep = *failure.Step
		}
	}
	r, err := definition.NewResolver(facts)
	if err != nil {
		return nil, err
	}
	s.resolver, s.around, s.read = r, around, map[string]bool{}
	return r.ForStep(), nil
}

// triggerType returns nothing for a run that a person started.
func (m *move) triggerType() string {
	for _, t := range m.version.workflow.Triggers {
		if m.row.TriggerID.Valid && t.ID == m.row.TriggerID.String {
			return t.Type
		}
	}
	return ""
}

// readSteps reads the steps that the expressions in a value name, for every resolver of the
// scope. Outputs can be large, so nothing else reads them.
func (m *move) readSteps(ctx context.Context, s *scope, value any) error {
	names := slices.DeleteFunc(definition.StepsRead(value), func(id string) bool { return s.read[id] })
	if len(names) == 0 {
		return nil
	}
	rows, err := m.q.ReadResults(ctx, db.ReadResultsParams{Column1: s.around, Column2: names})
	if err != nil {
		return err
	}
	nearest := map[string]db.ReadResultsRow{}
	for _, r := range rows {
		other, found := nearest[r.StepKey]
		if !found || slices.Index(s.around, r.ScopeID) < slices.Index(s.around, other.ScopeID) {
			nearest[r.StepKey] = r
		}
	}
	for id, r := range nearest {
		if err := s.resolver.SetStep(id, definition.StepFacts{Status: r.Status, Output: r.Output, Error: r.Error}); err != nil {
			return err
		}
		s.read[id] = true
	}
	return nil
}

// start begins a step whose turn has come, or skips it, or fails it when something in its
// definition turns out to be wrong.
func (m *move) start(ctx context.Context, s *scope, step *step) error {
	if err := m.begin(ctx, s, step); err != nil {
		return m.failPending(ctx, s, step, err)
	}
	return nil
}

// begin does what start says. It returns an *sdk.Error only while nothing about the step is
// stored. Any other error comes from the database.
func (m *move) begin(ctx context.Context, s *scope, step *step) error {
	if !step.known {
		return sdk.Fail("unknown_node", "this build of the engine cannot read the definition of the step: %v", m.version.err)
	}
	r, err := m.resolver(ctx, s) // for all the expressions of the step together
	if err != nil {
		return err
	}
	if step.def.If != "" {
		if wanted, err := m.condition(ctx, s, r, "if", step.def.If); err != nil {
			return err
		} else if !wanted {
			return m.skip(ctx, s, step, "condition")
		}
	}
	switch step.def.Type {
	case definition.NodeStep:
		return m.queue(ctx, s, step, r)
	case definition.SwitchStep:
		return m.beginSwitch(ctx, s, step, r)
	case definition.ForeachStep:
		return m.beginForeach(ctx, s, step, r)
	case definition.LoopStep:
		return m.beginLoop(ctx, s, step)
	case definition.ApprovalStep:
		return m.beginApproval(ctx, s, step, r)
	case definition.WaitStep:
		return m.beginWait(ctx, s, step, r)
	}
	// Start refuses these, so another build has started the run.
	return sdk.Fail("unknown_node", "this build of the engine cannot run a step of the type %q", step.def.Type)
}

func (m *move) condition(ctx context.Context, s *scope, r *definition.Resolver, field, text string) (bool, error) {
	if err := m.readSteps(ctx, s, text); err != nil {
		return false, err
	}
	return r.Condition(field, text)
}

// queue hands a node step to the workers, or first asks a person if it needs approval. No other way
// leads a step from a definition into the queue for its first attempt.
func (m *move) queue(ctx context.Context, s *scope, step *step, r *definition.Resolver) error {
	if err := m.readSteps(ctx, s, step.def.With); err != nil {
		return err
	}
	with, err := r.Params(m.engine.nodes, step.def.Node, step.def.With)
	if err != nil {
		return err
	}
	stored := map[string]any{"with": with}
	if len(step.def.Credentials) > 0 {
		stored["credentials"] = step.def.Credentials // the names only
	}
	input, err := written("with", stored)
	if err != nil {
		return err
	}
	why, err := m.gate(ctx, step)
	if err != nil {
		return err
	}
	if why != nil {
		return m.ask(ctx, s, step, input, why)
	}
	if _, err := m.q.QueueStep(ctx, db.QueueStepParams{ID: step.ID, Input: input}); err != nil {
		return err
	}
	step.Status = "queued"
	return m.stepEvent(ctx, s, step, "step.queued", data{})
}

// written is what expressions gave, as JSON. An expression has a limit on how deep its
// result is, but the definition can have more lists around it than JSON allows.
func written(field string, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, sdk.Fail("bad_expression", "%s: cannot be written as JSON: %w", field, err)
	}
	return b, nil
}

func (m *move) skip(ctx context.Context, s *scope, step *step, reason string) error {
	if _, err := m.q.SkipStep(ctx, step.ID); err != nil {
		return err
	}
	step.Status = "skipped"
	delete(s.read, step.StepKey) // it reads differently now
	return m.stepEvent(ctx, s, step, "step.skipped", data{"reason": reason})
}

func (m *move) failPending(ctx context.Context, s *scope, step *step, cause error) error {
	failure, stored, err := asStored(cause)
	if err != nil {
		return err
	}
	if _, err := m.q.FailPendingStep(ctx, db.FailPendingStepParams{ID: step.ID, Error: stored}); err != nil {
		return err
	}
	step.Status, step.Error = "failed", stored
	delete(s.read, step.StepKey) // it reads differently now
	return m.stepEvent(ctx, s, step, "step.failed", data{"attempt": 0, "code": failure.Code})
}

// asStored is an error from resolving something, and the JSON to store it as.
func asStored(cause error) (*sdk.Error, []byte, error) {
	failure, ok := errors.AsType[*sdk.Error](cause)
	if !ok {
		return nil, nil, cause
	}
	return storedError(failure)
}

func (m *move) stepEvent(ctx context.Context, s *scope, step *step, kind string, d data) error {
	d["path"] = step.Path
	return m.event(ctx, kind, subject{s.id, step.ID}, theEngine, d)
}

// failure is the error of a scope and of a run. It has no step when all of them went well
// and the output of the run was wrong.
type failure struct {
	Code      string  `json:"code"`
	Message   string  `json:"message"`
	Step      *string `json:"step"` // its path. Inside containers it is the one at the bottom
	retryable bool    // what that step said
}

// failScope stops what has not started, and closes what is open in its containers. Steps
// that are running finish first, at any depth: nobody could be sure what half of a command
// has done.
func (m *move) failScope(ctx context.Context, s *scope) error {
	for _, step := range s.steps {
		if step.Status == "pending" {
			if err := m.skip(ctx, s, step, "scope_failed"); err != nil {
				return err
			}
		}
	}
	stopped, err := m.q.StopQueuedSteps(ctx, s.id)
	if err != nil {
		return err
	}
	for _, step := range s.steps { // the database returns them in no fixed order
		i := slices.IndexFunc(stopped, func(r db.StopQueuedStepsRow) bool { return r.ID == step.ID })
		if i < 0 {
			continue
		}
		step.Status, step.Error = stopped[i].Status, stopped[i].Error
		row := db.StopStepsInsideRow{ID: step.ID, ScopeID: s.id, Path: step.Path, Status: step.Status, Attempt: stopped[i].Attempt, Error: step.Error}
		if err := m.stopped(ctx, row, "scope_failed"); err != nil {
			return err
		}
	}
	asked := false
	for _, step := range s.steps {
		if step.Status == "waiting" {
			asked = asked || step.WaitingFor.String == forApproval
			if err := m.cancelWaiting(ctx, s, step); err != nil {
				return err
			}
		}
	}
	if asked {
		if err := m.closeRequests(ctx); err != nil {
			return err
		}
	}
	// This also finds one that was queued and has not been stopped: a worker was claiming it.
	if running, err := m.runsInside(ctx, below(s.path)); err != nil || running {
		return err
	}
	first, err := m.cause(ctx, s)
	if err != nil {
		return err
	}
	var last stepError
	if err := json.Unmarshal(first.Error, &last); err != nil {
		return err
	}
	if last.Step == nil {
		last.Step = &first.Path
	}
	return m.finishScope(ctx, s, nil, &failure{Code: last.Code, Message: last.Message, Step: last.Step, retryable: last.Retryable})
}

// cause is the step that made a scope fail: the first whose failure is in the log. Its row
// does not say so, because a step that was stopped while it waited for another attempt has
// failed too, at the same time. But that comes later in the log, as it follows from the first.
func (m *move) cause(ctx context.Context, s *scope) (*step, error) {
	failed, err := m.q.FailuresInScope(ctx, db.FailuresInScopeParams{RunID: m.run, ScopeID: s.id})
	if err != nil {
		return nil, err
	}
	for _, id := range failed {
		if i := slices.IndexFunc(s.steps, func(s *step) bool { return s.ID == id && s.broke() }); i >= 0 {
			return s.steps[i], nil
		}
	}
	return s.broken(), nil // the owner of the database has dropped that month of the log
}

// completeScope ends a scope whose steps have all gone well. The output of the run belongs
// to its top scope: if it is wrong the scope has failed, so that on_failure can read why.
func (m *move) completeScope(ctx context.Context, s *scope) error {
	if s.path == onFailurePath {
		return m.finishScope(ctx, s, nil, nil)
	}
	if s.opener.Valid {
		output, err := m.lastOutput(ctx, s)
		if err != nil {
			return err
		}
		return m.finishScope(ctx, s, output, nil)
	}
	output, err := m.output(ctx, s)
	if err != nil {
		cause, _, err := asStored(err)
		if err != nil {
			return err
		}
		return m.finishScope(ctx, s, nil, &failure{Code: cause.Code, Message: cause.Message})
	}
	if err := m.finishScope(ctx, s, nil, nil); err != nil {
		return err
	}
	return m.finishRun(ctx, "success", output, nil)
}

// output gives the output of the run. An error that is no *sdk.Error comes from the database.
func (m *move) output(ctx context.Context, s *scope) ([]byte, error) {
	if m.version.err != nil {
		return nil, sdk.Fail("bad_expression", "output: this build of the engine cannot read the definition: %v", m.version.err)
	}
	if m.version.workflow.Output == nil {
		return nil, nil
	}
	r, err := m.resolver(ctx, s)
	if err != nil {
		return nil, err
	}
	if err := m.readSteps(ctx, s, m.version.workflow.Output); err != nil {
		return nil, err
	}
	v, err := r.Value("output", m.version.workflow.Output)
	if err != nil {
		return nil, err
	}
	return written("output", v)
}

// finishScope ends a scope, and what follows from that: its container goes on, or the run
// ends if nothing comes after. The run of a top scope that went well is left to the caller.
// output is for a scope inside a container.
func (m *move) finishScope(ctx context.Context, s *scope, output []byte, why *failure) error {
	status, kind := "success", "scope.succeeded"
	var stored []byte
	if why != nil {
		status, kind = "failed", "scope.failed"
		var err error
		if stored, err = json.Marshal(why); err != nil {
			return err
		}
	}
	if _, err := m.q.FinishScope(ctx, db.FinishScopeParams{ID: s.id, Status: status, Output: output, Error: stored}); err != nil {
		return err
	}
	if err := m.event(ctx, kind, subject{scope: s.id}, theEngine, data{"path": s.path}); err != nil {
		return err
	}
	if s.opener.Valid {
		return m.goUp(ctx, s, output, why)
	}
	if s.path == onFailurePath {
		_, first, err := m.topScope(ctx) // whatever happened since, the run failed because of this
		if err != nil {
			return err
		}
		return m.finishRun(ctx, "failed", nil, first)
	}
	if why == nil {
		return nil
	}
	if after := m.version.workflow.OnFailure; len(after) > 0 {
		return m.openScope(ctx, pgtype.UUID{}, onFailurePath, nil, after)
	}
	return m.finishRun(ctx, "failed", nil, why)
}

// topScope reads the scope that failed, for on_failure.
func (m *move) topScope(ctx context.Context) (db.FindScopeRow, *failure, error) {
	top, err := m.q.FindScope(ctx, db.FindScopeParams{RunID: m.run, Path: ""})
	if err != nil {
		return top, nil, err
	}
	why := new(failure)
	return top, why, json.Unmarshal(top.Error, why)
}

func (m *move) finishRun(ctx context.Context, status string, output []byte, why *failure) error {
	var stored []byte
	if why != nil {
		var err error
		if stored, err = json.Marshal(why); err != nil {
			return err
		}
	}
	if _, err := m.q.FinishRun(ctx, db.FinishRunParams{ID: m.run, Status: status, Output: output, Error: stored}); err != nil {
		return err
	}
	m.over = true
	return m.tellEnd(ctx, status, why)
}

// tellEnd writes the event of a run that is over, and the ping if it has failed.
func (m *move) tellEnd(ctx context.Context, status string, why *failure) error {
	kind := map[string]string{"success": "run.succeeded", "failed": "run.failed", "canceled": "run.canceled"}[status]
	d := data{}
	if why != nil {
		d["failed_step"], d["code"] = why.Step, why.Code
		p := Ping{Kind: "run_failed", Code: why.Code, Message: why.Message}
		if why.Step != nil {
			p.Step = *why.Step
		}
		if err := m.ping(ctx, p, pgtype.UUID{}); err != nil {
			return err
		}
	}
	return m.event(ctx, kind, subject{}, theEngine, d)
}
