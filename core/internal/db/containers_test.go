package db_test

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5/pgtype"
)

// The test plan of docs/design/m4-containers.patch: what the statements for containers and
// timers guarantee. The numbers are those of the plan. Its part on DueTimers is in
// TestTimers, and the rest of that on ExpireOverdueSteps in TestOverdue.

// container stores a container that waits for its scopes.
func (e *env) container(s scope, key, of string, options ...stepOption) pgtype.UUID {
	id := e.step(e.q, s, key, append([]stepOption{kind(of), pending}, options...)...)
	must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: id}))
	return id
}

func (e *env) sleep(id pgtype.UUID, until string) {
	must(e.q.StartTimer(e.ctx, db.StartTimerParams{ID: id, RunAt: at(val[time.Time](e, e.conn, `SELECT now() + $1::text::interval`, until))}))
}

func (e *env) finishScope(s scope, status, output string) {
	p := db.FinishScopeParams{ID: s.id, Status: status}
	if output != "" {
		p.Output = []byte(output)
	}
	must(e.q.FinishScope(e.ctx, p))
}

func TestStartContainer(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		each := e.step(e.q, r.top, "each", kind("foreach"), pending)
		got := must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: each, ExpectedChildren: count(3), Column3: []byte(`{"items": [1, 2, 3]}`)}))
		e.check("1: it returns the counters", got == db.StartContainerRow{ID: each, ExpectedChildren: count(3)}, got)
		must(e.q.ChildFinished(e.ctx, db.ChildFinishedParams{ID: each}))

		again := func(q *db.Queries) *db.StartContainerRow {
			return maybe(q.StartContainer(e.ctx, db.StartContainerParams{ID: each, Column3: []byte(`{"items": "others"}`)}))
		}
		e.sleep(each, "1 hour")
		e.check("2: before the timer is due it gives no row", again(e.q) == nil && e.waitsFor(each) == "waiting:timer")

		e.exec(e.conn, `UPDATE steps SET run_at = now() WHERE id = $1`, each)
		c1, _ := e.engine()
		_, other := e.engine()
		tx, q := e.begin(c1)
		first := again(q)
		second := start(func() (*db.StartContainerRow, error) { return again(other), nil })
		waited := waiting(second)
		done(tx.Commit(e.ctx))
		e.check("3: after a timer it keeps the number of scopes and the input", first != nil &&
			*first == db.StartContainerRow{ID: each, ExpectedChildren: count(3), DoneChildren: 1} && e.waitsFor(each) == "waiting:children" &&
			sameJSON(val[[]byte](e, e.conn, `SELECT input FROM steps WHERE id = $1`, each), `{"items": [1, 2, 3]}`), first)
		late := must(finish(second))
		e.check("4: a second clock gets no row", waited && late == nil, waited, late)
	})
}

func TestReadItem(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		each := e.step(e.q, r.top, "each", kind("foreach"), pending)
		items := []string{`"a"`, `1.50`, `{"b": [true]}`, `null`, `9007199254740993`}
		must(e.q.StartContainer(e.ctx, db.StartContainerParams{ID: each, ExpectedChildren: count(5), Column3: []byte(`{"items": [` + strings.Join(items, ", ") + `]}`)}))
		var got []string
		for i := range items {
			got = append(got, string(must(e.q.ReadItem(e.ctx, db.ReadItemParams{ID: each, Column2: int32(i)}))))
		}
		e.check("1: an item of any type, with its digits as they were", slices.Equal(got, items), got)
		e.check("2: an item that is null gives null, and not nothing", got[3] == "null" &&
			must(e.q.ReadItem(e.ctx, db.ReadItemParams{ID: each, Column2: 5})) == nil, got[3])
	})
}

func TestEnclosingScopes(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		each := e.container(r.top, "each", "foreach")
		item := e.scope(e.q, r, each, "each[1]", []byte(`{"disk": "sda", "index": 1}`))
		e.scope(e.q, r, each, "each[0]", []byte(`{"disk": "sdb", "index": 0}`))
		choice := e.container(item, "choice", "switch", path("each[1]/choice"))
		branch := e.scope(e.q, r, choice, "each[1]/choice/yes", nil)
		loop := e.container(branch, "again", "loop", path("each[1]/choice/yes/again"))
		round := e.scope(e.q, r, loop, "each[1]/choice/yes/again[4]", []byte(`{"loop": {"iteration": 4}}`))
		e.finishScope(branch, "failed", "")

		got := must(e.q.EnclosingScopes(e.ctx, round.id))
		want := []db.EnclosingScopesRow{
			{ID: round.id, ParentStepID: loop, Path: "each[1]/choice/yes/again[4]", Vars: []byte(`{"loop": {"iteration": 4}}`), Status: "running"},
			{ID: branch.id, ParentStepID: choice, Path: "each[1]/choice/yes", Status: "failed"},
			{ID: item.id, ParentStepID: each, Path: "each[1]", Vars: []byte(`{"disk": "sda", "index": 1}`), Status: "running"},
			{ID: r.top.id, Status: "running"},
		}
		e.check("1: from the inside out, each with its vars and the step that opened it", slices.EqualFunc(got, want, func(a, b db.EnclosingScopesRow) bool {
			return a.ID == b.ID && a.ParentStepID == b.ParentStepID && a.Path == b.Path && a.Status == b.Status &&
				(a.Vars == nil && b.Vars == nil || sameJSON(a.Vars, string(b.Vars)))
		}), got)
		top := must(e.q.EnclosingScopes(e.ctx, r.top.id))
		e.check("2: the top scope alone", len(top) == 1 && top[0].ID == r.top.id && !top[0].ParentStepID.Valid, top)
	})
}

