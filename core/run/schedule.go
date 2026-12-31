package run

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/cron"
	"github.com/PixlHead/patchbay/core/internal/db"
	texts "github.com/PixlHead/patchbay/core/internal/text"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Schedules, as docs/design/m5-triggers.md describes. Each slot has a run, or is in the log as
// skipped, and next_fire_at says where to go on. So a clock that dies leaves nothing behind.

const codeBadInput = "bad_input"

const (
	// mostSkipped is how many slots one transaction skips, and one event lists.
	mostSkipped = 1000
	// missedAfter is how late a slot counts as missed. The clock is always a little late.
	missedAfter = time.Minute
)

// DueSchedule is a schedule with a slot that has come.
type DueSchedule struct {
	Workflow, Trigger string

	next, now time.Time // its oldest slot that is not handled, and the time of the database
}

// ListSchedules returns the schedules that are due, at most this many, the longest overdue
// first. It locks nothing, so others can see the same ones: Fire says who was first.
func ListSchedules(ctx context.Context, conn Database, most int32) (list []DueSchedule, err error) {
	err = transact(ctx, conn, func(q *db.Queries) error {
		rows, err := q.DueSchedules(ctx, most)
		list = make([]DueSchedule, len(rows))
		for i, r := range rows {
			list[i] = DueSchedule{r.WorkflowID, r.TriggerID, r.NextFireAt.Time, r.DbNow.Time}
		}
		return err
	})
	return list, err
}

// Fire handles the oldest slots of a schedule in one transaction: it skips those that are not
// caught up, and starts the run of the first one that is. usual is for a trigger that does not
// say how many that are. It returns false if there was nothing to do, because another clock was
// faster or a save has changed the trigger. After true there may be more slots.
func (e *Engine) Fire(ctx context.Context, conn Database, due DueSchedule, usual definition.CatchUp) (bool, error) {
	for {
		fired, err := e.fire(ctx, conn, due, usual)
		if !errors.Is(err, ErrOtherVersion) {
			return fired && err == nil, err
		}
	}
}

