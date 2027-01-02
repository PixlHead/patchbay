package run

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// This file has the containers and the wait, as docs/design/m4-containers.md describes them: a
// container waits for the scopes it opens, and a wait for a timer. No worker carries them out.

const (
	forChildren = "children"
	forTimer    = "timer"
	forApproval = "approval"
)

const (
	codeTooManyItems = "too_many_items"
	codeExhausted    = "exhausted"
)

// budget is what a transaction has done so far. A foreach or a loop whose steps need no
// worker would otherwise do all of its work in one, and hold its locks for as long.
type budget struct {
	few    bool // it opens fewScopes and not mostScopes
	opened int  // scopes
	spent  int  // units of work, for expressions and for reading what they use
}

// mostScopes is how many scopes a transaction opens. One more is possible for each switch in
// them, because a switch cannot wait with that.
//
// fewScopes is for one that found out too late how much work the scopes are. More than one,
// so that the items of a foreach that are open still become as many as its concurrency.
const mostScopes, fewScopes = 100, 2

// gone says that the transaction opens no more scopes, unless the definition leaves it no choice.
func (b *budget) gone() bool {
	return b.opened >= mostScopes || b.few && b.opened >= fewScopes || b.spent >= definition.WorkLimit
}

// overdrawn says that the scopes that are open already are too much for one transaction.
func (b *budget) overdrawn() bool {
	return !b.few && b.opened > fewScopes && b.spent >= 4*definition.WorkLimit
}

// opensScopes says whether a step of this kind is a container.
func opensScopes(kind string) bool {
	return kind == definition.SwitchStep || kind == definition.ForeachStep || kind == definition.LoopStep
}

// insideOf is how the paths of everything inside a container begin.
func insideOf(step *step) string {
	if step.Kind == definition.SwitchStep {
		return step.Path + "/"
	}
	return step.Path + "["
}

// below is how the paths of everything in a scope begin. In the top scope that is the whole run.
func below(scope string) string {
	if scope == "" {
		return ""
	}
	return scope + "/"
}

// runsInside says whether a worker still has a step whose path begins like this. The scope
// that waits for these steps must be locked: then the last of them to end sees that it is.
func (m *move) runsInside(ctx context.Context, prefix string) (bool, error) {
	running, err := m.q.ListRunningInside(ctx, db.ListRunningInsideParams{RunID: m.run, StartsWith: prefix})
	return len(running) > 0, err
}

// beginSwitch opens the first case that is true, or else the default.
func (m *move) beginSwitch(ctx context.Context, s *scope, step *step, r *definition.Resolver) error {
	branch, steps := definition.DefaultBranch, step.def.Default
	for i, c := range step.def.Cases {
		is, err := m.condition(ctx, s, r, fmt.Sprintf("cases[%d].when", i), c.When)
		if err != nil {
			return err
		}
		if is {
			branch, steps = c.ID, c.Steps
			break
		}
	}
	if steps == nil {
		return m.skip(ctx, s, step, "no_match")
	}
	if _, err := m.q.StartContainer(ctx, db.StartContainerParams{ID: step.ID, ExpectedChildren: pgtype.Int4{Int32: 1, Valid: true}}); err != nil {
		return err
	}
	if err := m.waiting(ctx, s, step, forChildren, data{}); err != nil {
		return err
	}
	return m.openScope(ctx, step.ID, step.Path+"/"+branch, nil, steps)
}

