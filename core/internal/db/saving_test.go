package db_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5"
)

// The test plan of docs/design/m1-saving.patch: what the statements that save a
// definition guarantee. The numbers are those of the plan.

const (
	deadlock   = "40P01"
	foreignKey = "23503"
)

// addVersion stores a version, without making it current.
func (e *env) addVersion(q *db.Queries, wf, sha string) db.InsertWorkflowVersionRow {
	return must(insertVersion(e.ctx, q, wf, sha))
}

func insertVersion(ctx context.Context, q *db.Queries, wf, sha string) (db.InsertWorkflowVersionRow, error) {
	return q.InsertWorkflowVersion(ctx, db.InsertWorkflowVersionParams{
		WorkflowID: wf, Column2: fmt.Appendf(nil, `{"sha": %q}`, sha), Sha256: sha, Column4: []byte(`{}`),
	})
}

func (e *env) setCurrent(id int64) {
	done(e.q.SetCurrentVersion(e.ctx, db.SetCurrentVersionParams{ID: workflow, CurrentVersionID: int8(id)}))
}

func find(wf, sha string) db.FindVersionParams {
	return db.FindVersionParams{WorkflowID: wf, Sha256: sha}
}

func (e *env) schedule(q *db.Queries, wf, trigger string, next time.Time) {
	done(q.UpsertSchedule(e.ctx, db.UpsertScheduleParams{WorkflowID: wf, TriggerID: trigger, Enabled: true, NextFireAt: at(next)}))
}

func hook(wf, trigger, method, path string) db.InsertWebhookParams {
	return db.InsertWebhookParams{WorkflowID: wf, TriggerID: trigger, Enabled: true, WebhookMethod: text(method), WebhookPath: text(path)}
}

func route(method, path string) db.FindWebhookParams {
	return db.FindWebhookParams{WebhookMethod: text(method), WebhookPath: text(path)}
}

func (e *env) triggerIDs(q *db.Queries, wf string) []string {
	var ids []string
	for _, r := range must(q.ListTriggers(e.ctx, wf)) {
		ids = append(ids, r.TriggerID)
	}
	return ids
}

func TestGetWorkflow(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		e.check("1: an id that was never saved gives no row", maybe(e.q.GetWorkflow(e.ctx, "never")) == nil)
		first := must(e.q.GetWorkflow(e.ctx, workflow))
		e.check("2: after a save, the current version", first.CurrentVersionID == int8(e.version) && first.Version == count(1) &&
			sameJSON(first.Definition, `{"schema_version": "v1alpha1", "id": "disk_cleanup", "steps": []}`), first)
		e.setCurrent(e.addVersion(e.q, workflow, "sha-2").ID)
		second := must(e.q.GetWorkflow(e.ctx, workflow))
		e.setCurrent(e.version)
		again := must(e.q.GetWorkflow(e.ctx, workflow))
		e.check("3: version 1 again while version 2 exists", second.Version == count(2) && again.Version == count(1), second, again)
		done(e.q.UpsertWorkflow(e.ctx, "empty"))
		empty := maybe(e.q.GetWorkflow(e.ctx, "empty"))
		e.check("4: a workflow with no version is a row of NULLs", empty != nil && !empty.CurrentVersionID.Valid && !empty.Version.Valid && empty.Definition == nil, empty)
		// From here the plan of docs/design/m3-running.patch, which adds enabled.
		e.check("M3 1: a saved workflow is enabled", again.Enabled)
		e.exec(e.conn, `UPDATE workflows SET enabled = false WHERE id = $1`, workflow)
		e.check("M3 2: and no longer after it is switched off", !must(e.q.GetWorkflow(e.ctx, workflow)).Enabled)
	})
}