func (e *Engine) fire(ctx context.Context, conn Database, due DueSchedule, usual definition.CatchUp) (fired bool, err error) {
	// The check of the input and the list of slots can take a while, so nobody has to wait for them.
	var current db.GetWorkflowRow
	err = transact(ctx, conn, func(q *db.Queries) (err error) {
		current, err = findWorkflow(ctx, q, due.Workflow)
		return err
	})
	if _, off := errors.AsType[*Refused](err); off {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	v := readVersion(due.Workflow, current.Version.Int32, current.Definition)
	triggers, err := v.triggers(current.Definition)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(triggers, func(t definition.Trigger) bool { return t.ID == due.Trigger && t.Type == definition.Schedule })
	if i < 0 { // a save has removed it since
		return false, nil
	}
	t := triggers[i]
	catchUp := usual
	if t.CatchUp != nil {
		catchUp = *t.CatchUp
	}
	p, err := planSlots(t, due.next, due.now, catchUp)
	if err != nil {
		return false, err
	}
	b := beginning{workflow: due.Workflow, version: current, definition: v.workflow, who: by("trigger", t.ID), lane: "timed", trigger: t.ID, slot: p.run}
	if !p.run.IsZero() {
		b.key = "sched:" + due.Workflow + ":" + t.ID + ":" + p.run.UTC().Format(time.RFC3339)
		if b.input, b.broken, err = v.scheduledInput(t); err != nil {
			return false, err
		}
	}

	err = transactOn(ctx, conn, terms{alone: true}, func(q *db.Queries, on terms) error {
		fired = false
		if err := lockVersion(ctx, q, due.Workflow, current.CurrentVersionID); err != nil {
			if _, off := errors.AsType[*Refused](err); off {
				return nil
			}
			return err
		}
		next, err := q.LockSchedule(ctx, db.LockScheduleParams{WorkflowID: due.Workflow, TriggerID: t.ID})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !next.Time.Equal(due.next) {
			return nil
		}
		if err != nil {
			return err
		}
		fired = true
		if err := slotsSkipped(ctx, q, due, "catch_up", p.skip); err != nil {
			return err
		}
		var last pgtype.Timestamptz
		if !p.run.IsZero() {
			_, created, err := e.create(ctx, q, on, b)
			if err != nil {
				return err
			}
			if created {
				last = instant(p.run)
			} else if err := slotsSkipped(ctx, q, due, "has_run", []time.Time{p.run}); err != nil {
				return err
			}
		}
		return q.AdvanceSchedule(ctx, db.AdvanceScheduleParams{WorkflowID: due.Workflow, TriggerID: t.ID, NextFireAt: instant(p.next), LastFireAt: last})
	})
	return fired, err
}

// triggers returns those of a version, which stored is, also if this build cannot read its steps.
func (v *version) triggers(stored []byte) ([]definition.Trigger, error) {
	if v.err == nil {
		return v.workflow.Triggers, nil
	}
	triggers, err := definition.TriggersOf(stored)
	if err != nil {
		return nil, &Refused{[]string{v.unreadable()}}
	}
	return triggers, nil
}

// scheduledInput gives what a schedule starts a run with. If that cannot work, there is a run all
// the same, so that people see it: it has failed from the start, and broken says why.
func (v *version) scheduledInput(t definition.Trigger) (input []byte, broken *failure, err error) {
	if missing := v.missing(); len(missing) > 0 {
		broken = &failure{Code: codeCannotStart, Message: strings.Join(missing, "\n")}
	} else if input, err = v.workflow.TriggerInput(t); err != nil {
		// A save checks this, so the version is older than the check or from another build.
		broken = &failure{Code: codeBadInput, Message: err.Error()}
	}
	if broken == nil {
		return input, nil, nil
	}
	broken.Message = texts.Storable(texts.Cut(broken.Message, longestMessage))
	if t.Input == nil {
		return []byte(`{}`), broken, nil
	}
	input, err = json.Marshal(t.Input)
	return input, broken, err
}

func slotsSkipped(ctx context.Context, q *db.Queries, due DueSchedule, reason string, slots []time.Time) error {
	if len(slots) == 0 {
		return nil
	}
	list := make([]string, len(slots))
	for i, s := range slots {
		list[i] = s.UTC().Format(time.RFC3339)
	}
	return appendEvent(ctx, q, "trigger.slots_skipped", pgtype.UUID{}, subject{}, theEngine,
		data{"workflow_id": due.Workflow, "trigger_id": due.Trigger, "count": len(list), "slots": list, "reason": reason})
}

func instant(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// plan is what one transaction does with the oldest slots of a schedule.
type plan struct {
	skip []time.Time
	run  time.Time // zero if it only skips
	next time.Time // the slot to go on with
}

// planSlots decides about the slots from next to now. Of these the newest are run, as many as
// catchUp says, and the others are skipped. next counts as a slot whatever the cron line says:
// the rules of a time zone may have changed since it was stored.
func planSlots(t definition.Trigger, next, now time.Time, catchUp definition.CatchUp) (p plan, err error) {
	first, err := firstToRun(t, next, now, catchUp)
	if err != nil {
		return p, err
	}
	at := next // the last slot that this transaction has dealt with
	if first.IsZero() || first.After(next) {
		until := now
		if !first.IsZero() {
			until = first.Add(-1)
		}
		more, err := cron.First(t.Cron, t.Timezone, next, until, mostSkipped-1)
		if err != nil {
			return p, err
		}
		p.skip = append([]time.Time{next}, more...)
		at = p.skip[len(p.skip)-1]
		if p.next, err = cron.Next(t.Cron, t.Timezone, at); err != nil || first.IsZero() || p.next.Before(first) {
			return p, err
		}
	}
	p.run = first
	p.next, err = cron.Next(t.Cron, t.Timezone, first)
	return p, err
}

// firstToRun returns the oldest slot that is run, or zero if none is.
func firstToRun(t definition.Trigger, next, now time.Time, catchUp definition.CatchUp) (time.Time, error) {
	// Slots are at least a minute apart, so often there cannot be too many.
	if catchUp.Unlimited || catchUp.Max > int(now.Sub(next)/time.Minute) {
		return next, nil
	}
	newest, err := cron.Last(t.Cron, t.Timezone, next, now, max(catchUp.Max, 1))
	if err != nil {
		return time.Time{}, err
	}
	if len(newest) < max(catchUp.Max, 1) { // next is the only other one
		newest = append([]time.Time{next}, newest...)
	}
	if catchUp.Max == 0 && now.Sub(newest[0]) >= missedAfter {
		return time.Time{}, nil
	}
	return newest[0], nil
}
