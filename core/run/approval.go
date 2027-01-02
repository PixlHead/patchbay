package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	texts "github.com/PixlHead/patchbay/core/internal/text"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// This file has the requests for a person's approval, as docs/design/engine-config.md describes
// them: asking, answering, and what happens if nobody answers.
//
// Approvals have no place in the order of the locks. Whoever answers one holds its run alone, and so
// does the clock when nobody has answered. Everyone else who closes one holds the run at least
// shared. So nobody waits for an approval while holding something that its owner needs.

// approver is who decides, as long as nobody can sign in.
const approver = "admin"

// longestQuestion is how many bytes the message of an approval step can have. A longer one fails the
// step: whoever approves a message with its end cut off does not know what they have approved.
const longestQuestion = 16 << 10

// request is what the engine asks a person.
type request struct {
	byPolicy, byFlow bool
	capabilities     []string // those that the policy has a rule for
	approvers        []string
	message          string
	details          []byte
	timeout          time.Duration
}

// gate says why a node step needs approval, or returns nil if it does not. A flow can add a gate and
// never remove one (D7): of the policy's part, the definition says no more than the name of the node.
func (m *move) gate(ctx context.Context, step *step) (*request, error) {
	node, _ := m.engine.nodes.Node(step.def.Node)
	p, err := m.engine.policy(ctx, m.q, m.row.PolicyVersionID)
	if err != nil {
		return nil, err
	}
	r := &request{
		byFlow: step.def.RequireApproval, capabilities: []string{}, approvers: []string{approver},
		message: fmt.Sprintf("May the step %s run %s?", step.Path, step.def.Node), details: []byte(`{}`), timeout: p.ApprovalTimeout,
	}
	for _, c := range p.ForStep(node.Capabilities) {
		r.byPolicy, r.capabilities = true, append(r.capabilities, string(c))
	}
	if !r.byPolicy && !r.byFlow {
		return nil, nil
	}
	return r, nil
}

// beginApproval asks what an approval step says.
func (m *move) beginApproval(ctx context.Context, s *scope, step *step, r *definition.Resolver) error {
	if err := m.readSteps(ctx, s, []any{step.def.Message, step.def.Details}); err != nil {
		return err
	}
	message, err := r.Text("message", step.def.Message)
	if err != nil {
		return err
	}
	if len(message) > longestQuestion {
		return sdk.Fail("bad_expression", "message: it has %d bytes, and the limit is %d", len(message), longestQuestion)
	}
	details := []byte(`{}`)
	if step.def.Details != nil {
		resolved, err := r.Value("details", step.def.Details)
		if err != nil {
			return err
		}
		if details, err = written("details", resolved); err != nil {
			return err
		}
	}
	timeout := time.Duration(step.def.Timeout)
	if timeout == 0 {
		p, err := m.engine.policy(ctx, m.q, m.row.PolicyVersionID)
		if err != nil {
			return err
		}
		timeout = p.ApprovalTimeout
	}
	return m.ask(ctx, s, step, nil, &request{
		byFlow: true, capabilities: []string{}, approvers: step.def.Approvers, message: message, details: details, timeout: timeout,
	})
}

// ask lets a step wait for a person. From here on its input is fixed, and what the person is shown is
// what runs.
func (m *move) ask(ctx context.Context, s *scope, step *step, input []byte, r *request) error {
	if _, err := m.q.HoldStepForApproval(ctx, db.HoldStepForApprovalParams{ID: step.ID, Input: input}); err != nil {
		return err
	}
	id := newID()
	expires, err := m.q.InsertApproval(ctx, db.InsertApprovalParams{
		ID: id, StepID: step.ID, RunID: m.run, ByPolicy: r.byPolicy, ByFlow: r.byFlow, Capabilities: r.capabilities,
		Approvers: r.approvers, Message: r.message, Details: r.details, Column10: interval(r.timeout),
	})
	if err != nil {
		return err
	}
	if err := m.ping(ctx, Ping{Kind: "approval_requested", Step: step.Path, Approval: id.String(), Until: expires.Time.UTC()}, id); err != nil {
		return err
	}
	if err := m.waiting(ctx, s, step, forApproval, data{}); err != nil {
		return err
	}
	return m.stepEvent(ctx, s, step, "approval.requested", data{
		"approval_id": id, "by_policy": r.byPolicy, "by_flow": r.byFlow, "capabilities": r.capabilities, "expires_at": moment(expires.Time),
	})
}