// beginForeach stores the list and opens a scope for each of the first items.
func (m *move) beginForeach(ctx context.Context, s *scope, step *step, r *definition.Resolver) error {
	if err := m.readSteps(ctx, s, step.def.Items); err != nil {
		return err
	}
	items, err := r.List("items", step.def.Items)
	if err != nil {
		return err
	}
	if len(items) > step.def.MaxItems {
		return sdk.Fail(codeTooManyItems, "the list has %d items, and max_items is %d", len(items), step.def.MaxItems)
	}
	input, err := written("items", map[string]any{"items": items})
	if err != nil {
		return err
	}
	if _, err := m.q.StartContainer(ctx, db.StartContainerParams{ID: step.ID, ExpectedChildren: pgtype.Int4{Int32: int32(len(items)), Valid: true}, Column3: input}); err != nil {
		return err
	}
	if err := m.waiting(ctx, s, step, forChildren, data{"items": len(items)}); err != nil {
		return err
	}
	if len(items) > 0 {
		return m.goOnWith(ctx, s, step, len(items))
	}
	if _, err := m.endWaiting(ctx, step.ID, forChildren, []byte(`[]`), nil); err != nil {
		return err
	}
	step.Status, step.WaitingFor = "success", pgtype.Text{}
	delete(s.read, step.StepKey) // it reads differently now
	return nil
}

// beginLoop opens the first iteration.
func (m *move) beginLoop(ctx context.Context, s *scope, step *step) error {
	if _, err := m.q.StartContainer(ctx, db.StartContainerParams{ID: step.ID}); err != nil {
		return err
	}
	if err := m.waiting(ctx, s, step, forChildren, data{}); err != nil {
		return err
	}
	return m.goOnWith(ctx, s, step, step.def.MaxIterations)
}

// goOnWith is goOn for a container that has just started.
func (m *move) goOnWith(ctx context.Context, s *scope, step *step, total int) error {
	what, err := m.goOn(ctx, &container{id: step.ID, scope: s.id, path: step.Path, def: step.def, total: total})
	step.WaitingFor = text(what)
	return err
}

// container is a foreach or a loop that is moved along.
type container struct {
	id, scope   pgtype.UUID // scope is the one it is in
	path        string
	def         definition.Step
	total, done int // scopes: all that it can open, and those that have ended
}

// define looks up the definition of a container. It returns false if this build cannot read it.
func (m *move) define(c *container) (known bool) {
	c.def, known = m.version.workflow.StepAt(c.path)
	if c.def.Type == definition.LoopStep {
		c.total = c.def.MaxIterations
	}
	return known
}

// unreadable is the error of a container without a definition.
func (m *move) unreadable() *stepError {
	return &stepError{Code: "unknown_node", Message: fmt.Sprintf("this build of the engine cannot read the definition of the step: %v", m.version.err)}
}

// goOn opens the next scopes of a container that has some left to open. If the transaction
// has done enough and none is open, the rest waits for the clock. It returns what the
// container waits for now.
func (m *move) goOn(ctx context.Context, c *container) (string, error) {
	opened, atOnce := c.done, 1 // a loop has one open at a time
	if c.def.Type == definition.ForeachStep {
		n, err := m.q.CountScopesOpened(ctx, c.id)
		if err != nil {
			return "", err
		}
		opened, atOnce = int(n), c.def.Concurrency
	}
	for ; opened < c.total && opened-c.done < atOnce && !m.budget.gone(); opened++ {
		vars, err := m.varsOf(ctx, c, opened)
		if err != nil {
			return "", err
		}
		if err := m.openScope(ctx, c.id, fmt.Sprintf("%s[%d]", c.path, opened), vars, c.def.Steps); err != nil {
			return "", err
		}
	}
	if opened > c.done {
		return forChildren, nil // more can follow when one of them ends
	}
	return forTimer, m.pause(ctx, c, 0)
}

// varsOf is what the expressions in one scope of a container can read besides the rest.
func (m *move) varsOf(ctx context.Context, c *container, number int) ([]byte, error) {
	if c.def.Type == definition.LoopStep {
		return json.Marshal(map[string]any{"loop": map[string]any{"iteration": number}})
	}
	item, err := m.q.ReadItem(ctx, db.ReadItemParams{ID: c.id, Column2: int32(number)})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{c.def.As: json.RawMessage(item), "index": number})
}

