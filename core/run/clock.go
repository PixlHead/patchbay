package run

import (
	"context"
	"errors"
	"slices"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5/pgtype"
)

// Due is a timer whose time has come, or a container past its time limit.
type Due struct {
	Run  pgtype.UUID
	Path string // of the step
	Late bool   // a container past its time limit

	step, scope pgtype.UUID
	waitingFor  string
}

// ListDue returns what is due now, at most this many of each kind. It locks nothing, so
// others can see the same ones: Wake says who was first.
func ListDue(ctx context.Context, conn Database, most int32) (list []Due, err error) {
	err = transact(ctx, conn, func(q *db.Queries) error {
		list = nil
		// These come first, so that no timer starts a step that is stopped a moment later.
		late, err := q.OverdueContainers(ctx, most)
		if err != nil {
			return err
		}
		for _, s := range late {
			list = append(list, Due{Run: s.RunID, Path: s.Path, Late: true, step: s.ID, scope: s.ScopeID, waitingFor: s.WaitingFor.String})
		}
		timers, err := q.DueTimers(ctx, most)
		for _, s := range timers {
			list = append(list, Due{Run: s.RunID, Path: s.Path, step: s.ID, scope: s.ScopeID, waitingFor: forTimer})
		}
		return err
	})
	return list, err
}

// Wake lets a wait go on, or fails a container that is late, and moves the run along. It
// returns false if the step has ended already, as after a cancel.
func (e *Engine) Wake(ctx context.Context, conn Database, d Due) (woken bool, err error) {
	// Failing a container closes what is inside, so that needs the run alone from the start.
	err = e.moving(ctx, conn, d.Run, d.Late, func(m *move) error {
		woken = false
		// The scope before the step, because a scope that fails closes its timers.
		locked, err := m.q.LockScope(ctx, d.scope)
		if err != nil {
			return err
		}
		if !d.Late {
			woken, err = m.endWaiting(ctx, d.step, forTimer, nil, nil)
		} else {
			woken, err = m.expire(ctx, locked, d)
		}
		if err != nil || !woken {
			return err
		}
		return m.work(ctx, d.scope)
	})
	if errors.Is(err, errNoRun) {
		return false, nil
	}
	return woken && err == nil, err
}

// expire fails a container that has reached its time limit.
func (m *move) expire(ctx context.Context, locked db.LockScopeRow, d Due) (bool, error) {
	ended, err := m.endWaiting(ctx, d.step, d.waitingFor, nil, &stepError{Code: "timeout", Message: "time limit reached"})
	if err != nil || !ended {
		return ended, err
	}
	s, err := m.loadScope(ctx, locked)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(s.steps, func(s *step) bool { return s.ID == d.step })
	return true, m.closeInside(ctx, s.steps[i])
}
