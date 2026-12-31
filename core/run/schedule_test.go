package run

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/cron"
	"github.com/PixlHead/patchbay/core/testdb"
)

// schedule is a trigger with the id s.
func schedule(line string, more ...string) string {
	return `"triggers": [` + strings.Join(append([]string{`{"id": "s", "type": "schedule", "cron": "` + line + `"`}, more...), ", ") + `}], `
}

// hourly is a line whose last slot was half an hour ago, and that slot.
func hourly() (line string, last time.Time) {
	last = time.Now().UTC().Truncate(time.Minute).Add(-30 * time.Minute)
	return fmt.Sprintf("%d * * * *", last.Minute()), last
}

// dueAt makes this the next slot of the only schedule.
func (v *env) dueAt(slot time.Time) {
	v.t.Helper()
	_, err := v.conn.Exec(v.t.Context(), `UPDATE trigger_state SET next_fire_at = $1`, slot)
	v.ok(err)
}

// tick does once what the upkeep does for the schedules, and returns how many transactions did something.
func (v *env) tick(usual definition.CatchUp) (fired int) {
	v.t.Helper()
	list, err := ListSchedules(v.t.Context(), v.conn, 100)
	v.ok(err)
	for _, d := range list {
		did, err := v.e.Fire(v.t.Context(), v.conn, d, usual)
		v.ok(err)
		if did {
			fired++
		}
	}
	return fired
}

func (v *env) catchUp(usual definition.CatchUp) (transactions int) {
	v.t.Helper()
	for v.tick(usual) > 0 {
		transactions++
	}
	return transactions
}

const utc = `to_char(%s AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI')`

// slots returns the slots that have a run, in the order in which the runs were made.
func (v *env) slots() string {
	v.t.Helper()
	return v.one(`SELECT coalesce(string_agg(` + fmt.Sprintf(utc, "scheduled_for") + `, ', ' ORDER BY id), '') FROM runs WHERE trigger_id = 's'`)
}

// skipped returns the slots that the log names, with the reason.
func (v *env) skipped(reason string) []string {
	v.t.Helper()
	rows, err := v.conn.Query(v.t.Context(), `SELECT data FROM events WHERE type = 'trigger.slots_skipped' ORDER BY id`)
	v.ok(err)
	defer rows.Close()
	var list []string
	for rows.Next() {
		var b []byte
		v.ok(rows.Scan(&b))
		var d struct {
			Workflow string   `json:"workflow_id"`
			Trigger  string   `json:"trigger_id"`
			Reason   string   `json:"reason"`
			Count    int      `json:"count"`
			Slots    []string `json:"slots"`
		}
		v.ok(json.Unmarshal(b, &d))
		if d.Workflow != "flow" || d.Trigger != "s" || d.Count != len(d.Slots) || d.Count > mostSkipped {
			v.t.Errorf("an event about %s/%s has %d slots and the count %d", d.Workflow, d.Trigger, len(d.Slots), d.Count)
		}
		if d.Reason == reason {
			list = append(list, d.Slots...)
		}
	}
	v.ok(rows.Err())
	return list
}

func names(slots []time.Time, layout string) []string {
	list := make([]string, len(slots))
	for i, s := range slots {
		list[i] = s.UTC().Format(layout)
	}
	return list
}

const byMinute = "2006-01-02 15:04"

