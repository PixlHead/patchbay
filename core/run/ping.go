package run

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	texts "github.com/PixlHead/patchbay/core/internal/text"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Ping is a message of the engine itself to the people who run it (D8). It is stored with
// the change it announces, and sent later.
type Ping struct {
	Kind     string `json:"-"` // worker_lost, run_failed or approval_requested
	Workflow string `json:"workflow"`
	Run      string `json:"run"`
	Step     string `json:"step,omitempty"`     // its path. Empty if the output of the run was wrong
	Attempt  int32  `json:"attempt,omitempty"`  // for worker_lost
	Requeued bool   `json:"requeued,omitempty"` // for worker_lost: the step runs again. Otherwise it has failed
	Code     string `json:"code,omitempty"`
	Message  string `json:"message,omitempty"` // the beginning of it

	// For approval_requested, which has no code and no message.
	Approval string    `json:"approval,omitempty"` // the id of the request
	Until    time.Time `json:"until,omitzero"`
}

const (
	longestPing   = 300 // characters of an error's message
	mostAttempts  = 10  // at one ping
	firstDelay    = 10 * time.Second
	longestDelay  = time.Hour
	longestReason = 1 << 10 // bytes of why a ping was not sent
)

// ping stores a ping about the run, and about a request for approval if that is valid.
func (m *move) ping(ctx context.Context, p Ping, approval pgtype.UUID) error {
	p.Workflow, p.Run = m.row.WorkflowID, m.run.String()
	if long := []rune(p.Message); len(long) > longestPing {
		p.Message = string(long[:longestPing]) + "…"
	}
	payload, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return m.q.InsertNotification(ctx, db.InsertNotificationParams{Kind: p.Kind, Payload: payload, ApprovalID: approval, RunID: m.run})
}

// ClaimedPing is a ping that this process has to send.
type ClaimedPing struct {
	Ping
	ID     int64
	Number int32 // of the attempt
}

// ErrPingTaken means that a report on a ping changed nothing: another process has taken the
// ping since, or the same report was stored already and only the answer was lost.
var ErrPingTaken = errors.New("another process has taken the ping, or this is stored already")

// ClaimPing takes the oldest ping that is due, or returns nil if there is none. When the
// lease is over and nobody has said what became of it, the ping is due again.
func ClaimPing(ctx context.Context, conn Database, lease time.Duration) (*ClaimedPing, error) {
	var p *ClaimedPing
	err := transact(ctx, conn, func(q *db.Queries) error {
		p = nil
		rows, err := q.ClaimNotifications(ctx, db.ClaimNotificationsParams{Limit: 1, Column2: interval(lease)})
		if err != nil || len(rows) == 0 {
			return err
		}
		p = &ClaimedPing{ID: rows[0].ID, Number: rows[0].Attempts}
		if err := json.Unmarshal(rows[0].Payload, &p.Ping); err != nil {
			return err
		}
		p.Kind = rows[0].Kind
		return nil
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// PingSent stores that a ping went out.
func PingSent(ctx context.Context, conn Database, p *ClaimedPing) error {
	return transact(ctx, conn, func(q *db.Queries) error {
		run, err := q.MarkNotificationSent(ctx, db.MarkNotificationSentParams{ID: p.ID, Attempts: p.Number})
		if err != nil {
			return pingTaken(err)
		}
		return pingEvent(ctx, q, "notification.sent", p, run)
	})
}

// PingFailed stores why a ping did not go out. It is due again after a delay, or given up
// if this was the last attempt.
func PingFailed(ctx context.Context, conn Database, p *ClaimedPing, reason string) (givenUp bool, err error) {
	err = transact(ctx, conn, func(q *db.Queries) error {
		row, err := q.MarkNotificationFailed(ctx, db.MarkNotificationFailedParams{
			ID: p.ID, Attempts: p.Number, LastError: text(texts.Storable(texts.Cut(reason, longestReason))),
			Column3: interval(pingDelay(p.Number)), Column4: mostAttempts,
		})
		if err != nil {
			return pingTaken(err)
		}
		if givenUp = row.Status == "failed"; !givenUp {
			return nil // it is as pending as before
		}
		return pingEvent(ctx, q, "notification.failed", p, row.RunID)
	})
	return givenUp && err == nil, err
}

func pingTaken(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPingTaken
	}
	return err
}

// pingEvent leaves the event without a run. It comes at no fixed moment, so it would make
// the history of a run unpredictable.
func pingEvent(ctx context.Context, q *db.Queries, kind string, p *ClaimedPing, run pgtype.UUID) error {
	return appendEvent(ctx, q, kind, pgtype.UUID{}, subject{}, theEngine, data{"notification_id": p.ID, "kind": p.Kind, "run_id": run})
}

// pingDelay is the wait after the attempt with this number.
func pingDelay(attempt int32) time.Duration {
	d := firstDelay
	for range attempt - 1 {
		if d *= 2; d >= longestDelay {
			return longestDelay
		}
	}
	return d
}
