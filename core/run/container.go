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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// This file has the steps that no worker carries out, as docs/design/m4-containers.md
// describes them: a container waits for the scopes it opens, and a wait for a timer.

const (
	forChildren = "children"
	forTimer    = "timer"
)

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
	return m.openScope(ctx, step.ID, step.Path+"/"+branch, steps)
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
	// As a text, because a time.Time in the year 10000 cannot be written as JSON.
	return m.waiting(ctx, s, step, forTimer, data{"until": until.UTC().Format(time.RFC3339Nano)})
}

func (m *move) waiting(ctx context.Context, s *scope, step *step, what string, d data) error {
	step.Status, step.WaitingFor = "waiting", text(what)
	d["for"] = what
	return m.stepEvent(ctx, s, step, "step.waiting", d)
}

// stepError is the error of a container. Step is the path of the step inside it that
// failed, or nil if the container itself is the cause.
type stepError struct {
	Code      string  `json:"code"`
	Message   string  `json:"message"`
	Retryable bool    `json:"retryable"`
	Step      *string `json:"step,omitempty"`
}

// goUp tells the container of a scope that the scope has ended. This locks the container.
func (m *move) goUp(ctx context.Context, s *scope, output []byte, why *failure) error {
	row, err := m.q.ChildFinished(ctx, db.ChildFinishedParams{ID: s.opener, Column2: why != nil})
	if err != nil {
		return fmt.Errorf("the container of scope %s: %w", s.path, err)
	}
	// A switch has one scope, so it ends as that does.
	var failed *stepError
	if why != nil {
		failed = &stepError{Code: why.Code, Message: why.Message, Retryable: why.retryable, Step: why.Step}
	}
	if _, err := m.endWaiting(ctx, s.opener, forChildren, output, failed); err != nil {
		return err
	}
	m.todo = append(m.todo, row.ScopeID)
	return nil
}

// endWaiting ends a container or a wait. It returns false if the step was not waiting for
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

// cancelWaiting ends a container or a wait whose scope has failed, and closes what is inside.
func (m *move) cancelWaiting(ctx context.Context, s *scope, step *step) error {
	if _, err := m.q.FinishWaitingStep(ctx, db.FinishWaitingStepParams{ID: step.ID, WaitingFor: step.WaitingFor, Status: "canceled"}); err != nil {
		return fmt.Errorf("step %s, which waits for %s: %w", step.Path, step.WaitingFor.String, err)
	}
	waited := step.WaitingFor.String
	step.Status, step.WaitingFor = "canceled", pgtype.Text{}
	if err := m.stepEvent(ctx, s, step, "step.canceled", data{"reason": "scope_failed"}); err != nil {
		return err
	}
	if waited != forChildren { // then nothing is open inside
		return nil
	}
	return m.closeInside(ctx, step)
}

// closeInside closes what is open inside a container that has ended early, at any depth.
// Steps that are running finish, and passOn takes it from there.
//
// It takes locks from the outside in, and goUp from the inside out. So the transaction must
// have the run alone, or a step could stay open in a closed scope.
func (m *move) closeInside(ctx context.Context, container *step) error {
	if !m.alone {
		return errAlone
	}
	steps, err := m.q.StopStepsInside(ctx, db.StopStepsInsideParams{RunID: m.run, StartsWith: insideOf(container)})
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
	scopes, err := m.q.CloseScopesInside(ctx, db.CloseScopesInsideParams{RunID: m.run, StartsWith: insideOf(container)})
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