// M5, "Done when": after 30 missed slots, 10, 1, none and unlimited start 10, 1, 0 and 30 runs,
// and the log names the others. Without catch_up, the engine's own setting counts.
func TestCatchUp(t *testing.T) {
	for name, tc := range map[string]struct {
		catchUp string
		usual   definition.CatchUp
		want    int
	}{
		"10":                         {`"catch_up": 10`, definition.CatchUp{Max: 3}, 10},
		"1":                          {`"catch_up": 1`, definition.CatchUp{Max: 3}, 1},
		"none":                       {`"catch_up": "none"`, definition.CatchUp{Max: 3}, 0},
		"unlimited":                  {`"catch_up": "unlimited"`, definition.CatchUp{Max: 3}, 30},
		"more than there are":        {`"catch_up": 31`, definition.CatchUp{Max: 3}, 30},
		"the engine's default":       {`"timezone": "UTC"`, definition.DefaultCatchUp, 10},
		"another number":             {`"timezone": "UTC"`, definition.CatchUp{Max: 3}, 3},
		"none, for the engine":       {`"timezone": "UTC"`, definition.CatchUp{}, 0},
		"unlimited, for the engine":  {`"timezone": "UTC"`, definition.CatchUp{Unlimited: true}, 30},
		"as many as there are, or N": {`"catch_up": 30`, definition.CatchUp{}, 30},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t)
			line, last := hourly()
			v.save("flow", schedule(line, tc.catchUp)+steps(node("a", "")))
			var all []time.Time
			for i := range 30 {
				all = append(all, last.Add(time.Duration(i-29)*time.Hour))
			}
			v.dueAt(all[0])
			if n := v.catchUp(tc.usual); n != max(tc.want, 1) {
				t.Errorf("%d transactions for %d runs", n, tc.want)
			}
			// The newest ones, the oldest of them first.
			if got, want := v.slots(), strings.Join(names(all[30-tc.want:], byMinute), ", "); got != want {
				t.Errorf("runs for the slots\n%s, want\n%s", got, want)
			}
			if got, want := v.skipped("catch_up"), names(all[:30-tc.want], time.RFC3339); !slices.Equal(got, want) {
				t.Errorf("skipped\n%v, want\n%v", got, want)
			}
			ran := "null"
			if tc.want > 0 {
				ran = last.Format(byMinute)
			}
			if got, want := v.one(`SELECT `+fmt.Sprintf(utc, "next_fire_at")+` || ', ' || coalesce(`+fmt.Sprintf(utc, "last_fire_at")+`, 'null') FROM trigger_state`),
				last.Add(time.Hour).Format(byMinute)+", "+ran; got != want {
				t.Errorf("the next slot and the last one that ran: %s, want %s", got, want)
			}
		})
	}
}

// none is for slots that were missed, and the clock is always a little late.
func TestCatchUpNoneOnTime(t *testing.T) {
	v := newEnv(t)
	v.save("flow", schedule("* * * * *", `"catch_up": "none"`)+steps(node("a", "")))
	now := time.Now().UTC().Truncate(time.Minute)
	v.dueAt(now.Add(-5 * time.Minute))
	v.catchUp(definition.DefaultCatchUp)
	// The minute can change while this runs, and then there is one more.
	if got := v.slots(); !strings.HasPrefix(got, now.Format(byMinute)) && !strings.HasPrefix(got, now.Add(time.Minute).Format(byMinute)) {
		t.Errorf("runs for %s, want the slot of this minute, %s", got, now.Format(byMinute))
	}
	if got := v.skipped("catch_up"); len(got) < 5 || got[0] != now.Add(-5*time.Minute).Format(time.RFC3339) {
		t.Errorf("skipped %v", got)
	}
}