// closeRequests closes the requests of the run whose steps do not wait any more. Call it after
// everything that closes waiting steps.
func (m *move) closeRequests(ctx context.Context) error {
	closed, err := m.q.CancelPendingApprovals(ctx, m.run)
	if err != nil {
		return err
	}
	// The database returns them in no fixed order.
	slices.SortFunc(closed, func(a, b db.CancelPendingApprovalsRow) int { return strings.Compare(a.Path, b.Path) })
	for _, a := range closed {
		if err := m.event(ctx, "approval.canceled", subject{a.ScopeID, a.StepID}, theEngine, data{"path": a.Path, "approval_id": a.ID}); err != nil {
			return err
		}
	}
	return nil
}

// expireRequest fails a step that nobody has approved in time. It returns false if the request was
// answered or closed just before.
func (m *move) expireRequest(ctx context.Context, d Due) (bool, error) {
	_, err := m.q.ExpireApproval(ctx, d.approval)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	about := subject{d.scope, d.step}
	if err := m.event(ctx, "approval.timed_out", about, theEngine, data{"path": d.Path, "approval_id": d.approval}); err != nil {
		return false, err
	}
	return true, m.reject(ctx, about, "timed_out", "nobody answered the request for approval in time")
}

// reject fails a step that waits for approval. It had no attempt, and gets none.
func (m *move) reject(ctx context.Context, about subject, code, message string) error {
	s, err := m.q.RejectStep(ctx, db.RejectStepParams{ID: about.step, Column2: code, Column3: message})
	if err != nil {
		return fmt.Errorf("the step of an approval: %w", err)
	}
	return m.event(ctx, "step.failed", about, theEngine, data{"path": s.Path, "attempt": 0, "code": code})
}

// Approval is a request for a person's approval.
type Approval struct {
	ID           string
	Workflow     string
	Run          string
	Step         string   // its path
	Node         string   // that the step runs. Empty for an approval step, which runs nothing
	ByPolicy     bool     // the engine's policy asks
	ByFlow       bool     // the workflow asks
	Capabilities []string // the ones that the policy has a rule for
	RequestedAt  time.Time
	ExpiresAt    time.Time

	// Only ReadApproval fills in these.
	Message   string
	Input     []byte    // what will run, as JSON: the input of the step itself. Nil for an approval step
	Details   []byte    // what an approval step shows, as JSON
	Status    string    // pending, approved, denied, timed_out or canceled
	Overdue   bool      // the time to answer is over
	DecidedAt time.Time // or when it was closed in another way
	DecidedBy string    // the name of a user, if it was answered
	Comment   string
}

// ListApprovals returns what waits for an answer, the most urgent first, and at most this many.
func ListApprovals(ctx context.Context, conn Database, most int32) (list []Approval, err error) {
	err = transact(ctx, conn, func(q *db.Queries) error {
		rows, err := q.ListPendingApprovals(ctx, most)
		list = nil
		for _, a := range rows {
			list = append(list, Approval{
				ID: a.ID.String(), Workflow: a.WorkflowID, Run: a.RunID.String(), Step: a.Path, Node: a.Node.String,
				ByPolicy: a.ByPolicy, ByFlow: a.ByFlow, Capabilities: a.Capabilities, RequestedAt: a.RequestedAt.Time, ExpiresAt: a.ExpiresAt.Time,
			})
		}
		return err
	})
	return list, err
}

// ReadApproval returns one request. The error is of type *Refused if there is none with this id.
func ReadApproval(ctx context.Context, conn Database, id string) (*Approval, error) {
	a, err := readApproval(ctx, conn, id)
	if err != nil {
		return nil, err
	}
	return &Approval{
		ID: a.ID.String(), Workflow: a.WorkflowID, Run: a.RunID.String(), Step: a.Path, Node: a.Node.String,
		ByPolicy: a.ByPolicy, ByFlow: a.ByFlow, Capabilities: a.Capabilities, RequestedAt: a.RequestedAt.Time, ExpiresAt: a.ExpiresAt.Time,
		Message: a.Message, Input: a.Input, Details: a.Details, Status: a.Status, Overdue: a.Overdue,
		DecidedAt: a.DecidedAt.Time, DecidedBy: a.DecidedBy.String, Comment: a.Comment.String,
	}, nil
}

func readApproval(ctx context.Context, conn Database, id string) (a db.GetApprovalRow, err error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return a, refuse("%q is not the id of an approval", id)
	}
	err = transact(ctx, conn, func(q *db.Queries) error {
		a, err = q.GetApproval(ctx, pgtype.UUID{Bytes: parsed, Valid: true})
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("there is no approval %s", id)
		}
		return err
	})
	return a, err
}

