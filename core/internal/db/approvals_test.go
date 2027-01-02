package db_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// The test plan of docs/design/m6-approvals.patch, with its numbers. Numbers 1 and 22 are in
// core/migrate and core/worker. 8, 10, 11, 17, 18 and 19 are in TestApprovals, TestConcurrencySlot and
// TestCancel, and 21 is the two Python scripts.

func disabled(e *env, username string) pgtype.UUID {
	return val[pgtype.UUID](e, e.conn, `INSERT INTO users (username, disabled_at) VALUES ($1, now()) RETURNING id`, username)
}

func TestUsers(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) { // it has made the admin
		e.check("5: there is a first user only once",
			maybe(e.q.InsertFirstUser(e.ctx, "admin")) == nil && maybe(e.q.InsertFirstUser(e.ctx, "someone")) == nil)
		off := disabled(e, "old_admin")
		e.check("6: an unknown name gives no row", maybe(e.q.LockUser(e.ctx, "stranger")) == nil)
		admin, old := must(e.q.LockUser(e.ctx, "admin")), must(e.q.LockUser(e.ctx, "old_admin"))
		e.check("6: a disabled user is said to be", admin == db.LockUserRow{ID: e.user, Role: "admin"} && old == db.LockUserRow{ID: off, Role: "admin", Disabled: true}, admin, old)

		r := e.run()
		first := e.hold(e.q, e.step(e.q, r.top, "first", pending), r, nil)
		second := e.hold(e.q, e.step(e.q, r.top, "second", pending), r, nil)
		c1, _ := e.engine()
		c2, q2 := e.engine()
		disable := func() <-chan result[any] {
			return start(func() (any, error) {
				return c2.Exec(e.ctx, `UPDATE users SET disabled_at = now() WHERE id = $1`, e.user)
			})
		}
		decide := func(q *db.Queries, id pgtype.UUID) *db.DecideApprovalRow {
			return maybe(q.DecideApproval(e.ctx, db.DecideApprovalParams{ID: id, Status: "approved", DecidedBy: e.user}))
		}
		tx, q := e.begin(c1)
		must(q.LockUser(e.ctx, "admin"))
		off2 := disable()
		waited := waiting(off2)
		counted := decide(q, first)
		done(tx.Commit(e.ctx))
		must(finish(off2))
		e.check("7: disabling a user waits until their answer is stored", waited && counted != nil && e.approvalStatus(first) == "approved", waited, counted)
		e.check("7: and an answer after it does not count", must(e.q.LockUser(e.ctx, "admin")).Disabled && decide(e.q, second) == nil)

		e.exec(e.conn, `UPDATE users SET disabled_at = NULL WHERE id = $1`, e.user)
		tx, _ = e.begin(c1)
		e.exec(tx, `UPDATE users SET disabled_at = now() WHERE id = $1`, e.user)
		lock := start(func() (db.LockUserRow, error) { return q2.LockUser(e.ctx, "admin") })
		waited = waiting(lock)
		done(tx.Commit(e.ctx))
		now, err := finish(lock)
		e.check("7: one that comes while the user is being disabled waits, and sees it", waited && err == nil && now.Disabled, waited, now, err)
	})
}

// Two processes decide for the first time at the same moment.
func TestFirstUserAtOnce(t *testing.T) {
	t.Parallel()
	cfg := testdb.New(t)
	tx, err := testdb.Engine(t, cfg).Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.New(tx).InsertFirstUser(t.Context(), "admin"); err != nil {
		t.Fatal(err)
	}
	other := db.New(testdb.Engine(t, cfg))
	second := start(func() (pgtype.UUID, error) { return other.InsertFirstUser(t.Context(), "admin") })
	waited := waiting(second)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if id, err := finish(second); !waited || err != pgx.ErrNoRows {
		t.Errorf("5: the second one waited: %v, and got %v, %v, want no row", waited, id, err)
	}
}