// The plan of a transaction, at moments that a test cannot wait for.
func TestPlanSlots(t *testing.T) {
	at := func(s string) time.Time {
		at, err := time.Parse(byMinute+":05", s)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	day := func(hhmmss string) time.Time { return at("2027-05-05 " + hhmmss) }
	unlimited := definition.CatchUp{Unlimited: true}
	for _, tc := range []struct {
		name, line      string
		next, now       time.Time
		catchUp         definition.CatchUp
		skipped         int
		run, next2, end string // end is the last one skipped
	}{
		{"on time", "* * * * *", day("10:00:00"), day("10:00:01"), definition.CatchUp{Max: 10}, 0, "10:00", "10:01", ""},
		{"on time, none", "* * * * *", day("10:00:00"), day("10:00:01"), definition.CatchUp{}, 0, "10:00", "10:01", ""},
		{"none, almost a minute late", "0 * * * *", day("10:00:00"), day("10:00:59"), definition.CatchUp{}, 0, "10:00", "11:00", ""},
		{"none, a minute late", "0 * * * *", day("10:00:00"), day("10:01:00"), definition.CatchUp{}, 1, "", "11:00", "10:00"},
		{"none, only the newest is on time", "*/5 * * * *", day("10:00:00"), day("10:10:30"), definition.CatchUp{}, 2, "10:10", "10:15", "10:05"},
		{"1, however late", "0 * * * *", day("10:00:00"), day("10:59:00"), definition.CatchUp{Max: 1}, 0, "10:00", "11:00", ""},
		{"1 of 3", "0 * * * *", day("08:00:00"), day("10:59:00"), definition.CatchUp{Max: 1}, 2, "10:00", "11:00", "09:00"},
		{"one more than are run", "* * * * *", day("10:00:00"), day("10:02:30"), definition.CatchUp{Max: 2}, 1, "10:01", "10:02", "10:00"},
		{"as many as are run", "* * * * *", day("10:00:00"), day("10:02:30"), definition.CatchUp{Max: 3}, 0, "10:00", "10:01", ""},
		{"the first of all", "* * * * *", day("08:00:00"), day("10:59:00"), unlimited, 0, "08:00", "08:01", ""},
		{"as many as one transaction skips", "* * * * *", day("00:00:00"), day("16:49:00"), definition.CatchUp{Max: 10}, 1000, "16:40", "16:41", "16:39"},
		{"one more", "* * * * *", day("00:00:00"), day("16:50:00"), definition.CatchUp{Max: 10}, 1000, "", "16:40", "16:39"},
		{"none, more than one transaction skips", "* * * * *", day("00:00:00"), day("20:00:00"), definition.CatchUp{}, 1000, "", "16:40", "16:39"},
		// The rules of the time zone have changed since the slot was stored.
		{"a slot that the line does not have", "0 * * * *", day("10:07:00"), day("10:08:30"), definition.CatchUp{Max: 10}, 0, "10:07", "11:00", ""},
		{"such a slot, skipped", "0 * * * *", day("10:07:00"), day("12:30:00"), definition.CatchUp{Max: 2}, 1, "11:00", "12:00", "10:07"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := planSlots(definition.Trigger{Cron: tc.line, Timezone: "UTC"}, tc.next, tc.now, tc.catchUp)
			if err != nil {
				t.Fatal(err)
			}
			clock := func(at time.Time) string {
				if at.IsZero() {
					return ""
				}
				return at.Format("15:04")
			}
			end := ""
			if len(p.skip) > 0 {
				end = clock(p.skip[len(p.skip)-1])
				if !p.skip[0].Equal(tc.next) {
					t.Errorf("the first one skipped is %v", p.skip[0])
				}
			}
			if len(p.skip) != tc.skipped || end != tc.end || clock(p.run) != tc.run || clock(p.next) != tc.next2 {
				t.Errorf("skips %d up to %s, runs %s and goes on with %s; want %d, %s, %s, %s",
					len(p.skip), end, clock(p.run), clock(p.next), tc.skipped, tc.end, tc.run, tc.next2)
			}
		})
	}
}

// M5, "Done when": a change of the clocks gives the right slots, both ways. The dates are past,
// and the table of docs/design/m1-saving.md has the rules.
func TestSlotsWhenTheClocksChange(t *testing.T) {
	for name, tc := range map[string]struct{ line, from, want string }{
		"forward, a set hour":  {"30 2 28-30 3 *", "2026-03-28 01:30", "2026-03-28 01:30, 2026-03-29 01:00, 2026-03-30 00:30"},
		"forward, every hour":  {"0 * 29 3 *", "2026-03-28 23:00", "2026-03-28 23:00, 2026-03-29 00:00, 2026-03-29 01:00, 2026-03-29 02:00"},
		"backward, a set hour": {"30 2 24-26 10 *", "2026-10-24 00:30", "2026-10-24 00:30, 2026-10-25 00:30, 2026-10-26 01:30"},
		"backward, every hour": {"0 * 25 10 *", "2026-10-24 22:00", "2026-10-24 22:00, 2026-10-24 23:00, 2026-10-25 00:00, 2026-10-25 01:00, 2026-10-25 02:00"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t)
			v.save("flow", schedule(tc.line, `"timezone": "Europe/Berlin"`, `"catch_up": "unlimited"`)+steps(node("a", "")))
			from, err := time.Parse(byMinute, tc.from)
			v.ok(err)
			v.dueAt(from)
			for range strings.Count(tc.want, ",") + 1 {
				v.tick(definition.CatchUp{})
			}
			if got := v.slots(); got != tc.want {
				t.Errorf("runs for\n%s, want\n%s", got, tc.want)
			}
		})
	}
}

