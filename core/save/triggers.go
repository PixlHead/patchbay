package save

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/cron"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// row is what trigger_state holds of a trigger.
type row struct {
	id, kind     string
	enabled      bool
	next         time.Time // schedules
	method, path string    // webhooks
}

func (r row) same(other row) bool {
	return r.id == other.id && r.kind == other.kind && r.enabled == other.enabled &&
		r.next.Equal(other.next) && r.method == other.method && r.path == other.path
}

// data is how an event shows the row.
func (r row) data() map[string]any {
	if r.kind == definition.Schedule {
		return map[string]any{"enabled": r.enabled, "next_slot": r.next.UTC().Format(time.RFC3339)}
	}
	return map[string]any{"enabled": r.enabled, "method": r.method, "path": r.path}
}

// saveTriggers makes the rows of the workflow match its new definition. A row that would
// not change is left alone. before is the definition that was current until now, or nil.
func (s *saving) saveTriggers(ctx context.Context, before []byte) error {
	now, err := s.q.DatabaseNow(ctx)
	if err != nil {
		return err
	}
	listed, err := s.q.ListTriggers(ctx, s.workflow.ID)
	if err != nil {
		return err
	}
	old := map[string]row{}
	for _, l := range listed {
		old[l.TriggerID] = row{l.TriggerID, l.Type, l.Enabled, l.NextFireAt.Time, l.WebhookMethod.String, l.WebhookPath.String}
	}
	oldSettings := map[string]definition.Trigger{}
	if before != nil {
		triggers, err := definition.TriggersOf(before)
		if err != nil {
			return fmt.Errorf("the triggers of the version before: %w", err)
		}
		for _, t := range triggers {
			oldSettings[t.ID] = t
		}
	}

	wanted := map[string]row{}
	var changed, added []row
	for _, t := range s.workflow.Triggers {
		r := row{id: t.ID, kind: t.Type, enabled: *t.Enabled, method: t.Method, path: t.Path}
		was, exists := old[t.ID]
		if t.Type == definition.Schedule {
			r.method, r.path = "", ""
			set := oldSettings[t.ID]
			if exists && was.kind == r.kind && was.enabled == r.enabled && set.Cron == t.Cron && set.Timezone == t.Timezone {
				// Kept even when it is past: the slot was missed and is still to be caught up (D16).
				r.next = was.next
			} else if r.next, err = cron.Next(t.Cron, t.Timezone, now.Time); err != nil {
				return fmt.Errorf("trigger %s: %w", t.ID, err)
			}
		}
		wanted[t.ID] = r
		switch {
		case !exists || was.kind != r.kind:
			added = append(added, r)
		case !was.same(r):
			changed = append(changed, r)
		}
	}

	// Rows that go come first, so that two triggers can swap their routes.
	var remove []string
	for _, l := range listed { // sorted by id
		was := old[l.TriggerID]
		r, stays := wanted[was.id]
		gone := !stays || r.kind != was.kind
		if gone {
			s.note("trigger.removed", map[string]any{"trigger_id": was.id, "type": was.kind, "before": was.data()})
		}
		if gone || was.kind == definition.Webhook && !was.same(r) {
			remove = append(remove, was.id)
		}
	}
	if len(remove) > 0 {
		if err := s.q.DeleteTriggers(ctx, db.DeleteTriggersParams{WorkflowID: s.workflow.ID, Column2: remove}); err != nil {
			return err
		}
	}
	byID := func(a, b row) int { return cmp.Compare(a.id, b.id) }
	slices.SortFunc(changed, byID)
	slices.SortFunc(added, byID)
	for _, r := range changed {
		s.note("trigger.changed", map[string]any{"trigger_id": r.id, "type": r.kind, "before": old[r.id].data(), "after": r.data()})
	}
	for _, r := range added {
		s.note("trigger.added", map[string]any{"trigger_id": r.id, "type": r.kind, "after": r.data()})
	}

	// Two saves that want the same routes ask for them in one order. Schedules have no
	// route, so they come first.
	write := append(changed, added...)
	slices.SortFunc(write, func(a, b row) int {
		return cmp.Or(cmp.Compare(a.method, b.method), cmp.Compare(a.path, b.path), byID(a, b))
	})
	for _, r := range write {
		if err := s.writeTrigger(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

func (s *saving) writeTrigger(ctx context.Context, r row) error {
	id := s.workflow.ID
	if r.kind == definition.Schedule {
		return s.q.UpsertSchedule(ctx, db.UpsertScheduleParams{
			WorkflowID: id, TriggerID: r.id, Enabled: r.enabled, NextFireAt: pgtype.Timestamptz{Time: r.next, Valid: true},
		})
	}
	method, path := pgtype.Text{String: r.method, Valid: true}, pgtype.Text{String: r.path, Valid: true}
	_, err := s.q.InsertWebhook(ctx, db.InsertWebhookParams{
		WorkflowID: id, TriggerID: r.id, Enabled: r.enabled, WebhookMethod: method, WebhookPath: path,
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	owner, err := s.q.FindWebhook(ctx, db.FindWebhookParams{WebhookMethod: method, WebhookPath: path})
	if errors.Is(err, pgx.ErrNoRows) {
		return errRouteFreed
	}
	if err != nil {
		return err
	}
	return definition.Problems{{
		Path: "trigger " + r.id, Field: "path", Rule: definition.RuleRoute,
		Message: fmt.Sprintf("%s %s is used by trigger %s of workflow %s", r.method, r.path, owner.TriggerID, owner.WorkflowID),
	}}
}