func TestReadResults(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		e.step(e.q, r.top, "x")
		e.complete(e.claim("w"), "w", `{"n": 1}`)
		e.step(e.q, r.top, "other")
		e.complete(e.claim("w"), "w", `{"n": 2}`)
		each := e.container(r.top, "each", "foreach")
		item, beside := e.scope(e.q, r, each, "each[0]", nil), e.scope(e.q, r, each, "each[1]", nil)
		e.step(e.q, item, "x", path("each[0]/x"), pending)
		e.step(e.q, beside, "x", path("each[1]/x"), pending)
		e.step(e.q, item, "bad", path("each[0]/bad"))
		e.fail(e.claim("w"), "w", `{"code": "busy"}`, false, 0)

		read := func(names ...string) []string {
			var got []string
			for _, x := range must(e.q.ReadResults(e.ctx, db.ReadResultsParams{Column1: []pgtype.UUID{item.id, r.top.id}, Column2: names})) {
				at := map[pgtype.UUID]string{item.id: "item", r.top.id: "top"}[x.ScopeID]
				got = append(got, fmt.Sprintf("%s %s %s %s %s", at, x.StepKey, x.Status, x.Output, x.Error))
			}
			slices.Sort(got)
			return got
		}
		got := read("x")
		e.check("1: a name in two of the scopes gives both rows, also for a step that has not ended",
			slices.Equal(got, []string{"item x pending  ", `top x success {"n": 1} `}), got)
		got = read("nope", "bad")
		e.check("a name in none gives no row, and an error comes with its step", slices.Equal(got, []string{`item bad failed  {"code": "busy"}`}), got)
	})
}

// nested is what the tests about closing look at: containers side by side and inside each
// other, with a step in every state in each of them.
type nested struct {
	r, other   *run
	each       pgtype.UUID
	steps      map[string]pgtype.UUID // by path; those of the other run begin with "other:"
	open       []string               // the scopes inside each that have not ended
	openBeside []string               // and those outside it
}

func (e *env) nest() nested {
	n := nested{r: e.run(), other: e.run(), steps: map[string]pgtype.UUID{}}
	add := func(prefix string, s scope, inside, key string, options ...stepOption) pgtype.UUID {
		id := e.step(e.q, s, key, append([]stepOption{path(inside + key)}, options...)...)
		n.steps[prefix+inside+key] = id
		return id
	}
	fill := func(prefix string, s scope, inside string) {
		add(prefix, s, inside, "running")
		e.claim("w")
		add(prefix, s, inside, "again", rerunSafe, attempts(3))
		e.fail(e.claim("w"), "w", `{"code": "busy", "message": "no", "retryable": true}`, true, time.Hour)
		add(prefix, s, inside, "done")
		e.complete(e.claim("w"), "w", `{}`)
		add(prefix, s, inside, "pending", pending)
		e.sleep(add(prefix, s, inside, "timer", kind("wait"), pending), "1 hour")
		// Nobody may claim this one, so it comes last and far down the queue.
		add(prefix, s, inside, "queued", priority(1))
		e.exec(e.conn, `UPDATE steps SET run_at = now() + interval '1 hour' WHERE id = $1`, n.steps[prefix+inside+"queued"])
	}
	container := func(prefix string, s scope, inside, key, of string) pgtype.UUID {
		id := e.container(s, key, of, path(inside+key))
		n.steps[prefix+inside+key] = id
		return id
	}
	n.each = container("", n.r.top, "", "each", "foreach")
	item := e.scope(e.q, n.r, n.each, "each[0]", nil)
	fill("", item, "each[0]/")
	choice := container("", item, "each[0]/", "choice", "switch")
	branch := e.scope(e.q, n.r, choice, "each[0]/choice/yes", nil)
	fill("", branch, "each[0]/choice/yes/")
	e.finishScope(e.scope(e.q, n.r, n.each, "each[1]", nil), "success", "")
	each2 := container("", n.r.top, "", "each2", "foreach")
	fill("", e.scope(e.q, n.r, each2, "each2[0]", nil), "each2[0]/")
	fill("", n.r.top, "")
	otherEach := container("other:", n.other.top, "", "each", "foreach")
	fill("other:", e.scope(e.q, n.other, otherEach, "each[0]", nil), "each[0]/")
	n.open = []string{"each[0]", "each[0]/choice/yes"}
	n.openBeside = []string{"", "each2[0]"}
	return n
}

