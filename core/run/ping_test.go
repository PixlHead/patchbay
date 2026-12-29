package run

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/sdk"
)

// The ping comes with the end of the run, so after on_failure, and it has the beginning of
// the message only.
func TestPingOfAFailedRun(t *testing.T) {
	v := newEnv(t)
	run := v.run(steps(node("a", "")) + onFailure(node("tell", "")))
	v.ok(v.e.Fail(t.Context(), v.conn, v.claim("a"), &sdk.Error{Code: "busy", Message: strings.Repeat("ü", 300) + "end"}))
	v.wantPings()
	v.complete(v.claim("@on_failure/tell"), `{}`)
	v.wantPings(fmt.Sprintf(`run_failed {"workflow": "flow", "run": %q, "step": "a", "code": "busy", "message": %q}`, run, strings.Repeat("ü", 300)+"…"))

	// No step failed here.
	run = v.run(steps(node("a", "")) + `, "output": "${steps.a.output.x.y}"`)
	v.complete(v.claim("a"), `{}`)
	if got := v.one(`SELECT payload->>'run' || ' ' || (payload->>'code') || ' ' || (payload ? 'step') FROM notifications ORDER BY id DESC LIMIT 1`); got != run+" bad_expression false" {
		t.Errorf("a wrong output: %s", got)
	}

	// And these need no ping.
	before := len(v.pings())
	v.run(steps(node("a", "")))
	v.complete(v.claim("a"), `{}`)
	run = v.run(steps(node("a", "")))
	_, err := v.e.Cancel(t.Context(), v.conn, run, "wf_engine")
	v.ok(err)
	if after := len(v.pings()); after != before {
		t.Errorf("%d pings for a success and a cancel", after-before)
	}
}

// outbox has one ping, about a run that failed. It returns the run.
func (v *env) outbox() string {
	v.t.Helper()
	run := v.run(steps(node("a", "")))
	v.fail(v.claim("a"), "busy")
	return run
}

func (v *env) claimPing(attempt int32) *ClaimedPing {
	v.t.Helper()
	p, err := ClaimPing(v.t.Context(), v.conn, time.Minute)
	v.ok(err)
	if p == nil || p.Number != attempt {
		v.t.Fatalf("claimed %+v, want attempt %d", p, attempt)
	}
	return p
}

// due makes the ping due, as time would.
func (v *env) due() {
	v.t.Helper()
	_, err := v.conn.Exec(v.t.Context(), `UPDATE notifications SET next_attempt_at = now()`)
	v.ok(err)
}

func (v *env) wantPingEvents(want string) {
	v.t.Helper()
	if got := v.one(`SELECT coalesce(string_agg(type || ' ' || actor_type || ' ' || coalesce(run_id::text, '-') || ' ' || data::text, E'\n' ORDER BY id), '') FROM events WHERE type LIKE 'notification.%'`); got != want {
		v.t.Errorf("events:\n%s\nwant:\n%s", got, want)
	}
}

func TestPingIsSent(t *testing.T) {
	v := newEnv(t)
	if p, err := ClaimPing(t.Context(), v.conn, time.Minute); p != nil || err != nil {
		t.Fatalf("an empty outbox gave %+v, %v", p, err)
	}
	run := v.outbox()
	p := v.claimPing(1)
	if want := (Ping{Kind: "run_failed", Workflow: "flow", Run: run, Step: "a", Code: "busy", Message: "busy happened"}); p.Ping != want {
		t.Errorf("got %+v", p.Ping)
	}
	if again, err := ClaimPing(t.Context(), v.conn, time.Minute); again != nil || err != nil {
		t.Errorf("it was handed out twice: %+v, %v", again, err)
	}
	v.ok(PingSent(t.Context(), v.conn, p))
	// The answer to the first report can get lost, so the sender reports again.
	if err := PingSent(t.Context(), v.conn, p); !errors.Is(err, ErrPingTaken) {
		t.Errorf("a second report: %v", err)
	}
	v.due()
	if again, err := ClaimPing(t.Context(), v.conn, time.Minute); again != nil || err != nil {
		t.Errorf("a sent ping was handed out: %+v, %v", again, err)
	}
	v.wantPingEvents(fmt.Sprintf(`notification.sent engine - {"kind": "run_failed", "run_id": %q, "notification_id": %d}`, run, p.ID))
	if got := v.one(`SELECT status || ' ' || (sent_at IS NOT NULL) FROM notifications`); got != "sent true" {
		t.Errorf("the ping is %s", got)
	}
}