func TestFindVersion(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		e.check("1: a hash that was never saved gives no row", maybe(e.q.FindVersion(e.ctx, find(workflow, "sha-2"))) == nil)
		e.setCurrent(e.addVersion(e.q, workflow, "sha-2").ID)
		old := maybe(e.q.FindVersion(e.ctx, find(workflow, "sha-1")))
		e.check("2: version 1 while version 2 is current", old != nil && old.ID == e.version && old.Version == 1, old)
		done(e.q.UpsertWorkflow(e.ctx, "other"))
		e.check("3: the same hash under another workflow gives no row", maybe(e.q.FindVersion(e.ctx, find("other", "sha-1"))) == nil)

		// Two connections save one new definition.
		c1, _ := e.engine()
		c2, _ := e.engine()
		tx1, q1 := e.begin(c1)
		tx2, q2 := e.begin(c2)
		done(q1.LockWorkflow(e.ctx, workflow))
		none := maybe(q1.FindVersion(e.ctx, find(workflow, "sha-3")))
		second := start(func() (db.FindVersionRow, error) {
			if err := q2.LockWorkflow(e.ctx, workflow); err != nil {
				return db.FindVersionRow{}, err
			}
			return q2.FindVersion(e.ctx, find(workflow, "sha-3"))
		})
		waited := waiting(second)
		made := e.addVersion(q1, workflow, "sha-3")
		done(tx1.Commit(e.ctx))
		found, err := finish(second)
		done(tx2.Commit(e.ctx))
		stored := val[int64](e, e.conn, `SELECT count(*) FROM workflow_versions WHERE sha256 = 'sha-3'`)
		e.check("4: with LockWorkflow the second waits, then finds the version", none == nil && waited && err == nil && found.ID == made.ID && stored == 1, waited, found, err, stored)

		tx1, q1 = e.begin(c1)
		tx2, q2 = e.begin(c2)
		one, two := maybe(q1.FindVersion(e.ctx, find(workflow, "sha-4"))), maybe(q2.FindVersion(e.ctx, find(workflow, "sha-4")))
		e.addVersion(q1, workflow, "sha-4")
		late := maybe(q2.FindVersion(e.ctx, find(workflow, "sha-4")))
		e.check("5: without LockWorkflow both find nothing", one == nil && two == nil && late == nil, one, two, late)
		done(tx1.Rollback(e.ctx))
		done(tx2.Rollback(e.ctx))
	})
}

func TestSaveLayout(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		save := func(version int64, ui string) *int64 {
			return maybe(e.q.SaveLayout(e.ctx, db.SaveLayoutParams{VersionID: version, Column2: []byte(ui)}))
		}
		savedAt := func() time.Time {
			return val[time.Time](e, e.conn, `SELECT updated_at FROM workflow_layouts WHERE version_id = $1`, e.version)
		}
		first := save(e.version, `{"steps": {"a": {"x": 1, "y": 2}}}`)
		e.check("1: the first layout returns the version id", first != nil && *first == e.version, first)
		before := savedAt()
		same := save(e.version, `{ "steps": {"a": {"y": 2, "x": 1}} }`)
		e.check("2: the same with other key order changes nothing", same == nil && savedAt().Equal(before), same)
		moved := save(e.version, `{"steps": {"a": {"x": 9, "y": 2}}}`)
		ui := val[[]byte](e, e.conn, `SELECT ui FROM workflow_layouts WHERE version_id = $1`, e.version)
		versions := val[int64](e, e.conn, `SELECT count(*) FROM workflow_versions`)
		e.check("3: a moved node is stored and adds no version", moved != nil && *moved == e.version && savedAt().After(before) &&
			sameJSON(ui, `{"steps": {"a": {"x": 9, "y": 2}}}`) && versions == 1, string(ui), versions)
		_, err := e.q.SaveLayout(e.ctx, db.SaveLayoutParams{VersionID: 999999, Column2: []byte(`{}`)})
		e.check("4: a version that does not exist is refused", code(err) == foreignKey, err)
	})
}

func TestDatabaseNow(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		tx, q := e.begin(e.conn)
		first := must(q.DatabaseNow(e.ctx))
		e.exec(tx, `SELECT pg_sleep(0.05)`)
		second := must(q.DatabaseNow(e.ctx))
		now := val[time.Time](e, tx, `SELECT now()`)
		done(tx.Rollback(e.ctx))
		e.check("1: now() of the transaction, also after a pause", first.Time.Equal(now) && second.Time.Equal(now), first, second, now)
	})
}