func TestListRunningInside(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		n := e.nest()
		running := func(begin string) []string {
			got := must(e.q.ListRunningInside(e.ctx, db.ListRunningInsideParams{RunID: n.r.id, StartsWith: begin}))
			slices.Sort(got)
			return got
		}
		got := running("each[")
		e.check("1: a running step at any depth, and none of a container beside it, or of one whose name begins the same",
			slices.Equal(got, []string{"each[0]/choice/yes/running", "each[0]/running"}), got)
		got = running("")
		e.check("an empty text gives those of the whole run, and no other",
			slices.Equal(got, []string{"each2[0]/running", "each[0]/choice/yes/running", "each[0]/running", "running"}), got)
		got = running("each[0]/choice/")
		e.check("those of a switch", slices.Equal(got, []string{"each[0]/choice/yes/running"}), got)
	})
}

func TestStopStepsInside(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		n := e.nest()
		before := map[string]string{}
		for path, id := range n.steps {
			before[path] = e.waitsFor(id)
		}
		stop := func() []db.StopStepsInsideRow {
			rows := must(e.q.StopStepsInside(e.ctx, db.StopStepsInsideParams{RunID: n.r.id, StartsWith: "each["}))
			slices.SortFunc(rows, func(a, b db.StopStepsInsideRow) int { return cmp.Compare(a.Path, b.Path) })
			return rows
		}
		var got, want []string
		for _, s := range stop() {
			got = append(got, fmt.Sprintf("%s %s %d %s", s.Path, s.Status, s.Attempt, errorCode(s.Error)))
			if s.ID != n.steps[s.Path] {
				t.Errorf("%s has the id of another step", s.Path)
			}
		}
		for _, inside := range []string{"each[0]/", "each[0]/choice/yes/"} {
			want = append(want, inside+"again failed 1 busy", inside+"pending skipped 0 ", inside+"queued skipped 0 ", inside+"timer canceled 0 ")
		}
		want = append(want, "each[0]/choice canceled 0 ")
		slices.Sort(want)
		slices.Sort(got)
		e.check("1: at any depth, what never ran is skipped, what waited for another attempt has failed with its error, and a timer and a container are canceled",
			slices.Equal(got, want), got)
		over := val[bool](e, e.conn, `SELECT bool_and(finished_at IS NOT NULL AND waiting_for IS NULL AND timeout_at IS NULL) FROM steps
			WHERE run_id = $1 AND starts_with(path, 'each[') AND status <> 'running'`, n.r.id)
		e.check("and all of them have ended", over && e.stepError(n.steps["each[0]/again"]) == "busy")

		changed := []string{}
		for path, id := range n.steps {
			if e.waitsFor(id) != before[path] && !slices.ContainsFunc(want, func(w string) bool { return strings.HasPrefix(w, path+" ") }) {
				changed = append(changed, path)
			}
		}
		e.check("2: a running step, the container itself, one whose name begins the same and another run are left alone",
			len(changed) == 0 && e.waitsFor(n.each) == "waiting:children" && e.stepStatus(n.steps["each[0]/running"]) == "running", changed)
		e.check("3: a second time gives no rows", len(stop()) == 0)
	})
}

func TestCloseScopesInside(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		n := e.nest()
		shut := func() []string {
			var paths []string
			for _, s := range must(e.q.CloseScopesInside(e.ctx, db.CloseScopesInsideParams{RunID: n.r.id, StartsWith: "each["})) {
				paths = append(paths, s.Path)
			}
			slices.Sort(paths)
			return paths
		}
		first, second := shut(), shut()
		open := func(r *run) []string {
			return val[[]string](e, e.conn, `SELECT array_agg(path ORDER BY path) FROM scopes WHERE run_id = $1 AND status = 'running'`, r.id)
		}
		status := func(path string) string {
			return val[string](e, e.conn, `SELECT status || (finished_at IS NOT NULL) FROM scopes WHERE run_id = $1 AND path = $2`, n.r.id, path)
		}
		e.check("1: the open scopes below, and no others", slices.Equal(first, n.open) && second == nil && slices.Equal(open(n.r), n.openBeside) &&
			slices.Equal(open(n.other), []string{"", "each[0]"}) && status("each[0]/choice/yes") == "canceledtrue" && status("each[1]") == "successtrue", first, second)
	})
}

