package save_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/spec"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// These tests need the development Postgres: make db-up. Each has a database of its own
// and saves as wf_engine.

type env struct {
	*testing.T
	cfg   migrate.Config
	conn  *pgx.Conn
	nodes *catalog.Catalog
}

func setup(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	nodes, err := catalog.Load(spec.FS, "examples")
	if err != nil {
		t.Fatal(err)
	}
	cfg := testdb.New(t)
	return &env{t, cfg, testdb.Engine(t, cfg), nodes}
}

func (e *env) trySave(db save.Database, doc string) (save.Result, error) {
	return save.Definition(e.Context(), db, []byte(doc), e.nodes, "wf_engine")
}

func (e *env) save(doc string) save.Result {
	e.Helper()
	r, err := e.trySave(e.conn, doc)
	if err != nil {
		e.Fatal(err)
	}
	return r
}

func (e *env) exec(sql string, args ...any) {
	e.Helper()
	if _, err := e.conn.Exec(e.Context(), sql, args...); err != nil {
		e.Fatal(err)
	}
}

// lines runs a query that gives one text a row.
func (e *env) lines(sql string, args ...any) []string {
	e.Helper()
	rows, err := e.conn.Query(e.Context(), sql, args...)
	if err != nil {
		e.Fatal(err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		e.Fatal(err)
	}
	return lines
}

func (e *env) equal(what string, got, want any) {
	e.Helper()
	if !reflect.DeepEqual(got, want) {
		e.Errorf("%s\ngot  %+v\nwant %+v", what, got, want)
	}
}

// everything is every row a save can touch, with its times.
func (e *env) everything() []string {
	e.Helper()
	return e.lines(`
		SELECT 'workflow ' || to_jsonb(t)::text FROM workflows t UNION ALL
		SELECT 'version '  || to_jsonb(t)::text FROM workflow_versions t UNION ALL
		SELECT 'layout '   || to_jsonb(t)::text FROM workflow_layouts t UNION ALL
		SELECT 'trigger '  || to_jsonb(t)::text FROM trigger_state t UNION ALL
		SELECT 'event '    || to_jsonb(t)::text FROM events t ORDER BY 1`)
}

func (e *env) lastEvent() (id int64) {
	e.Helper()
	if err := e.conn.QueryRow(e.Context(), `SELECT COALESCE(max(id), 0) FROM events`).Scan(&id); err != nil {
		e.Fatal(err)
	}
	return id
}

// events lists what was logged after an event, as its type and data.
func (e *env) events(after int64) []string {
	e.Helper()
	return e.lines(`SELECT type || ' ' || data FROM events WHERE id > $1 ORDER BY id`, after)
}

// newEvents checks the events since one was the last.
func (e *env) newEvents(after int64, want ...string) {
	e.Helper()
	read := func(lines []string) (out []any) {
		for _, line := range lines {
			kind, data, _ := strings.Cut(line, " ")
			var v map[string]any
			if err := json.Unmarshal([]byte(data), &v); err != nil {
				e.Fatalf("%s: %v", line, err)
			}
			out = append(out, kind, v)
		}
		return out
	}
	got := e.events(after)
	if !reflect.DeepEqual(read(got), read(want)) {
		e.Errorf("events\ngot\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func example(t testing.TB, name string) string {
	t.Helper()
	b, err := spec.FS.ReadFile("examples/" + name + ".workflow.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// flow is a definition of one step with the triggers given. text makes it differ.
func flow(id, text string, triggers ...string) string {
	return fmt.Sprintf(`{"schema_version": "v1alpha1", "id": %q, "name": %q, "triggers": [%s], "steps": [{"id": "a", "type": "wait", "for": "1s"}]}`,
		id, text, strings.Join(triggers, ", "))
}

func schedule(id, cron, more string) string {
	return fmt.Sprintf(`{"id": %q, "type": "schedule", "cron": %q%s}`, id, cron, more)
}

func webhook(id, method, path, more string) string {
	return fmt.Sprintf(`{"id": %q, "type": "webhook", "method": %q, "path": %q, "auth": {"type": "none"}%s}`, id, method, path, more)
}

const yearly = "0 0 1 1 *" // its next slot is the same for a whole year

func (e *env) newYear() string {
	e.Helper()
	return e.lines(`SELECT to_char(date_trunc('year', now() AT TIME ZONE 'UTC') + interval '1 year', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')`)[0]
}

func (e *env) slot(trigger string) time.Time {
	e.Helper()
	var at time.Time
	if err := e.conn.QueryRow(e.Context(), `SELECT next_fire_at FROM trigger_state WHERE trigger_id = $1`, trigger).Scan(&at); err != nil {
		e.Fatal(err)
	}
	return at.UTC()
}

func TestExamplesSave(t *testing.T) {
	e := setup(t)
	for _, name := range []string{"minimal", "disk-cleanup"} {
		r := e.save(example(t, name))
		if r.Version != 1 || r.Previous != 0 || !r.Created || !r.Activated {
			t.Errorf("%s: %+v", name, r)
		}
	}
	e.equal("versions", e.lines(`SELECT concat_ws(' ', w.id, v.version, v.node_versions, v.created_by, l.ui IS NOT NULL)
		FROM workflows w JOIN workflow_versions v ON v.id = w.current_version_id LEFT JOIN workflow_layouts l ON l.version_id = v.id ORDER BY w.id`),
		[]string{`disk_cleanup 1 {"ssh": "0.1.0", "discord": "0.1.0"} t`, `hello 1 {"discord": "0.1.0"} f`})
	e.equal("triggers", e.lines(`SELECT concat_ws(' ', trigger_id, type, enabled, next_fire_at > now(), webhook_method, webhook_path) FROM trigger_state ORDER BY trigger_id`),
		[]string{"disk_alert webhook t POST /hooks/disk-alert", "nightly schedule t t"})
	e.equal("no definition holds a ui block", e.lines(`SELECT workflow_id FROM workflow_versions WHERE definition ? 'ui'`), []string{})
	e.equal("who did it", e.lines(`SELECT DISTINCT concat_ws(' ', actor_type, actor_id, run_id, scope_id, step_id) FROM events`), []string{"operator wf_engine"})
}

// The second save writes nothing at all: no version, no event, and no updated_at.
func TestSavingTwiceCreatesOneVersion(t *testing.T) {
	e := setup(t)
	for _, name := range []string{"minimal", "disk-cleanup"} {
		first := e.save(example(t, name))
		before := e.everything()
		second := e.save(example(t, name))
		e.equal(name, second, save.Result{Workflow: first.Workflow, Version: 1, Previous: 1})
		e.equal(name+": every row", e.everything(), before)
	}
}

func TestOnlyUIChanged(t *testing.T) {
	e := setup(t)
	doc := func(ui string) string {
		return strings.Replace(flow("w", "x"), `"steps"`, ui+` "steps"`, 1)
	}
	layout := func() string { return e.lines(`SELECT ui::text FROM workflow_layouts`)[0] }
	e.save(doc(`"ui": {"zoom": 1},`))
	rows := func() []string {
		return slices.DeleteFunc(e.everything(), func(s string) bool { return strings.HasPrefix(s, "layout") })
	}
	before := rows()
	e.equal("result", e.save(doc(`"ui": {"zoom": 2},`)), save.Result{Workflow: "w", Version: 1, Previous: 1, Layout: true})
	e.equal("the new layout", layout(), `{"workflow": {"zoom": 2}}`)
	e.equal("a file with no ui blocks", e.save(doc("")), save.Result{Workflow: "w", Version: 1, Previous: 1})
	e.equal("leaves the layout alone", layout(), `{"workflow": {"zoom": 2}}`)
	e.equal("no version, no event, no updated_at", rows(), before)

	e.save(flow("w", "another"))
	e.equal("a new version has no layout", e.lines(`SELECT v.version::text FROM workflow_layouts JOIN workflow_versions v ON v.id = version_id`), []string{"1"})
}

// Each row of the table "Which version becomes current" in the design note.
func TestWhichVersionBecomesCurrent(t *testing.T) {
	e := setup(t)
	a, b, c := flow("w", "a"), flow("w", "b"), flow("w", "c")
	for _, step := range []struct {
		doc  string
		want save.Result
	}{
		{a, save.Result{Workflow: "w", Version: 1, Created: true, Activated: true}},
		{a, save.Result{Workflow: "w", Version: 1, Previous: 1}},
		{b, save.Result{Workflow: "w", Version: 2, Previous: 1, Created: true, Activated: true}},
		{a, save.Result{Workflow: "w", Version: 1, Previous: 2, Activated: true}},
		{c, save.Result{Workflow: "w", Version: 3, Previous: 1, Created: true, Activated: true}},
	} {
		e.equal("result", e.save(step.doc), step.want)
		e.equal("current", e.lines(`SELECT v.version::text FROM workflows w JOIN workflow_versions v ON v.id = w.current_version_id`), []string{fmt.Sprint(step.want.Version)})
	}
	e.equal("versions", e.lines(`SELECT version || ' ' || (definition->>'name') FROM workflow_versions ORDER BY version`), []string{"1 a", "2 b", "3 c"})
}

// What the database gives back has the same hash, so exporting and saving makes no version.
func TestReadBackGivesTheSameHash(t *testing.T) {
	e := setup(t)
	numbers := `{"schema_version": "v1alpha1", "id": "numbers", "output": [1e21, 1.0, 1.50, 1e-7, 5e-324, 9007199254740993, 9007199254740993.5, -0.0,
		1.7976931348623157e308, 123456789012345678901234567890.25, "\u00e9\u2028\u0001/"], "steps": [{"id": "a", "type": "wait", "for": "1s"}]}`
	for _, doc := range []string{example(t, "minimal"), example(t, "disk-cleanup"), numbers} {
		r := e.save(doc)
		back := e.lines(`SELECT definition::text FROM workflow_versions WHERE workflow_id = $1`, r.Workflow)[0]
		stored, err := definition.Store([]byte(back))
		if err != nil {
			t.Fatal(err)
		}
		e.equal(r.Workflow+": hash", []string{stored.SHA256}, e.lines(`SELECT sha256 FROM workflow_versions WHERE workflow_id = $1`, r.Workflow))
		e.equal(r.Workflow+": saved again", e.save(back), save.Result{Workflow: r.Workflow, Version: 1, Previous: 1})
	}
}

// The exact events of each kind of save.
func TestEvents(t *testing.T) {
	e := setup(t)
	next := e.newYear()
	sha := func(doc string) string {
		s, err := definition.Store([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		return s.SHA256
	}
	saved := func(doc string, want ...string) {
		t.Helper()
		last := e.lastEvent()
		e.save(doc)
		e.newEvents(last, want...)
	}
	created := func(doc string, version int) string {
		return fmt.Sprintf(`workflow.version_created {"workflow_id": "w", "version": %d, "sha256": %q}`, version, sha(doc))
	}
	activated := func(version int, previous string) string {
		return fmt.Sprintf(`workflow.version_activated {"workflow_id": "w", "version": %d, "previous_version": %s}`, version, previous)
	}
	trigger := func(what, id, kind, rows string) string {
		return fmt.Sprintf(`trigger.%s {"workflow_id": "w", "trigger_id": %q, "type": %q, %s}`, what, id, kind, rows)
	}
	slotRow := func(enabled bool) string { return fmt.Sprintf(`{"enabled": %t, "next_slot": %q}`, enabled, next) }

	one := flow("w", "one", schedule("s", yearly, ""), webhook("h", "POST", "/h", ""), webhook("gone", "GET", "/g", ""), schedule("turns", yearly, ""))
	saved(one, `workflow.created {"workflow_id": "w"}`, created(one, 1), activated(1, "null"),
		trigger("added", "gone", "webhook", `"after": {"enabled": true, "method": "GET", "path": "/g"}`),
		trigger("added", "h", "webhook", `"after": {"enabled": true, "method": "POST", "path": "/h"}`),
		trigger("added", "s", "schedule", `"after": `+slotRow(true)),
		trigger("added", "turns", "schedule", `"after": `+slotRow(true)))
	saved(one)

	two := flow("w", "two", schedule("s", yearly, `, "enabled": false`), webhook("h", "PUT", "/h", ""), webhook("turns", "POST", "/t", ""), schedule("new", yearly, ""))
	saved(two, created(two, 2), activated(2, "1"),
		trigger("removed", "gone", "webhook", `"before": {"enabled": true, "method": "GET", "path": "/g"}`),
		trigger("removed", "turns", "schedule", `"before": `+slotRow(true)),
		trigger("changed", "h", "webhook", `"before": {"enabled": true, "method": "POST", "path": "/h"}, "after": {"enabled": true, "method": "PUT", "path": "/h"}`),
		trigger("changed", "s", "schedule", `"before": `+slotRow(true)+`, "after": `+slotRow(false)),
		trigger("added", "new", "schedule", `"after": `+slotRow(true)),
		trigger("added", "turns", "webhook", `"after": {"enabled": true, "method": "POST", "path": "/t"}`))

	// Triggers that do not change have no events, nor does what the row does not hold.
	three := strings.Replace(two, `"name": "two"`, `"name": "three"`, 1)
	three = strings.Replace(three, `"path": "/t"`, `"path": "/t", "respond": "wait"`, 1)
	saved(three, created(three, 3), activated(3, "2"))
	saved(strings.Replace(three, `"steps"`, `"ui": {"x": 1}, "steps"`, 1))
	saved(two, activated(2, "3"))
}

// broken gives an error after the statement with the number at, though it has run.
type broken struct {
	*pgx.Conn
	at, ran int
	err     error
}

func (b *broken) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	tx, err := b.Conn.BeginTx(ctx, o)
	return &brokenTx{tx, b}, err
}

type brokenTx struct {
	pgx.Tx
	b *broken
}

func (t *brokenTx) breaks() bool {
	t.b.ran++
	return t.b.ran == t.b.at
}

func (t *brokenTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := t.Tx.Exec(ctx, sql, args...)
	if err == nil && t.breaks() {
		err = t.b.err
	}
	return tag, err
}

func (t *brokenTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	rows, err := t.Tx.Query(ctx, sql, args...)
	if err == nil && t.breaks() {
		rows.Close()
		err = t.b.err
	}
	return rows, err
}

func (t *brokenTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	row := t.Tx.QueryRow(ctx, sql, args...)
	if t.breaks() {
		row.Scan() // ends the query
		return brokenRow{t.b.err}
	}
	return row
}

type brokenRow struct{ err error }

func (r brokenRow) Scan(...any) error { return r.err }

func TestFailureStoresNothing(t *testing.T) {
	e := setup(t)
	withUI := func(doc string) string { return strings.Replace(doc, `"steps"`, `"ui": {"x": 1}, "steps"`, 1) }
	docs := []string{
		withUI(flow("w", "one", schedule("s", "0 2 * * *", ""), webhook("h", "POST", "/h", ""), webhook("gone", "GET", "/g", ""))),
		withUI(flow("w", "two", schedule("s", "0 3 * * *", ""), webhook("h", "PUT", "/h", ""), schedule("new", "0 2 * * *", ""))),
	}
	for i, doc := range docs {
		before := e.everything()
		boom := errors.New("boom")
		at := 1
		for ; ; at++ {
			b := &broken{Conn: e.conn, at: at, err: boom}
			_, err := e.trySave(b, doc)
			if err == nil {
				break
			}
			if !errors.Is(err, boom) {
				t.Fatalf("statement %d: %v", at, err)
			}
			if got := e.everything(); !slices.Equal(got, before) {
				t.Fatalf("a failure after statement %d left something behind:\n%s", at, strings.Join(got, "\n"))
			}
		}
		t.Logf("save %d has %d statements", i+1, at-1)
		if at < 14 {
			t.Errorf("only %d statements were tried", at-1)
		}
		if slices.Equal(e.everything(), before) {
			t.Error("the save that did not fail stored nothing")
		}
	}
}

// failsTimes gives a deadlock in the first transactions.
type failsTimes struct {
	*pgx.Conn
	left, begun int
}

func (f *failsTimes) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	f.begun++
	b := &broken{Conn: f.Conn, err: &pgconn.PgError{Code: "40P01"}}
	if f.left > 0 {
		f.left--
		b.at = 6
	}
	return b.BeginTx(ctx, o)
}

func TestDeadlockIsRunAgain(t *testing.T) {
	e := setup(t)
	doc := flow("w", "x", schedule("s", yearly, ""))
	db := &failsTimes{Conn: e.conn, left: 4}
	_, err := e.trySave(db, doc)
	if pg, ok := errors.AsType[*pgconn.PgError](err); !ok || pg.Code != "40P01" || db.begun != 4 {
		t.Errorf("four deadlocks: %v after %d transactions", err, db.begun)
	}
	e.equal("nothing is stored", e.everything(), []string{})
	db = &failsTimes{Conn: e.conn, left: 3}
	r, err := e.trySave(db, doc)
	if err != nil || r.Version != 1 || db.begun != 4 {
		t.Errorf("three deadlocks: %+v, %v after %d transactions", r, err, db.begun)
	}
	e.equal("one try's events", len(e.events(0)), 4)
}

// A real deadlock: the clock holds a due trigger and wants the workflow. Whichever side
// Postgres stops, the save succeeds.
func TestSaveMeetsTheClock(t *testing.T) {
	e := setup(t)
	e.save(flow("w", "one", schedule("s", "0 2 * * *", "")))
	clock, err := testdb.Engine(t, e.cfg).Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clock.Exec(t.Context(), `SELECT 1 FROM trigger_state FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	saver := testdb.Engine(t, e.cfg)
	saved := make(chan error, 1)
	go func() {
		_, err := e.trySave(saver, flow("w", "two", schedule("s", "0 3 * * *", "")))
		saved <- err
	}()
	time.Sleep(300 * time.Millisecond) // until the save waits for the trigger
	_, clockErr := clock.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('workflow:w', 0))`)
	if clockErr == nil {
		err = clock.Commit(t.Context())
	} else {
		err = clock.Rollback(t.Context())
	}
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-saved:
		if err != nil {
			t.Errorf("the save: %v (the clock: %v)", err, clockErr)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the save is still waiting")
	}
	e.equal("the save took place once", e.lines(`SELECT version::text FROM workflow_versions ORDER BY version`), []string{"1", "2"})
}

// Which slot a schedule gets when another version becomes current.
func TestSlots(t *testing.T) {
	const cron = "0 2 * * *"
	overdue := time.Date(2026, 1, 5, 2, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, before, after string
		kept                bool
		event               bool
	}{
		{"an unrelated change", schedule("s", cron, ""), schedule("s", cron, ""), true, false},
		{"another catch_up", schedule("s", cron, ""), schedule("s", cron, `, "catch_up": 3`), true, false},
		{"the default time zone in words", schedule("s", cron, ""), schedule("s", cron, `, "timezone": "UTC", "enabled": true`), true, false},
		{"another cron", schedule("s", cron, ""), schedule("s", "0 3 * * *", ""), false, true},
		{"another time zone", schedule("s", cron, ""), schedule("s", cron, `, "timezone": "Europe/Berlin"`), false, true},
		{"switched off", schedule("s", cron, ""), schedule("s", cron, `, "enabled": false`), false, true},
		{"switched on", schedule("s", cron, `, "enabled": false`), schedule("s", cron, ""), false, true},
		{"off before and after", schedule("s", cron, `, "enabled": false`), schedule("s", cron, `, "enabled": false`), true, false},
		{"off, with another cron", schedule("s", cron, `, "enabled": false`), schedule("s", "0 3 * * *", `, "enabled": false`), false, true},
		{"off, with another time zone", schedule("s", cron, `, "enabled": false`), schedule("s", cron, `, "enabled": false, "timezone": "Europe/Berlin"`), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			e.save(flow("w", "one", tc.before))
			e.exec(`UPDATE trigger_state SET next_fire_at = $1, last_fire_at = $1::timestamptz - interval '1 day'`, overdue)
			row := func() []string { return e.lines(`SELECT xmin || ' ' || to_jsonb(t)::text FROM trigger_state t`) }
			before, last := row(), e.lastEvent()
			e.save(flow("w", "two", tc.after))
			var events []string
			for _, line := range e.events(last) {
				if strings.HasPrefix(line, "trigger.") {
					events = append(events, line)
				}
			}
			if tc.kept {
				// The same xmin: the row was not even written again.
				e.equal("the row", row(), before)
			} else if next := e.slot("s"); !next.After(time.Now().Add(-time.Minute)) || next.After(time.Now().Add(25*time.Hour)) {
				t.Errorf("the slot is %v", next)
			}
			if tc.event != (len(events) == 1) || tc.event && !(strings.HasPrefix(events[0], "trigger.changed") && strings.Contains(events[0], `"next_slot": "2026-01-05T02:00:00Z"`)) {
				t.Errorf("trigger events: %v", events)
			}
		})
	}
}

func TestTakenRoute(t *testing.T) {
	e := setup(t)
	e.save(flow("other", "x", webhook("alert", "POST", "/hooks/disk-alert", `, "enabled": false`)))
	before := e.everything()
	_, err := e.trySave(e.conn, flow("w", "x", webhook("free", "POST", "/free", ""), webhook("disk_alert", "POST", "/hooks/disk-alert", "")))
	problems, ok := errors.AsType[definition.Problems](err)
	if want := "trigger disk_alert: route: path: POST /hooks/disk-alert is used by trigger alert of workflow other"; !ok || problems.Error() != want {
		t.Errorf("got  %v\nwant %s", err, want)
	}
	e.equal("nothing is stored", e.everything(), before)
}

func TestRoutesAreSwapped(t *testing.T) {
	e := setup(t)
	routes := func() []string {
		return e.lines(`SELECT trigger_id || ' ' || webhook_path FROM trigger_state ORDER BY trigger_id`)
	}
	e.save(flow("w", "one", webhook("a", "POST", "/1", ""), webhook("b", "POST", "/2", "")))
	e.save(flow("w", "two", webhook("a", "POST", "/2", ""), webhook("b", "POST", "/1", "")))
	e.equal("routes", routes(), []string{"a /2", "b /1"})
	e.save(flow("w", "three", webhook("c", "POST", "/2", "")))
	e.equal("a route given up by a trigger that goes", routes(), []string{"c /2"})
}

// Two people save the same new definition at the same moment.
func TestSavesTakeTurns(t *testing.T) {
	e := setup(t)
	const savers = 8
	errs := make(chan error, savers)
	for range savers {
		conn := testdb.Engine(t, e.cfg)
		go func() {
			_, err := e.trySave(conn, flow("w", "x", schedule("s", yearly, ""), webhook("h", "POST", "/h", "")))
			errs <- err
		}()
	}
	for range savers {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	e.equal("versions", e.lines(`SELECT version::text FROM workflow_versions`), []string{"1"})
	e.equal("events", len(e.events(0)), 5)
}

// A definition that is wrong never reaches the database.
func TestWrongDefinitionIsRefused(t *testing.T) {
	e := setup(t)
	_, err := e.trySave(e.conn, flow("w", "x", schedule("s", "0 0 30 2 */2", "")))
	if _, ok := errors.AsType[definition.Problems](err); !ok {
		t.Errorf("got %v", err)
	}
	e.equal("rows", e.everything(), []string{})
}

// An engine that was off for months has no partition for this month.
func TestPrepareMakesPartitions(t *testing.T) {
	e := setup(t)
	owner := testdb.Owner(t, e.cfg)
	for _, name := range e.lines(`SELECT inhrelid::regclass::text FROM pg_inherits WHERE inhparent = 'events'::regclass`) {
		if _, err := owner.Exec(t.Context(), "DROP TABLE "+name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.trySave(e.conn, flow("w", "x")); err == nil {
		t.Error("saved with no partition for the event")
	}
	e.equal("nothing is stored", e.lines(`SELECT id FROM workflows`), []string{})
	if err := save.Prepare(t.Context(), e.conn); err != nil {
		t.Fatal(err)
	}
	e.save(flow("w", "x"))
}

// freesRoute deletes every webhook of the workflow other just before the save asks who
// has the route it wants.
type freesRoute struct {
	*pgx.Conn
	free  func()
	begun int
}

func (f *freesRoute) BeginTx(ctx context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	f.begun++
	tx, err := f.Conn.BeginTx(ctx, o)
	return &freesRouteTx{tx, f}, err
}

type freesRouteTx struct {
	pgx.Tx
	f *freesRoute
}

func (t *freesRouteTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "name: FindWebhook ") {
		t.f.free()
	}
	return t.Tx.QueryRow(ctx, sql, args...)
}

// A route that was taken and is free a moment later is asked for again.
func TestRouteFreedDuringTheSave(t *testing.T) {
	e := setup(t)
	e.save(flow("other", "x", webhook("theirs", "POST", "/h", "")))
	second := testdb.Engine(t, e.cfg)
	db := &freesRoute{Conn: second, free: func() { e.exec(`DELETE FROM trigger_state WHERE workflow_id = 'other'`) }}
	if _, err := e.trySave(db, flow("w", "x", webhook("mine", "POST", "/h", ""))); err != nil || db.begun != 2 {
		t.Errorf("%v after %d transactions", err, db.begun)
	}
	e.equal("who has the route", e.lines(`SELECT trigger_id FROM trigger_state`), []string{"mine"})
}