// A run of a schedule, from its slot to its end: what is stored, what expressions read and what
// the log says.
func TestRunOfASchedule(t *testing.T) {
	v := newEnv(t)
	line, last := hourly()
	v.save("flow", `"input": {"type": "object", "properties": {"host": {"type": "string"}, "port": {"default": 22}}}, `+schedule(line, `"input": {"host": "a.internal"}`)+
		steps(node("a", `"with": {"type": "${trigger.type}", "id": "${trigger.id}", "slot": "${trigger.scheduled_for}", "input": "${input}"}`)))
	v.dueAt(last)
	if n := v.catchUp(definition.DefaultCatchUp); n != 1 {
		t.Fatalf("%d transactions", n)
	}
	run := v.one(`SELECT id::text FROM runs`)
	slot := last.Format(time.RFC3339)
	if got, want := v.one(`SELECT concat_ws(' ', lane, trigger_id, dedupe_key, (scheduled_for = $1)::text, (started_at > scheduled_for + interval '29 minutes')::text, (started_at = created_at)::text) FROM runs`, last),
		"timed s sched:flow:s:"+slot+" true true true"; got != want {
		t.Errorf("the run: %s, want %s", got, want)
	}
	wantJSON(t, "the input", v.one(`SELECT input::text FROM steps`), `{"with": {"type": "schedule", "id": "s", "slot": "`+slot+`", "input": {"host": "a.internal", "port": 22}}}`)
	if got := v.one(`SELECT lane FROM steps`); got != "timed" {
		t.Errorf("the step is in the lane %s", got)
	}
	h := v.history(run)
	if h[0].ActorType != "trigger" || h[0].ActorID.String != "s" {
		t.Errorf("run.created is by %s %s", h[0].ActorType, h[0].ActorID.String)
	}
	wantJSON(t, "run.created", string(h[0].Data), `{"workflow_id": "flow", "version": 1, "status": "running", "scheduled_for": "`+slot+`"}`)
	v.complete(v.claim("a"), `{}`)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "step.succeeded a", "scope.succeeded", "run.succeeded")

	// For a person's run the same expressions read otherwise.
	person := v.start("flow", `{}`)
	if got := v.one(`SELECT concat_ws(' ', input->'with'->>'type', input->'with'->>'id', input->'with'->>'slot') FROM steps WHERE run_id = $1`, person); got != "manual" {
		t.Errorf("trigger, for a person's run: %q", got)
	}
}

// The limit on runs at once holds for schedules too, and the oldest slot wins.
func TestScheduleWithALimit(t *testing.T) {
	for onLimit, want := range map[string]string{"queue": "running queued queued", "skip": "running skipped skipped", "fail": "running failed failed"} {
		t.Run(onLimit, func(t *testing.T) {
			v := newEnv(t)
			line, last := hourly()
			v.limited("flow", 1, onLimit, schedule(line)+steps(node("a", `"with": {"slot": "${trigger.scheduled_for}", "type": "${trigger.type}"}`)))
			v.dueAt(last.Add(-2 * time.Hour))
			v.catchUp(definition.DefaultCatchUp)
			if got := v.one(`SELECT string_agg(status, ' ' ORDER BY scheduled_for) FROM runs`); got != want {
				t.Errorf("runs: %s, want %s", got, want)
			}
			if onLimit != "queue" {
				return
			}
			for i := range 3 { // one that has waited still knows its slot
				a := v.claim("a")
				want := fmt.Sprintf(`{"with": {"slot": %q, "type": "schedule"}}`, last.Add(time.Duration(i-2)*time.Hour).Format(time.RFC3339))
				wantJSON(t, "the input", v.one(`SELECT input::text FROM steps WHERE id = $1`, a.Step), want)
				v.complete(a, `{}`)
			}
			v.idle()
		})
	}
}

// store makes a definition current that no save would take now. It is as an older build left it.
func (v *env) store(body string) {
	v.t.Helper()
	_, err := v.conn.Exec(v.t.Context(), `WITH v AS (INSERT INTO workflow_versions (workflow_id, version, definition, sha256, node_versions)
		SELECT 'flow', max(version) + 1, $1::jsonb, 'x' || max(version), '{}' FROM workflow_versions WHERE workflow_id = 'flow' RETURNING id)
		UPDATE workflows SET current_version_id = v.id FROM v WHERE workflows.id = 'flow'`, `{"schema_version": "v1alpha1", "id": "flow", `+body+`}`)
	v.ok(err)
}