func TestListTriggers(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		past := time.Now().Add(-time.Hour).Truncate(time.Second)
		done(e.q.UpsertWorkflow(e.ctx, "other"))
		e.schedule(e.q, workflow, "nightly", past)
		must(e.q.InsertWebhook(e.ctx, hook(workflow, "alert", "POST", "/a")))
		must(e.q.InsertWebhook(e.ctx, hook("other", "beta", "POST", "/b")))
		rows := must(e.q.ListTriggers(e.ctx, workflow))
		e.check("1: a schedule and a webhook, in order, and none of another workflow", len(rows) == 2 &&
			rows[0] == db.ListTriggersRow{TriggerID: "alert", Type: "webhook", Enabled: true, WebhookMethod: text("POST"), WebhookPath: text("/a")} &&
			rows[1].TriggerID == "nightly" && rows[1].Type == "schedule" && rows[1].NextFireAt.Time.Equal(past) && !rows[1].WebhookPath.Valid, rows)

		saver, _ := e.engine()
		clock, _ := e.engine()

		tx, q := e.begin(saver)
		must(q.ListTriggers(e.ctx, workflow))
		newer := past.Add(30 * time.Minute)
		e.schedule(q, workflow, "nightly", newer)
		during := must(db.New(clock).DueSchedules(e.soon(), 10))
		done(tx.Commit(e.ctx))
		after := must(db.New(clock).DueSchedules(e.ctx, 10))
		e.check("2: the clock passes over rows a save holds, then sees the new slot",
			len(during) == 0 && len(after) == 1 && after[0].NextFireAt.Time.Equal(newer), during, after)

		tx, q = e.begin(clock)
		must(q.DueSchedules(e.ctx, 10))
		listed := start(func() ([]db.ListTriggersRow, error) { return db.New(saver).ListTriggers(e.ctx, workflow) })
		waited := waiting(listed)
		advanced := time.Now().Add(-time.Minute).Truncate(time.Second)
		done(q.AdvanceSchedule(e.ctx, db.AdvanceScheduleParams{WorkflowID: workflow, TriggerID: "nightly", NextFireAt: at(advanced), LastFireAt: at(newer)}))
		done(tx.Commit(e.ctx))
		rows, err := finish(listed)
		e.check("3: a save waits for the clock, then sees the slot it set",
			waited && err == nil && len(rows) == 2 && rows[1].NextFireAt.Time.Equal(advanced), waited, rows, err)

		// The clock holds the trigger and wants the workflow; the save the other way around.
		clockTx, clockQ := e.begin(clock)
		if due := must(clockQ.DueSchedules(e.ctx, 10)); len(due) != 1 {
			e.t.Fatalf("due: %+v", due)
		}
		saveTx, saveQ := e.begin(saver)
		done(saveQ.LockWorkflow(e.ctx, workflow))
		listed = start(func() ([]db.ListTriggersRow, error) { return saveQ.ListTriggers(e.ctx, workflow) })
		waited = waiting(listed)
		clockErr := clockQ.LockWorkflow(e.ctx, workflow)
		clockDone := clockTx.Rollback(e.ctx)
		_, saveErr := finish(listed)
		done(errors.Join(clockDone, saveTx.Rollback(e.ctx)))
		stopped := []string{code(clockErr), code(saveErr)}
		slices.Sort(stopped)
		saveTx, saveQ = e.begin(saver)
		againErr := saveQ.LockWorkflow(e.ctx, workflow)
		again := must(saveQ.ListTriggers(e.ctx, workflow))
		done(saveTx.Commit(e.ctx))
		e.check("4: in a deadlock one side is stopped, and the save works when run again",
			waited && slices.Equal(stopped, []string{"", deadlock}) && againErr == nil && len(again) == 2, waited, stopped, againErr)
	})
}

func TestDeleteTriggers(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		done(e.q.UpsertWorkflow(e.ctx, "other"))
		for _, id := range []string{"a", "b", "c"} {
			e.schedule(e.q, workflow, id, time.Now())
			e.schedule(e.q, "other", id, time.Now())
		}
		done(e.q.DeleteTriggers(e.ctx, db.DeleteTriggersParams{WorkflowID: workflow, Column2: []string{"a", "c", "nope"}}))
		left, others := e.triggerIDs(e.q, workflow), e.triggerIDs(e.q, "other")
		e.check("1: deletes the ids given, and no others", slices.Equal(left, []string{"b"}), left)
		e.check("2: the same ids in another workflow stay", slices.Equal(others, []string{"a", "b", "c"}), others)
		done(e.q.DeleteTriggers(e.ctx, db.DeleteTriggersParams{WorkflowID: workflow}))
		left = e.triggerIDs(e.q, workflow)
		e.check("3: a nil list deletes nothing", slices.Equal(left, []string{"b"}), left)
	})
}

