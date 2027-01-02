package run

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// overdue moves the time limit of every running step into the past.
func (v *env) overdue(by time.Duration) {
	v.t.Helper()
	_, err := v.conn.Exec(v.t.Context(), `UPDATE steps SET timeout_at = now() - $1::interval WHERE status = 'running'`, by)
	v.ok(err)
}

// pings lists what is in the outbox, as "kind payload".
func (v *env) pings() []string {
	v.t.Helper()
	rows, err := v.conn.Query(v.t.Context(), `SELECT kind || ' ' || payload::text FROM notifications ORDER BY id`)
	v.ok(err)
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	v.ok(err)
	return list
}

func (v *env) wantPings(want ...string) {
	v.t.Helper()
	got := v.pings()
	if len(got) != len(want) {
		v.t.Fatalf("pings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for i := range got {
		gotKind, gotPayload, _ := strings.Cut(got[i], " ")
		wantKind, wantPayload, _ := strings.Cut(want[i], " ")
		if gotKind != wantKind {
			v.t.Errorf("ping %d is %s, want %s", i, gotKind, wantKind)
		}
		wantJSON(v.t, fmt.Sprintf("ping %d", i), gotPayload, wantPayload)
	}
}

// A safe step is lost four times. The fourth time it is not put back (D13).
func TestReap(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", "")))
	if taken, err := v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts); err != nil || len(taken) != 0 {
		t.Fatalf("nobody is lost, but: %v, %v", taken, err)
	}
	var want []string
	for i := range 4 {
		a := v.claim("a")
		if taken, err := v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts); err != nil || len(taken) != 0 {
			t.Fatalf("a worker that is there was reaped: %v, %v", taken, err)
		}
		_, err := v.conn.Exec(t.Context(), `UPDATE steps SET last_ping = now() - interval '61 seconds'`)
		v.ok(err)
		taken, err := v.e.Reap(t.Context(), v.conn, time.Minute, DefaultRestarts)
		v.ok(err)
		requeued := i < 3
		if len(taken) != 1 || taken[0].Key() != run+"/a" || taken[0].Number != a.Number || taken[0].Worker != "w1" || taken[0].Requeued != requeued {
			t.Fatalf("round %d: %+v", i, taken)
		}
		more := ""
		if requeued {
			more = `"requeued": true, `
		}
		want = append(want, fmt.Sprintf(`worker_lost {"workflow": "flow", "run": %q, "step": "a", "attempt": %d, %s"code": "worker_lost", "message": "worker w1 stopped responding"}`, run, i+1, more))
	}
	v.wantRun(run, "failed", "null", `{"code": "worker_lost", "message": "worker w1 stopped responding", "step": "a"}`)
	v.wantPings(append(want, fmt.Sprintf(`run_failed {"workflow": "flow", "run": %q, "step": "a", "code": "worker_lost", "message": "worker w1 stopped responding"}`, run))...)
	if got := v.one(`SELECT count(*)::text FROM notifications WHERE run_id = $1`, run); got != "5" {
		t.Errorf("%s pings have the run", got)
	}
}

// The setting says how often, and not how often more: a step that was lost once fails when it becomes 1.
func TestReapWithAnotherLimit(t *testing.T) {
	v := newEnv(t)
	lose := func(restarts int32) bool {
		t.Helper()
		v.claim("a")
		_, err := v.conn.Exec(t.Context(), `UPDATE steps SET last_ping = now() - interval '61 seconds' WHERE status = 'running'`)
		v.ok(err)
		taken, err := v.e.Reap(t.Context(), v.conn, time.Minute, restarts)
		v.ok(err)
		if len(taken) != 1 {
			t.Fatalf("taken: %+v", taken)
		}
		return taken[0].Requeued
	}
	run := v.run(steps(node("a", "")))
	if lose(0) {
		t.Error("with 0 the step went back to the queue")
	}
	v.wantStatus(run, "failed")
	run = v.start("flow", `{}`)
	for i := range 5 {
		if !lose(5) {
			t.Fatalf("with 5 it failed after %d restarts", i)
		}
	}
	if lose(5) {
		t.Error("with 5 it went back a sixth time")
	}
	run = v.start("flow", `{}`)
	if !lose(5) || lose(1) {
		t.Error("lost once under 5, it should fail under 1")
	}
	v.wantStatus(run, "failed")
}