// pause lets a container wait for this long. Nothing may be open inside it. The clock goes on
// from there: see Wake.
func (m *move) pause(ctx context.Context, c *container, length time.Duration) error {
	until := m.row.DbNow.Time.Add(length)
	if _, err := m.q.StartTimer(ctx, db.StartTimerParams{ID: c.id, RunAt: pgtype.Timestamptz{Time: until, Valid: true}}); err != nil {
		return err
	}
	return m.waitingEvent(ctx, c, forTimer, data{"until": moment(until)})
}

func (m *move) waitingEvent(ctx context.Context, c *container, what string, d data) error {
	d["path"], d["for"] = c.path, what
	return m.event(ctx, "step.waiting", subject{c.scope, c.id}, theEngine, d)
}

// beginWait sets the timer of a wait. The clock goes on from there: see Wake.
func (m *move) beginWait(ctx context.Context, s *scope, step *step, r *definition.Resolver) error {
	until := m.row.DbNow.Time.Add(time.Duration(step.def.For))
	if step.def.For == 0 {
		if err := m.readSteps(ctx, s, step.def.Until); err != nil {
			return err
		}
		var err error
		if until, err = r.Timestamp("until", step.def.Until); err != nil {
			return err
		}
	}
	if _, err := m.q.StartTimer(ctx, db.StartTimerParams{ID: step.ID, RunAt: pgtype.Timestamptz{Time: until, Valid: true}}); err != nil {
		return err
	}
	return m.waiting(ctx, s, step, forTimer, data{"until": moment(until)})
}