func TestWhatWasShownStays(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		const input = `{"host": "db1", "command": "df"}`
		step := e.step(e.q, r.top, "gated", pending)
		ask := e.hold(e.q, step, r, []byte(input))
		changes := func(where string, id pgtype.UUID, sets ...string) {
			for _, set := range sets {
				got := e.raises(e.conn, `UPDATE `+where+` SET `+set+` WHERE id = $1`, id)
				e.check(fmt.Sprintf("%s: %s", where, set), got == restrict, got)
			}
		}
		listed := must(e.q.ListPendingApprovals(e.ctx, 10))
		shown := must(e.q.GetApproval(e.ctx, ask))
		e.check("9: the request is listed, and shows the input of the step", len(listed) == 1 && listed[0].ID == ask && sameJSON(shown.Input, input) &&
			shown.Node == listed[0].Node && shown.Status == "pending" && !shown.Overdue && !shown.DecidedBy.Valid, listed, shown)
		e.t.Run("3: while the step waits", func(*testing.T) {
			changes("steps", step, `input = '{}'`, `node = 'ssh.other'`, `status = 'pending', waiting_for = NULL`, `kind = 'approval'`)
		})
		e.t.Run("4: while the request waits", func(*testing.T) {
			changes("approvals", ask, `message = 'harmless'`, `details = '{"x": 1}'`, `expires_at = now() + interval '1 year'`, `approvers = '{anyone}'`,
				`capabilities = '{spend}'`, `by_policy = false, by_flow = true`, `agent = 'a', tool = 'b'`)
		})
		d := e.decide(ask, "approved", e.user)
		shown = must(e.q.GetApproval(e.ctx, ask))
		e.check("the decision names who made it", shown.Status == "approved" && shown.DecidedBy == text("admin") && shown.DecidedAt == d.DecidedAt, shown)
		off := disabled(e, "old_admin")
		e.t.Run("4: once it is answered", func(*testing.T) {
			changes("approvals", ask, `status = 'denied'`, `status = 'pending', decided_at = NULL, decided_by = NULL`, `decided_at = now() - interval '1 day'`,
				`decided_by = '`+off.String()+`'`, `comment = 'another'`)
		})
		must(e.q.ReleaseApprovedStep(e.ctx, step))
		c := e.claim("w")
		e.check("the worker gets what was shown", c.ID == step && sameJSON(c.Input, input) && c.Node == listed[0].Node)
	})
}

func TestRememberedApprovals(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		const triage, command = "each/triage", "run_command"
		n := 0
		call := func(r *run, agent, tool string) (step, ask pgtype.UUID) {
			n++
			step = e.step(e.q, r.top, fmt.Sprintf("call_%d", n), kind("tool_call"), pending)
			return step, e.requested(step, r, func(p *db.InsertApprovalParams) { p.Agent, p.Tool = text(agent), text(tool) })
		}
		remember := func(id pgtype.UUID, decision string) (*db.DecideApprovalRow, string) {
			d, err := e.q.DecideApproval(e.ctx, db.DecideApprovalParams{ID: id, Status: decision, DecidedBy: e.user, Remember: true})
			return &d, code(err)
		}
		find := func(r *run, agent, tool string) *pgtype.UUID {
			return maybe(e.q.FindRememberedApproval(e.ctx, db.FindRememberedApprovalParams{RunID: r.id, Agent: text(agent), Tool: text(tool)}))
		}
		r, other := e.run(), e.run()
		s1, once := call(r, triage, command)
		s2, also := call(r, triage, command)
		call(r, triage, "other_tool")
		call(r, "verify/triage", command)
		call(other, triage, command)
		_, closed := call(r, triage, command)
		e.decide(closed, "denied", e.user)

		e.check("14: nothing before an answer", find(r, triage, command) == nil)
		e.decide(once, "approved", e.user)
		e.check("14: nor after this once", find(r, triage, command) == nil)
		must(e.q.ReleaseApprovedStep(e.ctx, s1))
		_, good := call(r, triage, command)
		_, refused := remember(good, "denied")
		e.check("2: a denial cannot be remembered", refused == checkViolation, refused)
		_, err := remember(good, "approved")
		found := find(r, triage, command)
		e.check("14: after an answer for good: that approval", err == "" && found != nil && *found == good, err, found)
		e.check("15: another tool, another agent and another run: nothing",
			find(r, triage, "other_tool") == nil && find(r, "verify/triage", command) == nil && find(other, triage, command) == nil)
		same := must(e.q.ListSameTool(e.ctx, db.ListSameToolParams{RunID: r.id, Agent: text(triage), Tool: text(command)}))
		e.check("16: waiting requests for the same tool of the same agent are listed, and no others",
			slices.Equal(same, []db.ListSameToolRow{{ID: also, StepID: s2, ScopeID: r.top.id, Path: "call_2"}}), same)

		odd := approval(e.step(e.q, r.top, "odd", pending), r)
		odd.Agent = text(triage)
		e.check("2: an agent without a tool is refused", codeOf(e.q.InsertApproval(e.ctx, odd)) == checkViolation)
		plain := e.hold(e.q, e.step(e.q, r.top, "plain", pending), r, nil)
		_, refused = remember(plain, "approved")
		e.check("2: only a tool call can be remembered", refused == checkViolation, refused)
	})
}