func TestForeachOutput(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		output := func(each pgtype.UUID, most int64) db.ForeachOutputRow {
			return must(e.q.ForeachOutput(e.ctx, db.ForeachOutputParams{ParentStepID: each, Column2: most}))
		}
		none := output(e.container(r.top, "none", "foreach"), 0)
		e.check("1: no items give an empty list", none.Bytes == 0 && string(none.Output) == "[]", none)

		each := e.container(r.top, "each", "foreach")
		var want []string
		var size int64
		for i := range 12 {
			n := i * 5 % 12 // not in the order of the items
			item := e.scope(e.q, r, each, fmt.Sprintf("each[%d]", n), fmt.Appendf(nil, `{"index": %d}`, n))
			if n == 7 {
				e.finishScope(item, "failed", "")
				continue
			}
			e.finishScope(item, "success", fmt.Sprintf(`{"n": %d}`, n))
			size += int64(len(fmt.Sprintf(`{"n": %d}`, n)))
		}
		for n := range 12 {
			if n == 7 {
				want = append(want, "null")
				continue
			}
			want = append(want, fmt.Sprintf(`{"n": %d}`, n))
		}
		list := "[" + strings.Join(want, ", ") + "]"
		all := output(each, size)
		e.check("2: in the order of their numbers, with null for one that has no output", string(all.Output) == list, string(all.Output))
		over := output(each, size-1)
		e.check("3: one byte over the limit gives the size and no output, and exactly at the limit the output",
			over.Bytes == size && over.Output == nil && all.Bytes == size && all.Output != nil, over, all.Bytes, size)
	})
}

func TestFailuresInScope(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		var steps []pgtype.UUID
		for i := range 8 {
			steps = append(steps, e.step(e.q, r.top, fmt.Sprintf("s%d", i), pending))
		}
		item := e.scope(e.q, r, e.container(r.top, "each", "foreach"), "each[0]", nil)
		inside := e.step(e.q, item, "a", path("each[0]/a"), pending)
		event := func(kind string, s scope, step pgtype.UUID) {
			done(e.q.AppendEvent(e.ctx, db.AppendEventParams{Type: kind, RunID: r.id, ScopeID: s.id, StepID: step, ActorType: "engine", Data: []byte(`{}`)}))
		}
		event("step.requeued", r.top, steps[0])
		event("step.failed", item, inside)
		var want []pgtype.UUID
		for _, i := range []int{5, 2, 7, 1, 3, 6} {
			event("step.failed", r.top, steps[i])
			want = append(want, steps[i])
		}
		got := must(e.q.FailuresInScope(e.ctx, db.FailuresInScopeParams{RunID: r.id, ScopeID: r.top.id}))
		e.check("1: in the order of the log and not of the steps, and of this scope only", slices.Equal(got, want), got)
	})
}

func TestOverdueContainers(t *testing.T) {
	t.Parallel()
	scenario(t, func(e *env) {
		r := e.run()
		overdue := func() []string {
			var got []string
			for _, x := range must(e.q.OverdueContainers(e.ctx, 50)) {
				if x.RunID != r.id || x.ScopeID != r.top.id {
					t.Errorf("%+v", x)
				}
				got = append(got, x.Path+" "+x.WaitingFor.String)
			}
			return got
		}
		s := e.step(e.q, r.top, "slow", limit(time.Minute))
		e.claim("w")
		each := e.container(r.top, "each", "foreach", limit(time.Minute))
		loop := e.container(r.top, "loop", "loop", limit(time.Minute))
		e.container(r.top, "free", "loop")
		e.sleep(loop, "1 hour")
		early := overdue()
		// now() stays the same in a transaction, so this is the very moment of the limit.
		tx, q := e.begin(e.conn)
		e.exec(tx, `UPDATE steps SET timeout_at = now() WHERE id = ANY($1::uuid[])`, []pgtype.UUID{s, each})
		now := must(q.OverdueContainers(e.ctx, 50))
		done(tx.Commit(e.ctx))
		e.check("1: at once when the limit is reached, and no running step", early == nil && len(now) == 1 && now[0].ID == each, early, now)
		e.exec(e.conn, `UPDATE steps SET timeout_at = now() - interval '1 minute' WHERE id = $1`, loop)
		got := overdue()
		e.check("2: also a container that waits for a timer, the most overdue first", slices.Equal(got, []string{"loop timer", "each children"}), got)
		late := must(e.q.ExpireOverdueSteps(e.ctx, span(0)))
		e.check("ExpireOverdueSteps 1: it leaves an overdue container alone", len(late) == 1 && late[0].ID == s && len(overdue()) == 2, late)
	})
}