// A schedule has nobody to answer to. So a slot that cannot start gives a run that has failed, and
// a ping. The slot is handled then.
func TestSlotThatCannotStart(t *testing.T) {
	const needsHost = `"input": {"type": "object", "required": ["host"]}, `
	line, last := hourly()
	for name, tc := range map[string]struct{ body, code, message, input string }{
		"the input does not fit": {needsHost + schedule(line, `"input": {"port": 22}`) + steps(node("a", "")) + onFailure(node("tell", "")),
			"bad_input", `input: schema: "host" is missing`, `{"port": 22}`},
		"it needs a person": {schedule(line) + steps(node("a", `"require_approval": true`)),
			"cannot_start", "a: require_approval: this version of the engine cannot ask for approval", `{}`},
		"this build cannot read it": {schedule(line) + `"steps": 5`, "cannot_start", "version 2 of workflow flow cannot be read by this build of the engine: ", `{}`},
		// It never starts, so it needs no place.
		"with a limit": {`"concurrency": {"limit": 1, "on_limit": "fail"}, ` + needsHost + schedule(line) + steps(node("a", "")), "bad_input", `input: schema: "host" is missing`, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			v := newEnv(t)
			v.save("flow", schedule(line)+steps(node("a", "")))
			v.start("flow", `{}`)
			v.store(tc.body)
			v.dueAt(last.Add(-time.Hour))
			if n := v.catchUp(definition.DefaultCatchUp); n != 2 {
				t.Errorf("%d transactions", n)
			}
			if got, want := v.slots(), last.Add(-time.Hour).Format(byMinute)+", "+last.Format(byMinute); got != want {
				t.Errorf("runs for %s, want %s", got, want)
			}
			run := v.one(`SELECT id::text FROM runs WHERE scheduled_for = $1`, last)
			v.wantEvents(run, "run.created", "run.failed")
			wantJSON(t, "run.failed", string(v.history(run)[1].Data), `{"code": "`+tc.code+`", "failed_step": null}`)
			if got := v.one(`SELECT concat_ws(' ', status, error->>'code', (started_at IS NULL)::text, (finished_at IS NOT NULL)::text) FROM runs WHERE id = $1`, run); got != "failed "+tc.code+" true true" {
				t.Errorf("the run: %s", got)
			}
			if got := v.one(`SELECT error->>'message' FROM runs WHERE id = $1`, run); !strings.HasPrefix(got, tc.message) {
				t.Errorf("it says %q, want %q", got, tc.message)
			}
			wantJSON(t, "the input", v.one(`SELECT input::text FROM runs WHERE id = $1`, run), tc.input)
			if got := v.one(`SELECT count(*)::text FROM notifications WHERE kind = 'run_failed'`); got != "2" {
				t.Errorf("%s pings", got)
			}
			if got := v.one(`SELECT count(*)::text FROM scopes`); got != "1" {
				t.Errorf("%s scopes, want only that of the first run", got)
			}
		})
	}
}

// If even the triggers cannot be read, nobody knows the next slot. It stays for a build that can.
func TestScheduleThatCannotBeRead(t *testing.T) {
	v := newEnv(t)
	line, last := hourly()
	v.save("flow", schedule(line)+steps(node("a", "")))
	v.store(`"triggers": 5, "steps": 5`)
	v.dueAt(last)
	list, err := ListSchedules(t.Context(), v.conn, 10)
	v.ok(err)
	if fired, err := v.e.Fire(t.Context(), v.conn, list[0], definition.DefaultCatchUp); fired || err == nil || !strings.HasPrefix(err.Error(), "version 2 of workflow flow cannot be read") {
		t.Errorf("fired: %v, %v", fired, err)
	}
	if got := v.one(`SELECT (next_fire_at = $1)::text || (SELECT count(*) FROM runs) FROM trigger_state`, last); got != "true0" {
		t.Errorf("the slot is still due, and the number of runs: %s", got)
	}
}