// A step beside them has failed, or the container around them is closed. Requests whose step still
// waits stay open.
func TestCancelPendingApprovals(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		stays := e.hold(e.q, e.step(e.q, r.top, "stays", pending), r, nil)
		beside := e.step(e.q, r.top, "beside", pending)
		closed := e.hold(e.q, beside, r, nil)
		each := e.step(e.q, r.top, "each", kind("foreach"), pending)
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: each, ExpectedChildren: count(1)}))
		item := e.scope(e.q, r, each, "each[0]", nil)
		below := e.step(e.q, item, "x", path("each[0]/x"), pending)
		inside := e.hold(e.q, below, r, nil)
		other := e.run()
		elsewhere := e.hold(e.q, e.step(e.q, other.top, "x", pending), other, nil)

		e.check("20: while every step waits: none", len(must(e.q.CancelPendingApprovals(e.ctx, r.id))) == 0)
		must(e.q.FinishWaitingStep(e.ctx, db.FinishWaitingStepParams{ID: beside, WaitingFor: text("approval"), Status: "canceled"}))
		got := must(e.q.CancelPendingApprovals(e.ctx, r.id))
		e.check("20: the one of a step that was closed", slices.Equal(got, []db.CancelPendingApprovalsRow{{ID: closed, StepID: beside, ScopeID: r.top.id, Path: "beside"}}), got)
		must(e.q.StopStepsInside(e.ctx, db.StopStepsInsideParams{RunID: r.id, StartsWith: "each["}))
		got = must(e.q.CancelPendingApprovals(e.ctx, r.id))
		e.check("20: the one in a container that was closed", slices.Equal(got, []db.CancelPendingApprovalsRow{{ID: inside, StepID: below, ScopeID: item.id, Path: "each[0]/x"}}), got)
		e.check("20: the others stay open", e.approvalStatus(stays) == "pending" && e.approvalStatus(elsewhere) == "pending")
	})
}

// Four answers at the same moment, from two users, half yes and half no.
func TestAnswersAtOnce(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		second := val[pgtype.UUID](e, e.conn, `INSERT INTO users (username) VALUES ('second') RETURNING id`)
		var conns []*pgx.Conn
		for range 4 {
			c, _ := e.engine()
			conns = append(conns, c)
		}
		wrong := 0
		for range 50 {
			r := e.run()
			ask := e.hold(e.q, e.step(e.q, r.top, "gated", pending), r, nil)
			var answers []<-chan result[bool]
			for i, c := range conns {
				user, decision := []pgtype.UUID{e.user, second}[i%2], []string{"approved", "denied"}[i/2]
				answers = append(answers, start(func() (counts bool, err error) {
					err = pgx.BeginFunc(e.ctx, c, func(tx pgx.Tx) error {
						q := db.New(tx)
						if _, err := q.LockRun(e.ctx, r.id); err != nil {
							return err
						}
						_, err := q.DecideApproval(e.ctx, db.DecideApprovalParams{ID: ask, Status: decision, DecidedBy: user})
						counts = err == nil
						return ignoreNoRows(err)
					})
					return counts, err
				}))
			}
			counted := 0
			for _, a := range answers {
				if must(finish(a)) {
					counted++
				}
			}
			if counted != 1 {
				wrong++
			}
		}
		e.check("12: one of them counts", wrong == 0, wrong)
	})
}

