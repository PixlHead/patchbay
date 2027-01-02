package db_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"reflect"
	"regexp"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/spec"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// These tests need the development Postgres: make db-up.
//
// They show that each generated function sends and reads its values correctly.
// What the statements guarantee is tested by the port of spec/checks/db_test.py.

var statementName = regexp.MustCompile(`-- name: (\w+) :`)

// recorder notes the name of every statement that goes through it.
type recorder struct {
	*pgx.Conn
	ran map[string]bool
}

func (r recorder) note(sql string) {
	if m := statementName.FindStringSubmatch(sql); m != nil {
		r.ran[m[1]] = true
	}
}

func (r recorder) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	r.note(sql)
	return r.Conn.Exec(ctx, sql, args...)
}

func (r recorder) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	r.note(sql)
	return r.Conn.Query(ctx, sql, args...)
}

func (r recorder) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	r.note(sql)
	return r.Conn.QueryRow(ctx, sql, args...)
}

func text(s string) pgtype.Text { return pgtype.Text{String: s, Valid: true} }

func at(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

func span(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

func int8(n int64) pgtype.Int8 { return pgtype.Int8{Int64: n, Valid: true} }

func TestEveryStatement(t *testing.T) {
	ctx := t.Context()
	conn := testdb.Engine(t, testdb.New(t))
	rec := recorder{conn, map[string]bool{}}
	q := db.New(rec)

	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	equal := func(what string, got, want any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", what, got, want)
		}
	}
	sameJSON := func(what string, got []byte, want string) {
		t.Helper()
		var g, w any
		if err := errors.Join(json.Unmarshal(got, &g), json.Unmarshal([]byte(want), &w)); err != nil || !reflect.DeepEqual(g, w) {
			t.Errorf("%s: got %s, want %s (%v)", what, got, want, err)
		}
	}
	raw := func(sql string, args ...any) {
		t.Helper()
		_, err := conn.Exec(ctx, sql, args...)
		ok(err)
	}
	newID := func() (id pgtype.UUID) {
		t.Helper()
		ok(conn.QueryRow(ctx, `SELECT gen_random_uuid()`).Scan(&id))
		return id
	}

	// Definitions
	const wf = "disk_cleanup"
	user, err := q.InsertFirstUser(ctx, "admin")
	ok(err)
	admin, err := q.LockUser(ctx, "admin")
	ok(err)
	equal("user", admin, db.LockUserRow{ID: user, Role: "admin"})
	policy, err := q.InsertPolicyVersion(ctx, db.InsertPolicyVersionParams{Version: 1, Document: []byte(`{}`), CreatedBy: user})
	ok(err)
	rules, err := q.CurrentPolicy(ctx)
	ok(err)
	equal("current policy", rules, db.CurrentPolicyRow{ID: policy, Version: 1, Document: []byte(`{}`)})
	ruled, err := q.GetPolicy(ctx, policy)
	ok(err)
	equal("policy by id", ruled, db.GetPolicyRow{Version: 1, Document: []byte(`{}`)})
	ok(q.UpsertWorkflow(ctx, wf))
	ok(q.LockWorkflow(ctx, wf))
	version, err := q.InsertWorkflowVersion(ctx, db.InsertWorkflowVersionParams{
		WorkflowID: wf, Column2: []byte(`{"id": "disk_cleanup"}`), Sha256: "sha-1", Column4: []byte(`{"ssh": "0.1.0"}`), Column5: user,
	})
	ok(err)
	equal("version", version.Version, int32(1))
	var definition, nodeVersions []byte
	ok(conn.QueryRow(ctx, `SELECT definition, node_versions FROM workflow_versions WHERE id = $1`, version.ID).Scan(&definition, &nodeVersions))
	sameJSON("definition", definition, `{"id": "disk_cleanup"}`)
	sameJSON("node versions", nodeVersions, `{"ssh": "0.1.0"}`)
	ok(q.SetCurrentVersion(ctx, db.SetCurrentVersionParams{ID: wf, CurrentVersionID: int8(version.ID)}))
	saved, err := q.GetWorkflow(ctx, wf)
	ok(err)
	equal("current version", []any{saved.CurrentVersionID, saved.Version, saved.Enabled}, []any{int8(version.ID), pgtype.Int4{Int32: 1, Valid: true}, true})
	sameJSON("current definition", saved.Definition, `{"id": "disk_cleanup"}`)
	byID, err := q.GetVersion(ctx, version.ID)
	ok(err)
	equal("version by id", []any{byID.WorkflowID, byID.Version}, []any{wf, int32(1)})
	sameJSON("definition by id", byID.Definition, `{"id": "disk_cleanup"}`)
	found, err := q.FindVersion(ctx, db.FindVersionParams{WorkflowID: wf, Sha256: "sha-1"})
	ok(err)
	equal("found version", found, db.FindVersionRow{ID: version.ID, Version: 1})
	laidOut, err := q.SaveLayout(ctx, db.SaveLayoutParams{VersionID: version.ID, Column2: []byte(`{"steps": {}}`)})
	ok(err)
	equal("version with a layout", laidOut, version.ID)

	// Credentials
	sealed, err := q.InsertCredential(ctx, db.InsertCredentialParams{Name: "ops_ssh", Type: "ssh.key", Ciphertext: []byte{0, 1, 255}, KeyID: "k1", CreatedBy: user})
	ok(err)
	credential, err := q.GetCredential(ctx, "ops_ssh")
	ok(err)
	equal("credential", credential, db.GetCredentialRow{ID: sealed, Name: "ops_ssh", Type: "ssh.key", Ciphertext: []byte{0, 1, 255}, KeyID: "k1"})
	renewed, err := q.UpdateCredential(ctx, db.UpdateCredentialParams{ID: sealed, Ciphertext: []byte{2}, KeyID: "k2", Column4: true})
	ok(err)
	equal("updated credential", renewed, db.UpdateCredentialRow{Name: "ops_ssh", Type: "ssh.key"})
	credentials, err := q.ListCredentials(ctx)
	ok(err)
	equal("credentials", credentials, []db.ListCredentialsRow{{ID: sealed, Name: "ops_ssh", Type: "ssh.key", Ciphertext: []byte{2}, KeyID: "k2"}})
	deleted, err := q.DeleteCredential(ctx, "ops_ssh")
	ok(err)
	equal("deleted credential", deleted, db.DeleteCredentialRow{ID: sealed, Type: "ssh.key", KeyID: "k2"})

	// Starting a run
	slot := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	newRun := func(status, dedupe string) (pgtype.UUID, error) {
		return q.CreateRun(ctx, db.CreateRunParams{
			ID: newID(), WorkflowID: wf, VersionID: version.ID, PolicyVersionID: policy, Status: status, Lane: "default",
			Priority: 50, TriggerID: text("nightly"), DedupeKey: text(dedupe), ScheduledFor: at(slot), Input: []byte(`{"n": 1}`), CreatedBy: user,
		})
	}
	run, err := newRun("running", "slot-1")
	ok(err)
	_, err = newRun("running", "slot-1")
	equal("the same dedupe key again", err, pgx.ErrNoRows)
	running, err := q.CountRunningRuns(ctx, wf)
	ok(err)
	equal("running runs", running, db.CountRunningRunsRow{Running: 1})
	keyed, err := q.FindRun(ctx, text("slot-1"))
	ok(err)
	equal("run by its key", keyed, db.FindRunRow{ID: run, Status: "running"})
	started, err := q.ReadRun(ctx, run)
	ok(err)
	if !started.StartedAt.Valid || !started.DbNow.Valid || !started.ScheduledFor.Time.Equal(slot) {
		t.Errorf("times of the run: %+v", started)
	}
	sameJSON("run input", started.Input, `{"n": 1}`)
	started.Input, started.ScheduledFor, started.StartedAt, started.DbNow = nil, pgtype.Timestamptz{}, pgtype.Timestamptz{}, pgtype.Timestamptz{}
	equal("run", started, db.ReadRunRow{WorkflowID: wf, VersionID: version.ID, PolicyVersionID: policy, Status: "running", Lane: "default", Priority: 50, TriggerID: text("nightly")})
	newScope := func(run, parent pgtype.UUID, path string, vars []byte) pgtype.UUID {
		t.Helper()
		id := newID()
		ok(q.CreateScope(ctx, db.CreateScopeParams{ID: id, RunID: run, ParentStepID: parent, Path: path, Vars: vars}))
		return id
	}
	top := newScope(run, pgtype.UUID{}, "", nil)
	locked, err := q.LockScope(ctx, top)
	ok(err)
	if locked.RunID != run || locked.ParentStepID.Valid || locked.Vars != nil || locked.Status != "running" {
		t.Errorf("top scope: %+v", locked)
	}
	foundScope, err := q.FindScope(ctx, db.FindScopeParams{RunID: run, Path: ""})
	ok(err)
	equal("scope by path", foundScope, db.FindScopeRow{ID: top, Status: "running"})
	newStep := func(run, scope pgtype.UUID, key, kind, status string, change func(*db.InsertStepParams)) pgtype.UUID {
		t.Helper()
		p := db.InsertStepParams{
			ID: newID(), ScopeID: scope, RunID: run, StepKey: key, Path: key, Kind: kind, Status: status,
			MaxAttempts: 1, Lane: "default", Priority: 50,
		}
		if kind == "node" {
			p.Node, p.NodeVersion = text("ssh.exec"), text("0.1.0")
		}
		if change != nil {
			change(&p)
		}
		ok(q.InsertStep(ctx, p))
		return p.ID
	}
	claim := func(want pgtype.UUID) db.ClaimStepRow {
		t.Helper()
		c, err := q.ClaimStep(ctx, db.ClaimStepParams{WorkerID: text("w1"), Column2: []string{"default", "timed"}})
		ok(err)
		equal("claimed step", c.ID, want)
		return c
	}

	// One step from queue to result
	df := newStep(run, top, "df", "node", "pending", func(p *db.InsertStepParams) { p.Timeout = span(30 * time.Second) })
	_, err = q.QueueStep(ctx, db.QueueStepParams{ID: df, Input: []byte(`{"command": "df -P /"}`)})
	ok(err)
	c := claim(df)
	sameJSON("claimed input", c.Input, `{"command": "df -P /"}`)
	equal("node, attempt, limit and deadline", []any{c.Node, c.Attempt, c.Timeout, c.TimeoutAt.Valid}, []any{text("ssh.exec"), int32(1), span(30 * time.Second), true})
	beat, err := q.Heartbeat(ctx, db.HeartbeatParams{ID: df, WorkerID: text("w1"), Attempt: 1})
	ok(err)
	equal("cancel requested", beat, false)
	ok(q.InsertStepLogs(ctx, db.InsertStepLogsParams{Column1: df, Column2: 1, Column3: []string{"stdout", "engine"}, Column4: []string{"/dev/sda1 40%", "done"}}))
	var logged []string
	ok(conn.QueryRow(ctx, `SELECT array_agg(attempt || ' ' || stream || ' ' || line ORDER BY id) FROM step_logs WHERE step_id = $1`, df).Scan(&logged))
	equal("step logs", logged, []string{"1 stdout /dev/sda1 40%", "1 engine done"})
	done, err := q.CompleteStep(ctx, db.CompleteStepParams{ID: df, WorkerID: text("w1"), Attempt: 1, Output: []byte(`{"exit_code": 0}`)})
	ok(err)
	equal("completed step", done, db.CompleteStepRow{ScopeID: top, RunID: run, Path: "df"})
	_, err = q.CompleteStep(ctx, db.CompleteStepParams{ID: df, WorkerID: text("w1"), Attempt: 1})
	equal("a fenced statement on a finished step", err, pgx.ErrNoRows)
	steps, err := q.ListStepsInScope(ctx, top)
	ok(err)
	if len(steps) != 1 || steps[0].Status != "success" || steps[0].Error != nil {
		t.Errorf("steps in scope: %+v", steps)
	}
	results, err := q.ReadResults(ctx, db.ReadResultsParams{Column1: []pgtype.UUID{top}, Column2: []string{"df"}})
	ok(err)
	if len(results) != 1 || results[0].ScopeID != top || results[0].StepKey != "df" || results[0].Status != "success" || results[0].Error != nil {
		t.Fatalf("results: %+v", results)
	}
	sameJSON("output", results[0].Output, `{"exit_code": 0}`)

	// Failing, losing a worker, running out of time
	flaky := newStep(run, top, "flaky", "node", "queued", func(p *db.InsertStepParams) { p.RerunSafe, p.MaxAttempts = true, 3 })
	claim(flaky)
	failed, err := q.FailStep(ctx, db.FailStepParams{ID: flaky, WorkerID: text("w1"), Attempt: 1, Error: []byte(`{"code": "busy"}`), Column5: true, Column6: span(0)})
	ok(err)
	equal("after a retryable error", failed.Status, "queued")
	claim(flaky)
	raw(`UPDATE steps SET last_ping = now() - interval '5 minutes' WHERE id = $1`, flaky)
	lost, err := q.ReapLostSteps(ctx, db.ReapLostStepsParams{Column1: span(30 * time.Second), Column2: 3})
	ok(err)
	if len(lost) != 1 || lost[0].LostWorker != text("w1") || lost[0].Restarts != 1 || lost[0].Attempt != 2 || lost[0].Status != "queued" {
		t.Errorf("lost steps: %+v", lost)
	}
	claim(flaky)
	raw(`UPDATE steps SET timeout_at = now() - interval '1 minute' WHERE id = $1`, flaky)
	overdue, err := q.ExpireOverdueSteps(ctx, span(10*time.Second))
	ok(err)
	equal("overdue steps", overdue, []db.ExpireOverdueStepsRow{{ID: flaky, ScopeID: top, RunID: run, Path: "flaky", Kind: "node", Attempt: 3}})
	_, err = q.SkipStep(ctx, newStep(run, top, "optional", "node", "pending", nil))
	ok(err)

	wrong := newStep(run, top, "wrong", "node", "pending", nil)
	failedID, err := q.FailPendingStep(ctx, db.FailPendingStepParams{ID: wrong, Error: []byte(`{"code": "bad_params"}`)})
	ok(err)
	equal("failed pending step", failedID, wrong)

	// Containers and timers
	each := newStep(run, top, "each", "foreach", "pending", nil)
	waits, err := q.StartContainer(ctx, db.StartContainerParams{ID: each, ExpectedChildren: pgtype.Int4{Int32: 1, Valid: true}, Column3: []byte(`{"items": ["x"]}`)})
	ok(err)
	equal("started container", waits, db.StartContainerRow{ID: each, ExpectedChildren: pgtype.Int4{Int32: 1, Valid: true}})
	first, err := q.ReadItem(ctx, db.ReadItemParams{ID: each})
	ok(err)
	sameJSON("item", first, `"x"`)
	item := newScope(run, each, "each[0]", []byte(`{"index": 0}`))
	around, err := q.EnclosingScopes(ctx, item)
	ok(err)
	if len(around) != 2 {
		t.Fatalf("enclosing scopes: %+v", around)
	}
	sameJSON("variables", around[0].Vars, `{"index": 0}`)
	around[0].Vars = nil
	equal("enclosing scopes", around, []db.EnclosingScopesRow{{ID: item, ParentStepID: each, Path: "each[0]", Status: "running"}, {ID: top, Status: "running"}})
	opened, err := q.CountScopesOpened(ctx, each)
	ok(err)
	equal("scopes opened", opened, int64(1))
	finished, err := q.FinishScope(ctx, db.FinishScopeParams{ID: item, Status: "failed", Output: []byte(`"out"`), Error: []byte(`"err"`)})
	ok(err)
	equal("finished scope", finished, db.FinishScopeRow{ParentStepID: each, RunID: run, Path: "each[0]"})
	together, err := q.ForeachOutput(ctx, db.ForeachOutputParams{ParentStepID: each, Column2: 100})
	ok(err)
	equal("size of the outputs", together.Bytes, int64(len(`"out"`)))
	sameJSON("outputs", together.Output, `["out"]`)
	children, err := q.ChildFinished(ctx, db.ChildFinishedParams{ID: each, Column2: true})
	ok(err)
	equal("children", children, db.ChildFinishedRow{DoneChildren: 1, FailedChildren: 1, ExpectedChildren: pgtype.Int4{Int32: 1, Valid: true}, ScopeID: top})
	_, err = q.FinishWaitingStep(ctx, db.FinishWaitingStepParams{ID: each, WaitingFor: text("children"), Status: "failed", Output: []byte(`"out"`), Error: []byte(`"err"`)})
	ok(err)
	for table, id := range map[string]pgtype.UUID{"scopes": item, "steps": each} {
		var output, failure []byte
		ok(conn.QueryRow(ctx, `SELECT output, error FROM `+table+` WHERE id = $1`, id).Scan(&output, &failure))
		sameJSON(table+" output", output, `"out"`)
		sameJSON(table+" error", failure, `"err"`)
	}
	settle := newStep(run, top, "settle", "wait", "pending", nil)
	_, err = q.StartTimer(ctx, db.StartTimerParams{ID: settle, RunAt: at(slot)})
	ok(err)
	timers, err := q.DueTimers(ctx, 10)
	ok(err)
	equal("due timers", timers, []db.DueTimersRow{{ID: settle, ScopeID: top, RunID: run, Path: "settle", Kind: "wait"}})
	long := newStep(run, top, "long", "loop", "pending", nil)
	_, err = q.StartContainer(ctx, db.StartContainerParams{ID: long})
	ok(err)
	raw(`UPDATE steps SET timeout_at = now() WHERE id = $1`, long)
	past, err := q.OverdueContainers(ctx, 10)
	ok(err)
	equal("overdue containers", past, []db.OverdueContainersRow{{ID: long, ScopeID: top, RunID: run, Path: "long", WaitingFor: text("children")}})
	round := newScope(run, long, "long[0]", nil)
	inside := newStep(run, round, "x", "node", "queued", func(p *db.InsertStepParams) { p.Path = "long[0]/x" })
	claim(inside)
	below := newStep(run, round, "y", "node", "pending", func(p *db.InsertStepParams) { p.Path = "long[0]/y" })
	unfinished, err := q.ListRunningInside(ctx, db.ListRunningInsideParams{RunID: run, StartsWith: "long["})
	ok(err)
	equal("running inside", unfinished, []string{"long[0]/x"})
	ended, err := q.StopStepsInside(ctx, db.StopStepsInsideParams{RunID: run, StartsWith: "long["})
	ok(err)
	equal("stopped inside", ended, []db.StopStepsInsideRow{{ID: below, ScopeID: round, Path: "long[0]/y", Status: "skipped"}})
	shut, err := q.CloseScopesInside(ctx, db.CloseScopesInsideParams{RunID: run, StartsWith: "long["})
	ok(err)
	equal("closed inside", shut, []db.CloseScopesInsideRow{{ID: round, Path: "long[0]"}})

	// Approvals and pings
	hold := func(run, scope pgtype.UUID, key, tool string, expires time.Duration) (step, approval pgtype.UUID) {
		t.Helper()
		step, approval = newStep(run, scope, key, "node", "pending", nil), newID()
		agent := text("each/triage")
		agent.Valid = tool != ""
		_, err := q.HoldStepForApproval(ctx, db.HoldStepForApprovalParams{ID: step, Input: []byte(`{}`)})
		ok(err)
		until, err := q.InsertApproval(ctx, db.InsertApprovalParams{
			ID: approval, StepID: step, RunID: run, ByPolicy: true, Capabilities: []string{"remote.exec"}, Approvers: []string{"admin"},
			Message: "Run it?", Details: []byte(`{"node": "ssh.exec"}`), Column10: span(expires),
			Agent: agent, Tool: pgtype.Text{String: tool, Valid: tool != ""},
		})
		ok(err)
		equal("the request has a deadline", until.Valid && !until.Time.IsZero(), true)
		return step, approval
	}
	gated, yes := hold(run, top, "gated", "run_command", time.Hour)
	same, other := hold(run, top, "same", "run_command", 2*time.Hour)
	waitingFor, err := q.ListPendingApprovals(ctx, 1)
	ok(err)
	if len(waitingFor) != 1 || !waitingFor[0].RequestedAt.Valid || !waitingFor[0].ExpiresAt.Valid {
		t.Fatalf("pending approvals: %+v", waitingFor)
	}
	waitingFor[0].RequestedAt, waitingFor[0].ExpiresAt = pgtype.Timestamptz{}, pgtype.Timestamptz{}
	equal("the most urgent approval", waitingFor[0], db.ListPendingApprovalsRow{
		ID: yes, WorkflowID: wf, RunID: run, Path: "gated", Kind: "node", Node: text("ssh.exec"), ByPolicy: true, Capabilities: []string{"remote.exec"}, Tool: text("run_command"),
	})
	tool := db.FindRememberedApprovalParams{RunID: run, Agent: text("each/triage"), Tool: text("run_command")}
	_, err = q.FindRememberedApproval(ctx, tool)
	equal("nothing is remembered yet", err, pgx.ErrNoRows)
	decided, err := q.DecideApproval(ctx, db.DecideApprovalParams{ID: yes, Status: "approved", DecidedBy: user, Comment: text("fine"), Remember: true})
	ok(err)
	equal("decided", []any{decided.StepID, decided.RunID, decided.DecidedAt.Valid}, []any{gated, run, true})
	remembered, err := q.FindRememberedApproval(ctx, tool)
	ok(err)
	equal("remembered approval", remembered, yes)
	covered, err := q.ListSameTool(ctx, db.ListSameToolParams(tool))
	ok(err)
	equal("the same tool", covered, []db.ListSameToolRow{{ID: other, StepID: same, ScopeID: top, Path: "same"}})
	one, err := q.GetApproval(ctx, yes)
	ok(err)
	sameJSON("input that was shown", one.Input, `{}`)
	sameJSON("details", one.Details, `{"node": "ssh.exec"}`)
	equal("time of the decision", one.DecidedAt, decided.DecidedAt)
	one.Input, one.Details, one.RequestedAt, one.ExpiresAt, one.DecidedAt = nil, nil, pgtype.Timestamptz{}, pgtype.Timestamptz{}, pgtype.Timestamptz{}
	equal("approval", one, db.GetApprovalRow{
		ID: yes, WorkflowID: wf, RunID: run, StepID: gated, ScopeID: top, Path: "gated", Kind: "node", Node: text("ssh.exec"), ByPolicy: true,
		Capabilities: []string{"remote.exec"}, Agent: text("each/triage"), Tool: text("run_command"), Message: "Run it?", Status: "approved",
		DecidedBy: text("admin"), Comment: text("fine"),
	})
	released, err := q.ReleaseApprovedStep(ctx, gated)
	ok(err)
	equal("released step", released.Status, "queued")
	claim(gated)
	slow, late := hold(run, top, "slow", "", time.Millisecond)
	time.Sleep(10 * time.Millisecond)
	overtime, err := q.DueApprovals(ctx, 10)
	ok(err)
	equal("due approvals", overtime, []db.DueApprovalsRow{{ID: late, StepID: slow, RunID: run, ScopeID: top, Path: "slow"}})
	expired, err := q.ExpireApproval(ctx, late)
	ok(err)
	equal("expired approval", expired, db.ExpireApprovalRow{StepID: slow, RunID: run})
	rejected, err := q.RejectStep(ctx, db.RejectStepParams{ID: slow, Column2: "timed_out", Column3: "nobody answered"})
	ok(err)
	equal("rejected step", rejected, db.RejectStepRow{ScopeID: top, RunID: run, Path: "slow"})
	for _, approval := range []pgtype.UUID{yes, {}} {
		ok(q.InsertNotification(ctx, db.InsertNotificationParams{Kind: "worker_lost", Payload: []byte(`{"n": 1}`), ApprovalID: approval, RunID: run}))
	}
	pings, err := q.ClaimNotifications(ctx, db.ClaimNotificationsParams{Limit: 10, Column2: span(time.Minute)})
	ok(err)
	if len(pings) != 2 || pings[0].Channel != "discord" || pings[0].Attempts != 1 {
		t.Fatalf("pings: %+v", pings)
	}
	sameJSON("ping", pings[0].Payload, `{"n": 1}`)
	sentFor, err := q.MarkNotificationSent(ctx, db.MarkNotificationSentParams{ID: pings[0].ID, Attempts: 1})
	ok(err)
	equal("run of the sent ping", sentFor, run)
	givenUp, err := q.MarkNotificationFailed(ctx, db.MarkNotificationFailedParams{ID: pings[1].ID, LastError: text("503"), Column3: span(0), Column4: 1, Attempts: 1})
	ok(err)
	equal("ping that was given up", givenUp, db.MarkNotificationFailedRow{Status: "failed", RunID: run})

	// Triggers
	dbNow, err := q.DatabaseNow(ctx)
	ok(err)
	equal("the database has a time", dbNow.Valid && !dbNow.Time.IsZero(), true)
	hook, err := q.InsertWebhook(ctx, db.InsertWebhookParams{WorkflowID: wf, TriggerID: "alert", Enabled: true, WebhookMethod: text("POST"), WebhookPath: text("/x")})
	ok(err)
	equal("inserted webhook", hook, "alert")
	holder, err := q.FindWebhook(ctx, db.FindWebhookParams{WebhookMethod: text("POST"), WebhookPath: text("/x")})
	ok(err)
	equal("webhook with the route", holder, db.FindWebhookRow{WorkflowID: wf, TriggerID: "alert", Enabled: true})
	triggers, err := q.ListTriggers(ctx, wf)
	ok(err)
	equal("triggers", triggers, []db.ListTriggersRow{{TriggerID: "alert", Type: "webhook", Enabled: true, WebhookMethod: text("POST"), WebhookPath: text("/x")}})
	ok(q.DeleteTriggers(ctx, db.DeleteTriggersParams{WorkflowID: wf, Column2: []string{"alert"}}))

	// Schedules
	next := slot.AddDate(1, 0, 0)
	ok(q.UpsertSchedule(ctx, db.UpsertScheduleParams{WorkflowID: wf, TriggerID: "nightly", Enabled: true, NextFireAt: at(slot)}))
	clock, err := q.TryClockLock(ctx)
	ok(err)
	equal("clock lock", clock, true)
	due, err := q.DueSchedules(ctx, 10)
	ok(err)
	if len(due) != 1 || !due[0].NextFireAt.Time.Equal(slot) || !due[0].DbNow.Valid {
		t.Errorf("due schedules: %+v", due)
	}
	taken, err := q.LockSchedule(ctx, db.LockScheduleParams{WorkflowID: wf, TriggerID: "nightly"})
	ok(err)
	equal("locked schedule", taken.Time.Equal(slot), true)
	ok(q.AdvanceSchedule(ctx, db.AdvanceScheduleParams{WorkflowID: wf, TriggerID: "nightly", NextFireAt: at(next), LastFireAt: at(slot)}))

	// Cancelling, on a run that waited for its turn
	second, err := newRun("queued", "slot-2")
	ok(err)
	withRoom, err := q.QueuesWithRoom(ctx, 10)
	ok(err)
	equal("queues with room", withRoom, []string{wf})
	nextRun, err := q.NextQueuedRun(ctx, wf)
	ok(err)
	equal("next queued run", nextRun, second)
	_, err = q.StartQueuedRun(ctx, db.StartQueuedRunParams{ID: second, PolicyVersionID: policy})
	ok(err)
	secondTop := newScope(second, pgtype.UUID{}, "", nil)
	busy := newStep(second, secondTop, "busy", "node", "queued", nil)
	claim(busy)
	open, request := hold(second, secondTop, "open", "", time.Hour)
	held, err := q.LockRun(ctx, second)
	ok(err)
	equal("locked run", []any{held.WorkflowID, held.VersionID, held.PolicyVersionID, held.Status, held.CancelRequested}, []any{wf, version.ID, policy, "running", false})
	onFailure := newScope(second, pgtype.UUID{}, "@on_failure", nil)
	never := newStep(second, onFailure, "never", "node", "queued", nil)
	stopped, err := q.StopQueuedSteps(ctx, onFailure)
	ok(err)
	equal("stopped steps", stopped, []db.StopQueuedStepsRow{{ID: never, Path: "never", Status: "skipped"}})
	_, err = q.RequestCancel(ctx, second)
	ok(err)
	canceled, err := q.CancelOpenSteps(ctx, second)
	ok(err)
	equal("canceled steps", canceled, []db.CancelOpenStepsRow{{ID: open, ScopeID: secondTop, Path: "open", Kind: "node"}})
	dropped, err := q.CancelPendingApprovals(ctx, second)
	ok(err)
	equal("canceled approvals", dropped, []db.CancelPendingApprovalsRow{{ID: request, StepID: open, ScopeID: secondTop, Path: "open"}})
	closed, err := q.CancelOpenScopes(ctx, second)
	ok(err)
	equal("canceled scopes", len(closed), 2)
	requested, err := q.IsCancelRequested(ctx, second)
	ok(err)
	equal("IsCancelRequested", requested, true)
	beat, err = q.Heartbeat(ctx, db.HeartbeatParams{ID: busy, WorkerID: text("w1"), Attempt: 1})
	ok(err)
	equal("cancel requested", beat, true)
	left, err := q.CountRunningSteps(ctx, second)
	ok(err)
	equal("running steps", left, int64(1))
	_, err = q.CancelStep(ctx, db.CancelStepParams{ID: busy, WorkerID: text("w1"), Attempt: 1})
	ok(err)
	owner, err := q.FinishRun(ctx, db.FinishRunParams{ID: second, Status: "canceled", Output: []byte(`"out"`), Error: []byte(`"err"`)})
	ok(err)
	equal("workflow of the finished run", owner, wf)
	var output, failure []byte
	ok(conn.QueryRow(ctx, `SELECT output, error FROM runs WHERE id = $1`, second).Scan(&output, &failure))
	sameJSON("run output", output, `"out"`)
	sameJSON("run error", failure, `"err"`)
	over, err := q.FinishedRuns(ctx, []pgtype.UUID{run, second})
	ok(err)
	if len(over) != 1 || over[0].ID != second || over[0].Status != "canceled" {
		t.Fatalf("finished runs: %+v", over)
	}
	sameJSON("output of a finished run", over[0].Output, `"out"`)
	sameJSON("error of a finished run", over[0].Error, `"err"`)
	broken, err := q.CreateRun(ctx, db.CreateRunParams{
		ID: newID(), WorkflowID: wf, VersionID: version.ID, PolicyVersionID: policy, Status: "failed", Lane: "default", Priority: 50, Input: []byte(`{}`), Error: []byte(`{"code": "x"}`),
	})
	ok(err)
	ok(conn.QueryRow(ctx, `SELECT error FROM runs WHERE id = $1`, broken).Scan(&failure))
	sameJSON("error of a run that failed from the start", failure, `{"code": "x"}`)

	// Events, workers, retention
	ok(q.AppendEvent(ctx, db.AppendEventParams{Type: "run.created", RunID: second, ActorType: "user", ActorID: text("admin"), Data: []byte(`{"n": 1}`)}))
	made, err := q.EnsureEventPartitions(ctx, 4)
	ok(err)
	equal("partitions made", made, int32(1))
	ok(q.RegisterWorker(ctx, db.RegisterWorkerParams{ID: "w1", Hostname: "box", EngineVersion: "0.1.0", Lanes: []string{"default"}}))
	ok(q.WorkerSeen(ctx, "w1"))
	ok(q.WorkerStopped(ctx, "w1"))
	raw(`UPDATE runs SET finished_at = now() - interval '90 days' WHERE id = $1`, second)
	pruned, err := q.PruneRuns(ctx, db.PruneRunsParams{Column1: span(30 * 24 * time.Hour), Limit: 10})
	ok(err)
	equal("pruned runs", pruned, []pgtype.UUID{second})
	history, err := q.RunHistory(ctx, second)
	ok(err)
	if len(history) != 1 || history[0].Type != "run.created" || history[0].StepID.Valid {
		t.Fatalf("history: %+v", history)
	}
	sameJSON("event data", history[0].Data, `{"n": 1}`)
	ok(q.AppendEvent(ctx, db.AppendEventParams{Type: "step.failed", RunID: run, ScopeID: top, StepID: wrong, ActorType: "engine", Data: []byte(`{}`)}))
	failures, err := q.FailuresInScope(ctx, db.FailuresInScopeParams{RunID: run, ScopeID: top})
	ok(err)
	equal("failures in the scope", failures, []pgtype.UUID{wrong})

	// Agent budgets
	agent := newStep(run, top, "triage", "agent", "pending", nil)
	_, err = q.StartContainer(ctx, db.StartContainerParams{ID: agent})
	ok(err)
	talk := newScope(run, agent, "triage", nil)
	turn := newStep(run, talk, "turn_1", "model_turn", "queued", nil)
	claim(turn)
	var cost pgtype.Numeric
	ok(cost.Scan("0.004500"))
	_, err = q.CompleteStep(ctx, db.CompleteStepParams{ID: turn, WorkerID: text("w1"), Attempt: 1, TokensIn: int8(1200), TokensOut: int8(300), CostUsd: cost})
	ok(err)
	usage, err := q.AgentUsage(ctx, talk)
	ok(err)
	equal("agent usage", usage, db.AgentUsageRow{Turns: 1, Tokens: 1500, CostUsd: cost})
	raw(`UPDATE steps SET tokens_in = 3000000000 WHERE id = $1`, turn)
	usage, err = q.AgentUsage(ctx, talk)
	if err != nil {
		t.Errorf("a token total above 2,147,483,647: %v", err)
	}
	equal("large token total", usage.Tokens, int64(3000000300))

	b, err := fs.ReadFile(spec.FS, "db/queries.sql")
	ok(err)
	names := regexp.MustCompile(`(?m)^-- name: (\w+) :`).FindAllStringSubmatch(string(b), -1)
	for _, m := range names {
		if !rec.ran[m[1]] {
			t.Errorf("%s was not run", m[1])
		}
	}
	equal("statements run", len(rec.ran), len(names))
}