// M5, "Done when": two clocks start one run per slot. Here both have seen the same slot before
// either of them did anything. Then a save, a switch and another slot come in between.
func TestAClockThatIsLate(t *testing.T) {
	v := newEnv(t)
	line, last := hourly()
	flow := func(line string, more ...string) { v.save("flow", schedule(line, more...)+steps(node("a", ""))) }
	flow(line)
	see := func() DueSchedule {
		t.Helper()
		v.dueAt(last)
		list, err := ListSchedules(t.Context(), v.conn, 10)
		v.ok(err)
		if len(list) != 1 {
			t.Fatalf("%d schedules are due", len(list))
		}
		return list[0]
	}
	fire := func(what string, d DueSchedule, want bool) {
		t.Helper()
		if fired, err := v.e.Fire(t.Context(), v.conn, d, definition.DefaultCatchUp); fired != want || err != nil {
			t.Errorf("%s: %v, %v", what, fired, err)
		}
	}
	runs := func(want string) {
		t.Helper()
		if got := v.one(`SELECT count(*)::text FROM runs`); got != want {
			t.Errorf("%s runs, want %s", got, want)
		}
	}
	seen := see()
	fire("the first clock", seen, true)
	fire("the second clock", seen, false)
	runs("1")

	seen = see()
	flow("0 0 1 1 *")
	fire("after a save with another line", seen, false)
	flow(line)
	seen = see()
	v.save("flow", steps(node("a", "")))
	fire("after a save without the trigger", seen, false)
	flow(line)
	seen = see()
	for _, table := range []string{"workflows", "trigger_state"} {
		_, err := v.conn.Exec(t.Context(), `UPDATE `+table+` SET enabled = false`)
		v.ok(err)
		fire(table+" switched off", seen, false)
		_, err = v.conn.Exec(t.Context(), `UPDATE `+table+` SET enabled = true`)
		v.ok(err)
	}
	runs("1")

	// The slot has a run already: as if someone had set the clock back.
	fire("a slot with a run", seen, true)
	runs("1")
	if got := v.skipped("has_run"); !slices.Equal(got, []string{last.Format(time.RFC3339)}) {
		t.Errorf("the log says that these had a run: %v", got)
	}
	if got := v.one(`SELECT (next_fire_at > now())::text FROM trigger_state`); got != "true" {
		t.Error("the slot is still due")
	}
}

// The same when more slots are due, so the schedule still is. What the late clock has planned is
// for a slot that is handled, and would set the schedule back.
func TestAClockThatIsLateForOneOfManySlots(t *testing.T) {
	v := newEnv(t)
	line, last := hourly()
	v.save("flow", schedule(line)+steps(node("a", "")))
	v.dueAt(last.Add(-2 * time.Hour))
	seen, err := ListSchedules(t.Context(), v.conn, 10)
	v.ok(err)
	for i, want := range []bool{true, false} {
		if fired, err := v.e.Fire(t.Context(), v.conn, seen[0], definition.DefaultCatchUp); fired != want || err != nil {
			t.Errorf("clock %d: %v, %v", i+1, fired, err)
		}
	}
	v.tick(definition.DefaultCatchUp)
	if fired, err := v.e.Fire(t.Context(), v.conn, seen[0], definition.DefaultCatchUp); fired || err != nil {
		t.Errorf("a clock that is two slots late: %v, %v", fired, err)
	}
	if got := v.one(`SELECT (next_fire_at = $1)::text FROM trigger_state`, last); got != "true" {
		t.Error("the schedule does not go on with the third slot")
	}
	if got := v.one(`SELECT count(*) || ' ' || (SELECT count(*) FROM events WHERE type = 'trigger.slots_skipped') FROM runs`); got != "2 0" {
		t.Errorf("runs, and events about skipped slots: %s", got)
	}
}