// An answer, against a transaction that closes the same request, with a pause of up to 3 ms before
// each statement.
func TestAnswerAgainstOthers(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		c1, _ := e.engine()
		c2, _ := e.engine()
		type statement func(context.Context, *db.Queries) error
		transaction := func(c *pgx.Conn, statements ...statement) <-chan result[any] {
			return start(func() (any, error) {
				return nil, pgx.BeginFunc(e.ctx, c, func(tx pgx.Tx) error {
					q := db.New(tx)
					for _, s := range statements {
						time.Sleep(rand.N(3 * time.Millisecond))
						if err := ignoreNoRows(s(e.ctx, q)); err != nil {
							return err
						}
					}
					return nil
				})
			})
		}
		// race returns how many of these pairs Postgres had to part. The run must be open nowhere after it.
		race := func(pairs int, lock, cancel bool) (deadlocks int) {
			for range pairs {
				r := e.run()
				gated := e.step(e.q, r.top, "gated", pending)
				ask := e.hold(e.q, gated, r, nil)
				e.step(e.q, r.top, "fails")
				c := e.claim("w")
				answer := []statement{
					func(ctx context.Context, q *db.Queries) error { _, err := q.LockUser(ctx, "admin"); return err },
					func(ctx context.Context, q *db.Queries) error {
						if _, err := q.DecideApproval(ctx, db.DecideApprovalParams{ID: ask, Status: "approved", DecidedBy: e.user}); err != nil {
							return err
						}
						time.Sleep(rand.N(3 * time.Millisecond))
						if _, err := q.ReleaseApprovedStep(ctx, gated); err != nil {
							return err
						}
						time.Sleep(rand.N(3 * time.Millisecond))
						_, err := q.LockScope(ctx, r.top.id)
						return err
					},
				}
				lockRun := func(ctx context.Context, q *db.Queries) error { _, err := q.LockRun(ctx, r.id); return err }
				if lock {
					answer = append([]statement{lockRun}, answer...)
				}
				closeRequests := func(ctx context.Context, q *db.Queries) error {
					_, err := q.CancelPendingApprovals(ctx, r.id)
					return err
				}
				other := []statement{
					lockRun,
					func(ctx context.Context, q *db.Queries) error { _, err := q.RequestCancel(ctx, r.id); return err },
					func(ctx context.Context, q *db.Queries) error { _, err := q.CancelOpenSteps(ctx, r.id); return err },
					closeRequests,
					func(ctx context.Context, q *db.Queries) error { _, err := q.CancelOpenScopes(ctx, r.id); return err },
				}
				if !cancel { // the step beside it fails
					other = []statement{
						func(ctx context.Context, q *db.Queries) error { _, err := q.ReadRun(ctx, r.id); return err },
						func(ctx context.Context, q *db.Queries) error {
							_, err := q.FailStep(ctx, db.FailStepParams{ID: c.ID, WorkerID: text("w"), Attempt: c.Attempt, Error: []byte(`{"code": "x"}`), Column6: span(0)})
							return err
						},
						func(ctx context.Context, q *db.Queries) error { _, err := q.LockScope(ctx, r.top.id); return err },
						func(ctx context.Context, q *db.Queries) error { _, err := q.StopQueuedSteps(ctx, r.top.id); return err },
						func(ctx context.Context, q *db.Queries) error {
							_, err := q.FinishWaitingStep(ctx, db.FinishWaitingStepParams{ID: gated, WaitingFor: text("approval"), Status: "canceled"})
							return err
						},
						closeRequests,
					}
				}
				a, b := transaction(c1, answer...), transaction(c2, other...)
				for _, ch := range []<-chan result[any]{a, b} {
					if _, err := finish(ch); code(err) == "40P01" {
						deadlocks++
					} else {
						done(err)
					}
				}
				if state := val[string](e, e.conn, `SELECT a.status || ' ' || s.status FROM approvals a JOIN steps s ON s.id = a.step_id WHERE a.id = $1`, ask); lock &&
					state != "approved canceled" && state != "approved skipped" && state != "canceled canceled" {
					e.check("the request and its step agree", false, state)
				}
				e.exec(e.conn, `UPDATE steps SET status = 'canceled', finished_at = now(), worker_id = NULL WHERE run_id = $1 AND status IN ('queued', 'running')`, r.id)
			}
			return deadlocks
		}
		n := race(100, true, true)
		e.check("13: 100 times against a cancel: no deadlock", n == 0, n)
		n = race(100, true, false)
		e.check("13: 100 times against a step that fails beside it: no deadlock", n == 0, n)
		n = race(5, false, true) // almost every one, and each takes a second
		e.check("13: without LockRun there are some, so this test would see one", n > 0, n)
	})
}