// moment is a time in an event: a text, because a time.Time in the year 10000 cannot be
// written as JSON.
func moment(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func (m *move) waiting(ctx context.Context, s *scope, step *step, what string, d data) error {
	step.Status, step.WaitingFor = "waiting", text(what)
	return m.waitingEvent(ctx, &container{id: step.ID, scope: s.id, path: step.Path}, what, d)
}

// stepError is the error of a container. Step is the path of the step inside it that
// failed, or nil if the container itself is the cause.
type stepError struct {
	Code      string  `json:"code"`
	Message   string  `json:"message"`
	Retryable bool    `json:"retryable"`
	Step      *string `json:"step,omitempty"`
}

// mostOutput is how many bytes the outputs of all the items of a foreach may have together:
// as many as the output of a node.
const mostOutput = 4 << 20

// goUp tells the container of a scope that the scope has ended. This locks the container,
// which then opens its next scopes, waits, or ends too.
func (m *move) goUp(ctx context.Context, s *scope, output []byte, why *failure) error {
	row, err := m.q.ChildFinished(ctx, db.ChildFinishedParams{ID: s.opener, Column2: why != nil})
	if err != nil {
		return fmt.Errorf("the container of scope %s: %w", s.path, err)
	}
	var failed *stepError
	if why != nil {
		failed = &stepError{Code: why.Code, Message: why.Message, Retryable: why.retryable, Step: why.Step}
	}
	// A switch has one scope, so it ends as that does. The path of any other has a number.
	inside := s.path[:strings.LastIndexAny(s.path, "/[")+1]
	path, numbered := strings.CutSuffix(inside, "[")
	if numbered {
		c := &container{id: s.opener, scope: row.ScopeID, path: path, done: int(row.DoneChildren), total: int(row.ExpectedChildren.Int32)}
		var over bool
		if over, output, failed, err = m.repeat(ctx, s, c, output, failed); err != nil || !over {
			return err
		}
	}
	if _, err := m.endWaiting(ctx, s.opener, forChildren, output, failed); err != nil {
		return err
	}
	if numbered && failed != nil { // other items of a foreach can still be open
		opened, err := m.q.CountScopesOpened(ctx, s.opener)
		if err != nil {
			return err
		}
		if int(opened) > int(row.DoneChildren) {
			if err := m.closeInside(ctx, inside); err != nil {
				return err
			}
		}
	}
	m.todo = append(m.todo, row.ScopeID)
	return nil
}

// repeat decides how a foreach or a loop goes on after one of its scopes, which ended with
// this output or this error. If it is over, it returns those of the container.
func (m *move) repeat(ctx context.Context, s *scope, c *container, output []byte, failed *stepError) (over bool, _ []byte, _ *stepError, _ error) {
	if !m.define(c) {
		return true, nil, cmp.Or(failed, m.unreadable()), nil
	}
	if c.def.Type == definition.ForeachStep {
		switch {
		case failed != nil && c.def.OnItemError != "continue":
			return true, nil, failed, nil
		case c.done < c.total:
			_, err := m.goOn(ctx, c)
			return false, nil, nil, err
		}
		output, failed, err := m.collect(ctx, c)
		return true, output, failed, err
	}
	if failed != nil {
		return true, nil, failed, nil
	}
	if c.def.Until != "" {
		done, err := m.isDone(ctx, s, c.def.Until)
		if err != nil {
			wrong, _, err := asStored(err)
			if err != nil {
				return false, nil, nil, err
			}
			return true, nil, &stepError{Code: wrong.Code, Message: wrong.Message}, nil
		}
		if done {
			return true, output, nil, nil
		}
	}
	switch {
	case c.done >= c.total && c.def.Until == "":
		return true, output, nil, nil
	case c.done >= c.total:
		return true, output, &stepError{Code: codeExhausted, Message: fmt.Sprintf("until was still false after max_iterations, which is %d", c.total)}, nil
	case c.def.Delay > 0:
		return false, nil, nil, m.pause(ctx, c, time.Duration(c.def.Delay))
	}
	_, err := m.goOn(ctx, c)
	return false, nil, nil, err
}

// isDone evaluates the until of a loop, in the scope of the iteration that has just ended.
func (m *move) isDone(ctx context.Context, s *scope, until string) (bool, error) {
	r, err := m.resolver(ctx, s)
	if err != nil {
		return false, err
	}
	return m.condition(ctx, s, r, "until", until)
}

// collect puts the outputs of a foreach together, in the order of the items.
func (m *move) collect(ctx context.Context, c *container) ([]byte, *stepError, error) {
	all, err := m.q.ForeachOutput(ctx, db.ForeachOutputParams{ParentStepID: c.id, Column2: mostOutput})
	if err != nil {
		return nil, nil, err
	}
	if all.Bytes > mostOutput {
		return nil, &stepError{Code: "bad_output", Message: fmt.Sprintf("the outputs of the items have %d bytes together, and the limit is %d", all.Bytes, mostOutput)}, nil
	}
	// The list is one level deeper than what is in it.
	if err := readable(all.Output); err != nil {
		return nil, &stepError{Code: "bad_output", Message: err.Error()}, nil
	}
	return all.Output, nil, nil
}

// endWaiting ends a container, a wait, or an approval step that was approved. It returns false if the step was not waiting for
// this any more.
func (m *move) endWaiting(ctx context.Context, id pgtype.UUID, what string, output []byte, failed *stepError) (bool, error) {
	p := db.FinishWaitingStepParams{ID: id, WaitingFor: text(what), Status: "success", Output: output}
	kind, d := "step.succeeded", data{"attempt": 0}
	if failed != nil {
		p.Status, kind, d["code"] = "failed", "step.failed", failed.Code
		var err error
		if p.Error, err = json.Marshal(failed); err != nil {
			return false, err
		}
	}
	row, err := m.q.FinishWaitingStep(ctx, p)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	d["path"] = row.Path
	return true, m.event(ctx, kind, subject{row.ScopeID, id}, theEngine, d)
}

// lastOutput is the output of the last step in the list of a scope, whatever needs says.
func (m *move) lastOutput(ctx context.Context, s *scope) ([]byte, error) {
	last := s.steps[len(s.steps)-1]
	rows, err := m.q.ReadResults(ctx, db.ReadResultsParams{Column1: []pgtype.UUID{s.id}, Column2: []string{last.StepKey}})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0].Output, nil
}