// A save between the check of the input and the transaction: the run has the new version.
func TestASaveWhileAScheduleFires(t *testing.T) {
	v := newEnv(t)
	line, last := hourly()
	flow := func(host string) {
		v.save("flow", schedule(line, `"input": {"host": "`+host+`"}`)+steps(node("a", "")))
	}
	flow("old")
	v.dueAt(last)
	// The clock waits for the workflow, which this transaction holds until the save is done.
	other := testdb.Engine(t, v.cfg)
	tx, err := other.Begin(t.Context())
	v.ok(err)
	_, err = tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtextextended('workflow:flow', 0))`)
	v.ok(err)
	list, err := ListSchedules(t.Context(), v.conn, 10)
	v.ok(err)
	clock, done := testdb.Engine(t, v.cfg), make(chan error, 1)
	go func() {
		_, err := v.e.Fire(t.Context(), clock, list[0], definition.DefaultCatchUp)
		done <- err
	}()
	for v.one(`SELECT count(*)::text FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`) != "1" {
		time.Sleep(time.Millisecond)
	}
	_, err = tx.Exec(t.Context(), `WITH v AS (INSERT INTO workflow_versions (workflow_id, version, definition, sha256, node_versions)
		SELECT workflow_id, 2, jsonb_set(definition, '{triggers,0,input,host}', '"new"'), 'x', '{}' FROM workflow_versions RETURNING id)
		UPDATE workflows SET current_version_id = v.id FROM v`)
	v.ok(err)
	v.ok(tx.Commit(t.Context()))
	v.ok(<-done)
	if got := v.one(`SELECT v.version || ' ' || (r.input->>'host') FROM runs r JOIN workflow_versions v ON v.id = r.version_id`); got != "2 new" {
		t.Errorf("the run has the version and the input %s", got)
	}
}

// A fault in the middle leaves nothing behind, neither a run nor a slot that is lost.
func TestAFaultWhileAScheduleFires(t *testing.T) {
	line, last := hourly()
	for _, table := range []string{"events", "runs", "scopes", "steps", "trigger_state"} {
		t.Run(table, func(t *testing.T) {
			v := newEnv(t)
			v.save("flow", schedule(line, `"catch_up": 1`)+steps(node("a", "")))
			v.dueAt(last.Add(-time.Hour))
			owner := testdb.Owner(t, v.cfg)
			_, err := owner.Exec(t.Context(), `CREATE FUNCTION break() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no such luck'; END $$;
				CREATE TRIGGER break BEFORE INSERT OR UPDATE ON `+table+` FOR EACH ROW EXECUTE FUNCTION break()`)
			v.ok(err)
			before := v.one(`SELECT next_fire_at || ' ' || (SELECT count(*) FROM events) FROM trigger_state`)
			list, err := ListSchedules(t.Context(), v.conn, 10)
			v.ok(err)
			if fired, err := v.e.Fire(t.Context(), v.conn, list[0], definition.DefaultCatchUp); fired || err == nil || !strings.Contains(err.Error(), "no such luck") {
				t.Errorf("fired: %v, %v", fired, err)
			}
			if after := v.one(`SELECT next_fire_at || ' ' || (SELECT count(*) FROM events) FROM trigger_state`); after != before || v.slots() != "" {
				t.Errorf("before: %s, after: %s, runs: %s", before, after, v.slots())
			}
			_, err = owner.Exec(t.Context(), `DROP FUNCTION break() CASCADE`)
			v.ok(err)
			v.catchUp(definition.DefaultCatchUp)
			if got := v.slots(); got != last.Format(byMinute) {
				t.Errorf("after that, runs for %s", got)
			}
		})
	}
}

// A long outage: many events of a readable size, and no transaction that does it all.
func TestALongOutage(t *testing.T) {
	v := newEnv(t)
	v.save("flow", schedule("* * * * *", `"catch_up": 10`)+steps(node("a", "")))
	from := time.Now().UTC().Truncate(time.Minute).AddDate(0, 0, -7)
	v.dueAt(from)
	began := time.Now()
	n := v.catchUp(definition.DefaultCatchUp)
	t.Logf("%d transactions in %v", n, time.Since(began))
	slots := v.skipped("catch_up")
	// 10,080 minutes and the one that has begun. Others can begin while this runs.
	if runs := strings.Count(v.slots(), ",") + 1; runs < 10 || runs > 12 || n < 20 || n > 23 || len(slots)+runs < 7*24*60+1 {
		t.Errorf("%d runs, %d slots skipped, %d transactions", runs, len(slots), n)
	}
	want, err := cron.First("* * * * *", "UTC", from.Add(-1), time.Now(), len(slots))
	v.ok(err)
	if !slices.Equal(slots, names(want, time.RFC3339)) {
		t.Error("the log does not name each slot once, in order")
	}
}