// Ten attempts, with the delays of the design, and only the end of them is an event.
func TestPingIsGivenUp(t *testing.T) {
	v := newEnv(t)
	run := v.outbox()
	var last *ClaimedPing
	for i, delay := range []int{10, 20, 40, 80, 160, 320, 640, 1280, 2560, 0} {
		v.wantPingEvents("")
		p := v.claimPing(int32(i + 1))
		last = p
		givenUp, err := PingFailed(t.Context(), v.conn, p, "Discord answered\x00 503 "+strings.Repeat("x", 2000))
		if err != nil || givenUp != (i == 9) {
			t.Fatalf("attempt %d: given up %v, %v", i+1, givenUp, err)
		}
		if got := v.one(`SELECT round(extract(epoch FROM next_attempt_at - now()))::int::text FROM notifications`); !givenUp && got != fmt.Sprint(delay) {
			// The statement ran a moment ago, so it can be a second less.
			if got != fmt.Sprint(delay-1) {
				t.Errorf("the next attempt after number %d is in %s seconds, want %d", i+1, got, delay)
			}
		}
		v.due()
	}
	if _, err := PingFailed(t.Context(), v.conn, last, "again"); !errors.Is(err, ErrPingTaken) {
		t.Errorf("a second report: %v", err)
	}
	if p, err := ClaimPing(t.Context(), v.conn, time.Minute); p != nil || err != nil {
		t.Errorf("a ping that was given up was handed out: %+v, %v", p, err)
	}
	v.wantPingEvents(fmt.Sprintf(`notification.failed engine - {"kind": "run_failed", "run_id": %q, "notification_id": %d}`, run, last.ID))
	if got := v.one(`SELECT status || ' ' || length(last_error) || ' ' || starts_with(last_error, E'Discord answered\uFFFD 503 xxx') FROM notifications`); got != "failed 1030 true" {
		t.Errorf("the ping is %s", got)
	}
}

func TestPingDelay(t *testing.T) {
	for attempt, want := range map[int32]time.Duration{1: 10 * time.Second, 2: 20 * time.Second, 9: 2560 * time.Second, 10: time.Hour, 1000: time.Hour} {
		if got := pingDelay(attempt); got != want {
			t.Errorf("after attempt %d: %v, want %v", attempt, got, want)
		}
	}
}

// The lease of the first sender runs out, and the second one sends the ping. What the first
// one says later must not bring it back, or write an event.
func TestLateReportOnAPing(t *testing.T) {
	v := newEnv(t)
	v.outbox()
	first := v.claimPing(1)
	v.due()
	second := v.claimPing(2)
	late := func() {
		t.Helper()
		if err := PingSent(t.Context(), v.conn, first); !errors.Is(err, ErrPingTaken) {
			t.Errorf("sent: %v", err)
		}
		if givenUp, err := PingFailed(t.Context(), v.conn, first, "late"); givenUp || !errors.Is(err, ErrPingTaken) {
			t.Errorf("failed: %v, %v", givenUp, err)
		}
	}
	late()
	v.wantPingEvents("")
	v.ok(PingSent(t.Context(), v.conn, second))
	late()
	if got := v.one(`SELECT status || ' ' || coalesce(last_error, 'no error') || ' ' || (SELECT count(*) FROM events WHERE type LIKE 'notification.%') FROM notifications`); got != "sent no error 1" {
		t.Errorf("the ping is %s", got)
	}
}