// cancelWaiting ends a step that waits while its scope has failed, and closes what is inside. If it
// waits for approval, its request is left to the caller.
func (m *move) cancelWaiting(ctx context.Context, s *scope, step *step) error {
	waited := step.WaitingFor.String
	if waited == forChildren && !m.alone {
		return errAlone // before it is locked: someone else may be moving it along right now
	}
	if _, err := m.q.FinishWaitingStep(ctx, db.FinishWaitingStepParams{ID: step.ID, WaitingFor: step.WaitingFor, Status: "canceled"}); err != nil {
		return fmt.Errorf("step %s, which waits for %s: %w", step.Path, step.WaitingFor.String, err)
	}
	step.Status, step.WaitingFor = "canceled", pgtype.Text{}
	if err := m.stepEvent(ctx, s, step, "step.canceled", data{"reason": "scope_failed"}); err != nil {
		return err
	}
	if waited != forChildren { // then nothing is open inside
		return nil
	}
	return m.closeInside(ctx, insideOf(step))
}

// closeInside closes what is open inside a container that has ended early, at any depth. The
// paths of all that begin with prefix. Steps that are running finish, and passOn takes it
// from there.
//
// It takes locks from the outside in, and goUp from the inside out. So the transaction must
// have the run alone, or a step could stay open in a closed scope.
func (m *move) closeInside(ctx context.Context, prefix string) error {
	if !m.alone {
		return errAlone
	}
	steps, err := m.q.StopStepsInside(ctx, db.StopStepsInsideParams{RunID: m.run, StartsWith: prefix})
	if err != nil {
		return err
	}
	// The database returns them in no fixed order.
	slices.SortFunc(steps, func(a, b db.StopStepsInsideRow) int { return cmp.Compare(a.Path, b.Path) })
	for _, s := range steps {
		if err := m.stopped(ctx, s, "scope_closed"); err != nil {
			return err
		}
	}
	if err := m.closeRequests(ctx); err != nil {
		return err
	}
	scopes, err := m.q.CloseScopesInside(ctx, db.CloseScopesInsideParams{RunID: m.run, StartsWith: prefix})
	if err != nil {
		return err
	}
	slices.SortFunc(scopes, func(a, b db.CloseScopesInsideRow) int { return cmp.Compare(a.Path, b.Path) })
	for _, s := range scopes {
		if err := m.event(ctx, "scope.canceled", subject{scope: s.ID}, theEngine, data{"path": s.Path}); err != nil {
			return err
		}
	}
	return nil
}

// stopped writes the event of a step that was stopped before a worker had it, or while it
// waited. One that was waiting for another attempt has failed.
func (m *move) stopped(ctx context.Context, s db.StopStepsInsideRow, reason string) error {
	kind, d := "step."+s.Status, data{"path": s.Path, "reason": reason}
	if s.Status == "failed" {
		var last stepError
		if err := json.Unmarshal(s.Error, &last); err != nil {
			return err
		}
		d = data{"path": s.Path, "attempt": s.Attempt, "code": last.Code}
	}
	return m.event(ctx, kind, subject{s.ScopeID, s.ID}, theEngine, d)
}

// passOn is for a scope that has ended. A step in it was still running when its container was
// closed, and has ended now. Whatever waited for that is further out.
func (m *move) passOn(ctx context.Context, id pgtype.UUID) error {
	// The step may have gone back to the queue.
	steps, err := m.q.StopQueuedSteps(ctx, id)
	if err != nil {
		return err
	}
	slices.SortFunc(steps, func(a, b db.StopQueuedStepsRow) int { return strings.Compare(a.Path, b.Path) })
	for _, s := range steps {
		if err := m.stopped(ctx, db.StopStepsInsideRow{ID: s.ID, ScopeID: id, Path: s.Path, Status: s.Status, Attempt: s.Attempt, Error: s.Error}, "scope_closed"); err != nil {
			return err
		}
	}
	around, err := m.q.EnclosingScopes(ctx, id)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(around, func(s db.EnclosingScopesRow) bool { return s.Status == "running" }); i >= 0 {
		m.todo = append(m.todo, around[i].ID)
	}
	return nil
}