func TestInsertWebhook(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		done(e.q.UpsertWorkflow(e.ctx, "other"))
		id := maybe(e.q.InsertWebhook(e.ctx, hook(workflow, "one", "POST", "/x")))
		noSlot := val[bool](e, e.conn, `SELECT next_fire_at IS NULL FROM trigger_state WHERE trigger_id = 'one'`)
		e.check("1: a free route returns the trigger id", id != nil && *id == "one" && noSlot, id, noSlot)

		off := hook(workflow, "off", "POST", "/off")
		off.Enabled = false
		must(e.q.InsertWebhook(e.ctx, off))
		tx, q := e.begin(e.conn)
		taken := maybe(q.InsertWebhook(e.ctx, hook("other", "mine", "POST", "/x")))
		owner := maybe(q.FindWebhook(e.ctx, route("POST", "/x")))
		takenOff := maybe(q.InsertWebhook(e.ctx, hook("other", "mine", "POST", "/off")))
		done(tx.Commit(e.ctx))
		e.check("2: a taken route, enabled or not, gives no row and FindWebhook still runs",
			taken == nil && takenOff == nil && owner != nil && owner.WorkflowID == workflow && owner.TriggerID == "one", taken, takenOff, owner)
		e.check("3: the same path with another method is accepted", maybe(e.q.InsertWebhook(e.ctx, hook("other", "put", "PUT", "/x"))) != nil)

		c1, _ := e.engine()
		c2, _ := e.engine()
		race := func(path string, end func(pgx.Tx) error) (waited bool, second *string) {
			tx1, q1 := e.begin(c1)
			tx2, q2 := e.begin(c2)
			must(q1.InsertWebhook(e.ctx, hook(workflow, "race"+path[1:], "POST", path)))
			call := start(func() (string, error) { return q2.InsertWebhook(e.ctx, hook("other", "race"+path[1:], "POST", path)) })
			waited = waiting(call)
			done(end(tx1))
			second = maybe(finish(call))
			done(tx2.Commit(e.ctx))
			return waited, second
		}
		waited, second := race("/commit", func(tx pgx.Tx) error { return tx.Commit(e.ctx) })
		e.check("4: the second waits, and gets no row when the first commits", waited && second == nil, waited, second)
		waited, second = race("/rollback", func(tx pgx.Tx) error { return tx.Rollback(e.ctx) })
		e.check("4: and the route when the first rolls back", waited && second != nil, waited, second)

		must(e.q.InsertWebhook(e.ctx, hook(workflow, "left", "POST", "/l")))
		must(e.q.InsertWebhook(e.ctx, hook(workflow, "right", "POST", "/r")))
		tx, q = e.begin(e.conn)
		done(q.DeleteTriggers(e.ctx, db.DeleteTriggersParams{WorkflowID: workflow, Column2: []string{"left", "right"}}))
		left := maybe(q.InsertWebhook(e.ctx, hook(workflow, "left", "POST", "/r")))
		right := maybe(q.InsertWebhook(e.ctx, hook(workflow, "right", "POST", "/l")))
		done(tx.Commit(e.ctx))
		e.check("5: two triggers swap paths after DeleteTriggers", left != nil && right != nil, left, right)
		_, err := e.q.InsertWebhook(e.ctx, hook(workflow, "left", "POST", "/new"))
		e.check("6: a trigger id that still has a row is refused", code(err) == uniqueViolation, err)
	})
}

func TestFindWebhook(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		must(e.q.InsertWebhook(e.ctx, hook(workflow, "one", "POST", "/x")))
		found := maybe(e.q.FindWebhook(e.ctx, route("POST", "/x")))
		e.check("1: names the workflow and the trigger", found != nil && *found == db.FindWebhookRow{WorkflowID: workflow, TriggerID: "one", Enabled: true}, found)
		e.check("2: another method or path gives no row",
			maybe(e.q.FindWebhook(e.ctx, route("GET", "/x"))) == nil && maybe(e.q.FindWebhook(e.ctx, route("POST", "/y"))) == nil)
	})
}