// A step that no worker reported on ends for good, whatever its node and its retry policy
// say. The scope follows as after any failure.
func TestExpire(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"retry": {"max_attempts": 3}`), node("b", "")) + onFailure(node("tell", "")))
	a := v.claim("a")
	v.overdue(59 * time.Second)
	if taken, err := v.e.Expire(t.Context(), v.conn, time.Minute); err != nil || len(taken) != 0 {
		t.Fatalf("within the grace period: %v, %v", taken, err)
	}
	v.overdue(61 * time.Second)
	taken, err := v.e.Expire(t.Context(), v.conn, time.Minute)
	v.ok(err)
	if len(taken) != 1 || taken[0].Key() != run+"/a" || taken[0].Number != 1 || taken[0].Requeued {
		t.Fatalf("%+v", taken)
	}
	for name, err := range map[string]error{
		"output": v.e.Complete(t.Context(), v.conn, a, []byte(`{}`)),
		"error":  v.e.Fail(t.Context(), v.conn, a, &sdk.Error{Code: "x"}),
	} {
		if !errors.Is(err, ErrNotYours) {
			t.Errorf("a late %s: %v", name, err)
		}
	}
	v.wantPings() // the run is not over, and the time limit has no ping of its own
	v.complete(v.claim("@on_failure/tell"), `{}`)
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.claimed a", "step.failed a", "step.skipped b", "scope.failed",
		"scope.opened", "step.queued @on_failure/tell", "step.claimed @on_failure/tell", "step.succeeded @on_failure/tell", "scope.succeeded", "run.failed")
	if h := v.history(run)[4]; h.ActorType != "engine" || !reflect.DeepEqual(h.data, map[string]any{"path": "a", "attempt": 1.0, "code": "timeout"}) {
		t.Errorf("%s %v", h.ActorType, h.data)
	}
	v.wantRun(run, "failed", "null", `{"code": "timeout", "message": "time limit reached", "step": "a"}`)
	v.wantPings(fmt.Sprintf(`run_failed {"workflow": "flow", "run": %q, "step": "a", "code": "timeout", "message": "time limit reached"}`, run))
}

func TestExpireGoesOnAfterAFailureThatIsAllowed(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"on_error": "continue"`), node("b", "")))
	v.claim("a")
	v.overdue(time.Hour)
	_, err := v.e.Expire(t.Context(), v.conn, time.Minute)
	v.ok(err)
	v.complete(v.claim("b"), `{}`)
	v.wantRun(run, "success", "null", "null")
	v.wantPings()
}

// Two steps of a cancelled run are left, and nobody will ever report on either.
func TestExpireInACancelledRun(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", `"needs": []`), node("b", `"needs": []`)))
	v.claim("a")
	v.claim("b")
	_, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine")
	v.ok(err)
	v.overdue(time.Hour)
	taken, err := v.e.Expire(t.Context(), v.conn, time.Minute)
	v.ok(err)
	if len(taken) != 2 {
		t.Errorf("%+v", taken)
	}
	v.wantEvents(run, "run.created", "scope.opened", "step.queued a", "step.queued b", "step.claimed a", "step.claimed b",
		"run.cancel_requested", "scope.canceled", "step.failed a", "step.failed b", "run.canceled")
	v.wantPings() // nobody needs to hear of a run that a person cancelled
}

// The reaper has taken two steps and wants the run to itself, while their workers report. Both
// workers hold the run, so Postgres ends their transactions, one a second after the other. If
// each shared the run again, one of them would always hold it, and the reaper would wait until
// they give up.
func TestAReaperBetweenTwoReports(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(foreach("f", `"items": [1, 2], "concurrency": 2, "on_error": "continue"`, node("x", ""))))
	a, b := v.claim("f[0]/x"), v.claim("f[1]/x")
	var id pgtype.UUID
	v.ok(id.Scan(run))
	// Postgres looks for a deadlock once, this long after someone began to wait. So it ends the
	// workers here and not the reaper. Only an administrator can set it.
	connect := func(timeout string) *pgx.Conn {
		conn := testdb.Connect(t, v.cfg, v.cfg.AdminUser, v.cfg.AdminPassword)
		_, err := conn.Exec(t.Context(), `SET deadlock_timeout = '`+timeout+`'`)
		v.ok(err)
		return conn
	}
	reaper, one, two := connect("1min"), connect("3s"), connect("3s")
	waits := func(conn *pgx.Conn) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); v.one(`SELECT count(*)::text FROM pg_locks WHERE pid = $1 AND NOT granted`, conn.PgConn().PID()) == "0"; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("nobody waits")
			}
		}
	}
	tx, err := reaper.Begin(t.Context())
	v.ok(err)
	_, err = tx.Exec(t.Context(), `UPDATE steps SET status = 'queued', worker_id = NULL, restarts = 1 WHERE id = ANY($1)`, []pgtype.UUID{a.Step, b.Step})
	v.ok(err)
	reported := make(chan error, 2)
	go func() { reported <- v.e.Complete(t.Context(), one, a, []byte(`{}`)) }()
	waits(one)
	time.Sleep(time.Second)
	go func() { reported <- v.e.Complete(t.Context(), two, b, []byte(`{}`)) }()
	waits(two)
	began := time.Now()
	_, err = db.New(tx).LockRun(t.Context(), id)
	v.ok(err)
	v.ok(tx.Commit(t.Context()))
	if took := time.Since(began); took > 15*time.Second { // the workers would give up after 33
		t.Errorf("the reaper had to wait for %v", took)
	}
	for range 2 {
		if err := <-reported; !errors.Is(err, ErrNotYours) {
			t.Errorf("a report about a step that the reaper has taken: %v", err)
		}
	}
}
