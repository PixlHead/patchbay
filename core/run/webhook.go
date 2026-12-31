package run

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// What docs/design/m5-triggers.md has about webhooks and concerns runs. core/webhook receives the
// calls, and decides who may call.

// Hook is a trigger of the type webhook, as the current version of its workflow has it.
type Hook struct {
	Workflow string
	Trigger  definition.Trigger // only its id, if FindHook returns an error of type *Refused

	version *version
	current db.GetWorkflowRow
}

// FindHook returns the webhook with this route, or nil if there is none or if it is switched off.
// The error is ErrOtherVersion if a save came in between, and of type *Refused if this build cannot
// read the definition.
func (e *Engine) FindHook(ctx context.Context, conn Database, method, path string) (h *Hook, err error) {
	err = transact(ctx, conn, func(q *db.Queries) error {
		h = nil
		found, err := q.FindWebhook(ctx, db.FindWebhookParams{WebhookMethod: text(method), WebhookPath: text(path)})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && !found.Enabled {
			return nil
		}
		if err != nil {
			return err
		}
		current, err := findWorkflow(ctx, q, found.WorkflowID)
		if _, off := errors.AsType[*Refused](err); off {
			return nil
		}
		if err != nil {
			return err
		}
		h = &Hook{Workflow: found.WorkflowID, Trigger: definition.Trigger{ID: found.TriggerID}, current: current}
		return nil
	})
	if err != nil || h == nil {
		return nil, err
	}
	h.version = readVersion(h.Workflow, h.current.Version.Int32, h.current.Definition)
	triggers, err := h.version.triggers(h.current.Definition)
	if err != nil {
		return h, err
	}
	i := slices.IndexFunc(triggers, func(t definition.Trigger) bool {
		return t.ID == h.Trigger.ID && t.Type == definition.Webhook && t.Method == method && t.Path == path && *t.Enabled
	})
	if i < 0 {
		return nil, ErrOtherVersion
	}
	h.Trigger = triggers[i]
	return h, nil
}

// Input gives what a call with this body starts a run with. It can take a while, and for that time
// many times the memory of the body. The errors are those of Start.
func (h *Hook) Input(body []byte) ([]byte, error) {
	if missing := h.version.missing(); len(missing) > 0 {
		return nil, &Refused{missing}
	}
	return h.version.workflow.WebhookInput(h.Trigger, body)
}

// Receive stores the run for one call of a webhook. The input comes from Input. There is at most
// one run for each delivery id, unless that is empty: repeated says that the run was there before.
// After ErrOtherVersion the webhook may not be the same any more, and nothing is stored.
func (e *Engine) Receive(ctx context.Context, conn Database, h *Hook, input []byte, delivery string) (s Started, repeated bool, err error) {
	b := beginning{
		workflow: h.Workflow, version: h.current, definition: h.version.workflow, input: input,
		who: by("trigger", h.Trigger.ID), lane: "default", trigger: h.Trigger.ID,
	}
	if delivery != "" {
		b.key = "hook:" + h.Workflow + ":" + h.Trigger.ID + ":" + delivery
	}
	err = transactOn(ctx, conn, terms{alone: true}, func(q *db.Queries, on terms) error {
		if err := lockVersion(ctx, q, h.Workflow, h.current.CurrentVersionID); err != nil {
			if _, off := errors.AsType[*Refused](err); off {
				return ErrOtherVersion
			}
			return err
		}
		var created bool
		var err error
		if s, created, err = e.create(ctx, q, on, b); err != nil {
			return err
		}
		if repeated = !created; repeated {
			first, err := q.FindRun(ctx, text(b.key))
			if err != nil {
				return err
			}
			s = Started{ID: first.ID.String(), Status: first.Status}
		}
		return nil
	})
	return s, repeated, err
}

// HookRejected notes calls of a webhook that were refused for the same reason.
func HookRejected(ctx context.Context, conn Database, workflow, trigger, reason string, count int) error {
	return transact(ctx, conn, func(q *db.Queries) error {
		return appendEvent(ctx, q, "webhook.rejected", pgtype.UUID{}, subject{}, theEngine,
			data{"workflow_id": workflow, "trigger_id": trigger, "reason": reason, "count": count})
	})
}

// Finished is a run that is over.
type Finished struct {
	ID, Status string
	Output     []byte // JSON, or nil if it has none
	Code       string // of its error, or empty
}

// ListFinished returns those of these runs that are over.
func ListFinished(ctx context.Context, conn Database, runs []string) (list []Finished, err error) {
	ids := make([]pgtype.UUID, len(runs))
	for i, r := range runs {
		if err := ids[i].Scan(r); err != nil {
			return nil, err
		}
	}
	err = transact(ctx, conn, func(q *db.Queries) error {
		rows, err := q.FinishedRuns(ctx, ids)
		list = make([]Finished, len(rows))
		for i, r := range rows {
			var why failure
			if r.Error != nil {
				if err := json.Unmarshal(r.Error, &why); err != nil {
					return err
				}
			}
			list[i] = Finished{r.ID.String(), r.Status, r.Output, why.Code}
		}
		return err
	})
	return list, err
}
