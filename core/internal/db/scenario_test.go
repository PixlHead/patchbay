package db_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// The checks_*_test.go files are the port of spec/checks/db_test.py. Each check
// there is a subtest here, with the same words as its name. This file holds what
// they share.

// SQLSTATE codes the checks expect.
const (
	noPrivilege     = "42501"
	restrict        = "23001" // raised by the guard triggers
	checkViolation  = "23514"
	uniqueViolation = "23505"
	raised          = "P0001"
)

const workflow = "disk_cleanup"

// env is one scenario's database, with a workflow, a policy and an admin in it.
type env struct {
	t    *testing.T
	ctx  context.Context
	cfg  migrate.Config
	conn *pgx.Conn // connected as wf_engine
	q    *db.Queries

	user            pgtype.UUID
	version, policy int64
}

// unexpected carries an error from must to the scenario that called it.
type unexpected struct{ error }

// scenario runs f on a database of its own.
func scenario(t *testing.T, f func(e *env)) {
	t.Helper()
	withoutPolicy(t, func(e *env) {
		e.policy = val[int64](e, e.conn, `INSERT INTO policy_versions (version, document, created_by) VALUES (1, '{}', $1) RETURNING id`, e.user)
		f(e)
	})
}

// withoutPolicy is a scenario before the first policy, so no run can be created yet.
func withoutPolicy(t *testing.T, f func(e *env)) {
	t.Helper()
	defer func() {
		switch r := recover().(type) {
		case nil:
		case unexpected:
			t.Fatal(r.error)
		default:
			// Usually a nil row after a failed check. Left alone it would end the whole
			// test program, with the other scenarios unreported and their databases left behind.
			t.Fatalf("%v\n%s", r, debug.Stack())
		}
	}()
	e := &env{t: t, ctx: t.Context(), cfg: testdb.New(t)}
	e.conn = testdb.Engine(t, e.cfg)
	e.q = db.New(e.conn)

	e.user = must(e.q.InsertFirstUser(e.ctx, "admin"))
	done(e.q.UpsertWorkflow(e.ctx, workflow))
	v := must(e.q.InsertWorkflowVersion(e.ctx, db.InsertWorkflowVersionParams{
		WorkflowID: workflow, Column2: []byte(`{"schema_version": "v1alpha1", "id": "disk_cleanup", "steps": []}`),
		Sha256: "sha-1", Column4: []byte(`{}`), Column5: e.user,
	}))
	e.version = v.ID
	done(e.q.SetCurrentVersion(e.ctx, db.SetCurrentVersionParams{ID: workflow, CurrentVersionID: int8(v.ID)}))
	f(e)
}

// check records one named check.
func (e *env) check(name string, ok bool, detail ...any) {
	e.t.Helper()
	e.t.Run(name, func(t *testing.T) {
		t.Helper()
		if !ok {
			t.Errorf("failed %+v", detail)
		}
	})
}

// engine opens another connection as wf_engine.
func (e *env) engine() (*pgx.Conn, *db.Queries) {
	c := testdb.Engine(e.t, e.cfg)
	return c, db.New(c)
}

func (e *env) begin(c *pgx.Conn) (pgx.Tx, *db.Queries) {
	tx := must(c.Begin(e.ctx))
	return tx, db.New(tx)
}

// soon is a context for calls that must not wait for another connection.
func (e *env) soon() context.Context {
	ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	e.t.Cleanup(cancel)
	return ctx
}

func caller(err error) unexpected {
	_, path, line, _ := runtime.Caller(2)
	return unexpected{fmt.Errorf("%s:%d: %w", path, line, err)}
}

// must stops the scenario on an error. Only call it, done, maybe and val on the
// scenario's own goroutine.
func must[T any](v T, err error) T {
	if err != nil {
		panic(caller(err))
	}
	return v
}

func done(err error) {
	if err != nil {
		panic(caller(err))
	}
}

// maybe is must for a statement that can return no row, which gives nil.
func maybe[T any](v T, err error) *T {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		panic(caller(err))
	}
	return &v
}

// ignoreNoRows is for loops that end when a statement returns no row.
func ignoreNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// val runs a query that returns one value.
func val[T any](e *env, c querier, sql string, args ...any) T {
	var v T
	if err := c.QueryRow(e.ctx, sql, args...).Scan(&v); err != nil {
		panic(caller(fmt.Errorf("%s: %w", sql, err)))
	}
	return v
}

func (e *env) exec(c querier, sql string, args ...any) {
	if _, err := c.Exec(e.ctx, sql, args...); err != nil {
		panic(caller(fmt.Errorf("%s: %w", sql, err)))
	}
}