// answerable says why an answer to a request would not count, or returns nil.
func answerable(a db.GetApprovalRow) error {
	switch {
	case a.Status != "pending":
		return refuse("approval %s is closed already: %s", a.ID, a.Status)
	case a.Overdue:
		return refuse("approval %s could be answered until %s only", a.ID, a.ExpiresAt.Time.UTC().Format(time.RFC3339))
	}
	return nil
}

// Answer is what a person says to a request.
type Answer struct {
	Approve bool
	Comment string
	Via     string // the way it came, for the log
}

// Decide stores the answer to a request and moves the run along. If several answers come, the first
// one counts. The others get an error of type *Refused, and so does one that comes too late.
func (e *Engine) Decide(ctx context.Context, conn Database, id string, a Answer) error {
	a.Comment = texts.Storable(a.Comment)
	if len(a.Comment) > longestMessage {
		return refuse("the comment has %d bytes, and the limit is %d", len(a.Comment), longestMessage)
	}
	asked, err := readApproval(ctx, conn, id)
	if err != nil {
		return err
	}
	if err := answerable(asked); err != nil {
		return err
	}
	if err := makeFirstUser(ctx, conn); err != nil {
		return err
	}
	err = e.moving(ctx, conn, asked.RunID, true, func(m *move) error { return m.decide(ctx, asked, a) })
	if errors.Is(err, errNoRun) {
		return refuse("there is no approval %s", id)
	}
	return err
}

// makeFirstUser makes the one who decides, if the engine has no user yet.
func makeFirstUser(ctx context.Context, conn Database) error {
	return transact(ctx, conn, func(q *db.Queries) error {
		id, err := q.InsertFirstUser(ctx, approver)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return appendEvent(ctx, q, "user.created", pgtype.UUID{}, subject{}, theEngine, data{"user_id": id, "username": approver})
	})
}

// decide must have the run alone.
func (m *move) decide(ctx context.Context, asked db.GetApprovalRow, a Answer) error {
	user, err := m.q.LockUser(ctx, approver) // whoever disables the user waits until the answer is stored
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse("there is no user %s", approver)
	}
	if err != nil {
		return err
	}
	if user.Disabled {
		return refuse("the user %s is disabled and cannot decide", approver)
	}
	decision := "denied"
	if a.Approve {
		decision = "approved"
	}
	stored, err := m.q.DecideApproval(ctx, db.DecideApprovalParams{ID: asked.ID, Status: decision, DecidedBy: user.ID, Comment: text(a.Comment)})
	if errors.Is(err, pgx.ErrNoRows) {
		now, err := m.q.GetApproval(ctx, asked.ID) // someone was faster
		if err != nil {
			return err
		}
		if err := answerable(now); err != nil {
			return err
		}
		return refuse("the user %s may not decide approval %s", approver, asked.ID)
	}
	if err != nil {
		return err
	}
	about := subject{asked.ScopeID, asked.StepID}
	if err := m.event(ctx, "approval.decided", about, by("user", user.ID.String()),
		data{"path": asked.Path, "approval_id": asked.ID, "decision": decision, "via": a.Via}); err != nil {
		return err
	}
	switch {
	case !a.Approve:
		why := "denied by " + approver
		if a.Comment != "" {
			why += ": " + a.Comment
		}
		err = m.reject(ctx, about, decision, texts.Cut(why, longestMessage))
	case asked.Kind == definition.ApprovalStep:
		err = m.endApproval(ctx, asked, decision, stored.DecidedAt.Time, a.Comment)
	default:
		if _, err := m.q.ReleaseApprovedStep(ctx, asked.StepID); err != nil {
			return fmt.Errorf("the step of an approval: %w", err)
		}
		err = m.event(ctx, "step.queued", about, theEngine, data{"path": asked.Path, "approval_id": asked.ID})
	}
	if err != nil {
		return err
	}
	return m.work(ctx, asked.ScopeID)
}

// endApproval ends an approval step that was approved, with the answer as its output.
func (m *move) endApproval(ctx context.Context, asked db.GetApprovalRow, decision string, at time.Time, comment string) error {
	output := map[string]any{"decision": decision, "by": approver, "at": moment(at), "comment": nil}
	if comment != "" {
		output["comment"] = comment
	}
	b, err := json.Marshal(output)
	if err != nil {
		return err
	}
	ended, err := m.endWaiting(ctx, asked.StepID, forApproval, b, nil)
	if err == nil && !ended {
		err = fmt.Errorf("step %s does not wait for approval %s", asked.Path, asked.ID)
	}
	return err
}