// code is the SQLSTATE of err, or "" when there is none.
func code(err error) string {
	if err == nil {
		return ""
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return err.Error()
}

// codeOf is code for a statement that returns a row.
func codeOf[T any](_ T, err error) string { return code(err) }

// raises runs a statement and returns the SQLSTATE it raised, or "".
func (e *env) raises(c querier, sql string, args ...any) string {
	_, err := c.Exec(e.ctx, sql, args...)
	return code(err)
}

type result[T any] struct {
	v   T
	err error
}

// start runs f on its own goroutine.
func start[T any](f func() (T, error)) <-chan result[T] {
	ch := make(chan result[T], 1)
	go func() {
		v, err := f()
		ch <- result[T]{v, err}
	}()
	return ch
}

// waiting says whether a started call is still running a moment later.
func waiting[T any](ch <-chan result[T]) bool {
	time.Sleep(300 * time.Millisecond)
	return len(ch) == 0
}

// finish waits for a started call.
func finish[T any](ch <-chan result[T]) (T, error) {
	select {
	case r := <-ch:
		return r.v, r.err
	case <-time.After(10 * time.Second):
		var zero T
		return zero, errors.New("still waiting after 10 seconds")
	}
}

func uuid() pgtype.UUID {
	id := pgtype.UUID{Valid: true}
	rand.Read(id.Bytes[:])
	id.Bytes[6] = id.Bytes[6]&0x0f | 0x40
	id.Bytes[8] = id.Bytes[8]&0x3f | 0x80
	return id
}

func count(n int32) pgtype.Int4 { return pgtype.Int4{Int32: n, Valid: true} }

func sameJSON(got []byte, want string) bool {
	var g, w any
	return json.Unmarshal(got, &g) == nil && json.Unmarshal([]byte(want), &w) == nil && reflect.DeepEqual(g, w)
}

// errorCode reads the code out of a step's error.
func errorCode(b []byte) string {
	var v struct{ Code string }
	json.Unmarshal(b, &v)
	return v.Code
}

type scope struct{ id, run pgtype.UUID }

type run struct {
	id  pgtype.UUID
	top scope // not set unless the run was created running
}

// tryRun creates a run, and its top scope if it is running. It returns nil when
// the dedupe key is taken. It is safe to call on any goroutine.
func (e *env) tryRun(q *db.Queries, change ...func(*db.CreateRunParams)) (*run, error) {
	p := db.CreateRunParams{
		ID: uuid(), WorkflowID: workflow, VersionID: e.version, PolicyVersionID: e.policy, Status: "running",
		Lane: "default", Priority: 50, Input: []byte(`{}`), CreatedBy: e.user,
	}
	for _, f := range change {
		f(&p)
	}
	if _, err := q.CreateRun(e.ctx, p); errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	r := &run{id: p.ID}
	if p.Status == "running" {
		r.top = scope{uuid(), p.ID}
		if err := q.CreateScope(e.ctx, db.CreateScopeParams{ID: r.top.id, RunID: p.ID}); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (e *env) run() *run { return must(e.tryRun(e.q)) }

func dedupe(key string) func(*db.CreateRunParams) {
	return func(p *db.CreateRunParams) { p.DedupeKey = text(key) }
}

func (e *env) scope(q *db.Queries, r *run, parent pgtype.UUID, path string, vars []byte) scope {
	s := scope{uuid(), r.id}
	done(q.CreateScope(e.ctx, db.CreateScopeParams{ID: s.id, RunID: r.id, ParentStepID: parent, Path: path, Vars: vars}))
	return s
}

type stepOption func(*db.InsertStepParams)

func pending(p *db.InsertStepParams)   { p.Status = "pending" }
func rerunSafe(p *db.InsertStepParams) { p.RerunSafe = true }

func kind(k string) stepOption         { return func(p *db.InsertStepParams) { p.Kind = k } }
func path(s string) stepOption         { return func(p *db.InsertStepParams) { p.Path = s } }
func lane(s string) stepOption         { return func(p *db.InsertStepParams) { p.Lane = s } }
func priority(n int16) stepOption      { return func(p *db.InsertStepParams) { p.Priority = n } }
func attempts(n int32) stepOption      { return func(p *db.InsertStepParams) { p.MaxAttempts = n } }
func limit(d time.Duration) stepOption { return func(p *db.InsertStepParams) { p.Timeout = span(d) } }

// newStep describes a queued node step, changed by the options.
func newStep(s scope, key string, options ...stepOption) db.InsertStepParams {
	p := db.InsertStepParams{
		ID: uuid(), ScopeID: s.id, RunID: s.run, StepKey: key, Path: key, Kind: "node",
		Status: "queued", MaxAttempts: 1, Lane: "default", Priority: 50,
	}
	for _, f := range options {
		f(&p)
	}
	if p.Kind == "node" || p.Kind == "tool_call" {
		p.Node, p.NodeVersion = text("ssh.exec"), text("0.1.0")
	}
	return p
}

func (e *env) step(q *db.Queries, s scope, key string, options ...stepOption) pgtype.UUID {
	p := newStep(s, key, options...)
	done(q.InsertStep(e.ctx, p))
	return p.ID
}

// claim takes the next step from the default lane, or from the lanes given.
func (e *env) claim(worker string, lanes ...string) *db.ClaimStepRow {
	if lanes == nil {
		lanes = []string{"default"}
	}
	return maybe(e.q.ClaimStep(e.ctx, db.ClaimStepParams{WorkerID: text(worker), Column2: lanes}))
}

// completion is a successful result for a claimed step.
func completion(c *db.ClaimStepRow, worker, output string) db.CompleteStepParams {
	return db.CompleteStepParams{ID: c.ID, WorkerID: text(worker), Attempt: c.Attempt, Output: []byte(output)}
}

func (e *env) complete(c *db.ClaimStepRow, worker, output string) *db.CompleteStepRow {
	return maybe(e.q.CompleteStep(e.ctx, completion(c, worker, output)))
}

func (e *env) heartbeat(c *db.ClaimStepRow, worker string) *bool {
	return maybe(e.q.Heartbeat(e.ctx, db.HeartbeatParams{ID: c.ID, WorkerID: text(worker), Attempt: c.Attempt}))
}

func (e *env) fail(c *db.ClaimStepRow, worker, failure string, retryable bool, delay time.Duration) *db.FailStepRow {
	return maybe(e.q.FailStep(e.ctx, db.FailStepParams{
		ID: c.ID, WorkerID: text(worker), Attempt: c.Attempt, Error: []byte(failure), Column5: retryable, Column6: span(delay),
	}))
}

// reaper is how ReapLostSteps is called: 30 seconds of silence, 3 restarts.
var reaper = db.ReapLostStepsParams{Column1: span(30 * time.Second), Column2: 3}

// silence makes running steps look as if their worker died some minutes ago.
func (e *env) silence(ids ...pgtype.UUID) {
	e.exec(e.conn, `UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE id = ANY($1::uuid[])`, ids)
}

func (e *env) stepStatus(id pgtype.UUID) string {
	return val[string](e, e.conn, `SELECT status FROM steps WHERE id = $1`, id)
}

// waitsFor returns a step's status and what it waits for, such as "waiting:timer".
func (e *env) waitsFor(id pgtype.UUID) string {
	return val[string](e, e.conn, `SELECT status || ':' || COALESCE(waiting_for, '') FROM steps WHERE id = $1`, id)
}

func (e *env) stepError(id pgtype.UUID) string {
	return errorCode(val[[]byte](e, e.conn, `SELECT error FROM steps WHERE id = $1`, id))
}

// approval describes a request that policy requires, open for an hour.
func approval(step pgtype.UUID, r *run) db.InsertApprovalParams {
	return db.InsertApprovalParams{
		ID: uuid(), StepID: step, RunID: r.id, ByPolicy: true, Capabilities: []string{}, Approvers: []string{"admin"},
		Message: "Run a command on db1", Details: []byte(`{}`), Column10: span(time.Hour),
	}
}

// hold makes a pending step wait for approval and returns the request's id.
func (e *env) hold(q *db.Queries, step pgtype.UUID, r *run, input []byte) pgtype.UUID {
	must(q.HoldStepForApproval(e.ctx, db.HoldStepForApprovalParams{ID: step, Input: input}))
	a := approval(step, r)
	must(q.InsertApproval(e.ctx, a))
	return a.ID
}

func (e *env) decide(id pgtype.UUID, decision string, user pgtype.UUID) *db.DecideApprovalRow {
	return maybe(e.q.DecideApproval(e.ctx, db.DecideApprovalParams{ID: id, Status: decision, DecidedBy: user}))
}

// requested does the same with a request that says more.
func (e *env) requested(step pgtype.UUID, r *run, change func(*db.InsertApprovalParams)) pgtype.UUID {
	must(e.q.HoldStepForApproval(e.ctx, db.HoldStepForApprovalParams{ID: step, Input: []byte(`{}`)}))
	a := approval(step, r)
	change(&a)
	must(e.q.InsertApproval(e.ctx, a))
	return a.ID
}

func (e *env) reject(step pgtype.UUID, code, message string) *db.RejectStepRow {
	return maybe(e.q.RejectStep(e.ctx, db.RejectStepParams{ID: step, Column2: code, Column3: message}))
}

func (e *env) approvalStatus(id pgtype.UUID) string {
	return val[string](e, e.conn, `SELECT status FROM approvals WHERE id = $1`, id)
}
