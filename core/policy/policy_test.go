package policy

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/sdk/manifest"
	"github.com/jackc/pgx/v5"
)

func policyOf(t *testing.T, document string) *Policy {
	t.Helper()
	p, err := Read([]byte(document))
	if err != nil {
		t.Fatalf("%s: %v", document, err)
	}
	return p
}

// {} has no rule and the usual time. Two ways to write the same policy are the same one.
func TestReadAndSame(t *testing.T) {
	none := policyOf(t, `{}`)
	if len(none.RequireApproval) != 0 || none.ApprovalTimeout != 24*time.Hour {
		t.Errorf("{} is %+v", none)
	}
	for document, same := range map[string]bool{
		`{"require_approval": {}}`:                          true,
		`{"approval_timeout": "24h"}`:                       true,
		`{"approval_timeout": "1d", "require_approval":{}}`: true,
		`{"approval_timeout": "23h"}`:                       false,
		`{"require_approval": {"spend": "agents"}}`:         false,
	} {
		if p := policyOf(t, document); p.Same(none) != same || none.Same(p) != same {
			t.Errorf("%s is the same as {}: %v, want %v", document, !same, same)
		}
	}
	a, b := policyOf(t, `{"require_approval": {"spend": "agents", "fs.read": "always"}}`), policyOf(t, `{"require_approval": {"fs.read": "always", "spend": "always"}}`)
	if a.Same(b) {
		t.Error("two policies with different rules are the same")
	}
	for _, document := range []string{``, `null`, `[]`, `{"require_approval": {"spend": "never"}}`, `{"require_approval": {"made.up": "always"}}`, `{"forbid": []}`, `{"approval_timeout": "99999999999999d"}`} {
		if p, err := Read([]byte(document)); err == nil {
			t.Errorf("%s was read as %+v", document, p)
		}
	}
}

// What a policy asks for a step, by the capabilities of its node. One that this build cannot read asks
// for all of them.
func TestForStep(t *testing.T) {
	const rules = `{"require_approval": {"spend": "always", "fs.read": "always", "remote.exec": "agents"}}`
	for _, tc := range []struct {
		document   string
		able, want []manifest.Capability
	}{
		{`{}`, []manifest.Capability{"spend", "remote.exec"}, nil},
		{rules, nil, nil},
		{rules, []manifest.Capability{"remote.exec", "fs.write"}, nil},
		{rules, []manifest.Capability{"spend", "remote.exec", "fs.read"}, []manifest.Capability{"spend", "fs.read"}},
		{`{"require_approval": {"made.up": "always"}}`, []manifest.Capability{"spend", "remote.exec"}, []manifest.Capability{"spend", "remote.exec"}},
		{`{"require_approval": {"made.up": "always"}}`, nil, nil},
	} {
		if got := FromStored([]byte(tc.document)).ForStep(tc.able); !slices.Equal(got, tc.want) {
			t.Errorf("%s with %v: %v, want %v", tc.document, tc.able, got, tc.want)
		}
	}
	if p := FromStored([]byte(`{"forbid": []}`)); p.ApprovalTimeout != DefaultTimeout {
		t.Errorf("a policy that cannot be read waits %v", p.ApprovalTimeout)
	}
}

func one(t *testing.T, conn *pgx.Conn, sql string) string {
	t.Helper()
	var s *string
	if err := conn.QueryRow(t.Context(), sql).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return "null"
	}
	return *s
}

const (
	stored = `SELECT string_agg(version || ' ' || document, ', ' ORDER BY version) FROM policy_versions`
	logged = `SELECT string_agg(concat_ws(' ', actor_type, actor_id, data), ', ' ORDER BY id) FROM events WHERE type = 'policy.changed'`
)

func TestApply(t *testing.T) {
	t.Parallel()
	conn := testdb.Engine(t, testdb.New(t))
	const spend, later = `{"require_approval": {"spend": "always"}}`, `{"require_approval": {"spend": "always"}, "approval_timeout": "1h"}`
	if s, err := Current(t.Context(), conn); err != nil || s.Version != 0 || !s.Is(policyOf(t, `{}`)) || s.Is(policyOf(t, spend)) {
		t.Errorf("without a policy: %+v, %v", s, err)
	}
	for i, step := range []struct {
		document          string
		version, previous int
	}{
		{spend, 1, 0},
		{`{"approval_timeout": "24h", "require_approval": {"spend": "always"}}`, 1, 1},
		{later, 2, 1},
		{`{}`, 3, 2},
		{`{"require_approval": {}}`, 3, 3},
		{spend, 4, 3}, // an old one gets a new number
	} {
		version, previous, err := Apply(t.Context(), conn, policyOf(t, step.document), "tester")
		if err != nil || version != step.version || previous != step.previous {
			t.Errorf("%d: version %d, before it %d, error %v, want %d and %d", i, version, previous, err, step.version, step.previous)
		}
		if s, err := Current(t.Context(), conn); err != nil || s.Version != step.version || !s.Is(policyOf(t, step.document)) {
			t.Errorf("%d: in force is %+v, %v", i, s, err)
		}
	}
	if got, want := one(t, conn, stored), `1 `+spend+`, 2 {"approval_timeout": "1h", "require_approval": {"spend": "always"}}, 3 {}, 4 `+spend; got != want {
		t.Errorf("stored\n%s\nwant\n%s", got, want)
	}
	event := func(version int, previous string) string {
		return fmt.Sprintf(`operator tester {"version": %d, "previous_version": %s}`, version, previous)
	}
	if got, want := one(t, conn, logged), strings.Join([]string{event(1, "null"), event(2, "1"), event(3, "2"), event(4, "3")}, ", "); got != want {
		t.Errorf("events\n%s\nwant\n%s", got, want)
	}

	// A newer engine stored a policy that this one cannot read. It is not the same as any.
	if _, err := conn.Exec(t.Context(), `INSERT INTO policy_versions (version, document) VALUES (5, '{"forbid": ["spend"]}')`); err != nil {
		t.Fatal(err)
	}
	if s, err := Current(t.Context(), conn); err != nil || s.Version != 5 || s.Is(policyOf(t, `{}`)) {
		t.Errorf("one from a newer engine: %+v, %v", s, err)
	}
	if version, previous, err := Apply(t.Context(), conn, policyOf(t, `{}`), "tester"); err != nil || version != 6 || previous != 5 {
		t.Errorf("after it: version %d, before it %d, error %v", version, previous, err)
	}
}

// An empty policy is stored as well if there is none, so that there is one in force.
func TestApplyAnEmptyPolicyFirst(t *testing.T) {
	t.Parallel()
	conn := testdb.Engine(t, testdb.New(t))
	for _, before := range []int{0, 1} {
		if version, previous, err := Apply(t.Context(), conn, policyOf(t, `{}`), "tester"); err != nil || version != 1 || previous != before {
			t.Errorf("version %d, before it %d, error %v, want 1 and %d", version, previous, err, before)
		}
	}
	if got := one(t, conn, logged); got != `operator tester {"version": 1, "previous_version": null}` {
		t.Errorf("events: %s", got)
	}
}

// Several apply a policy at the same moment, again and again. The same one makes one version, and
// two different ones make two. Nobody gets an error, and each version has one event.
func TestApplyAtOnce(t *testing.T) {
	t.Parallel()
	cfg := testdb.New(t)
	var conns []*pgx.Conn
	for range 4 {
		conns = append(conns, testdb.Engine(t, cfg))
	}
	version := 0
	for round := range 50 {
		different := round % 2
		begin := make(chan struct{})
		var all sync.WaitGroup
		for i, conn := range conns[:2+2*(1-different)] {
			p := policyOf(t, fmt.Sprintf(`{"approval_timeout": "%dm"}`, 1+2*round+i*different))
			all.Go(func() {
				<-begin
				if _, _, err := Apply(t.Context(), conn, p, "tester"); err != nil {
					t.Error(err)
				}
			})
		}
		close(begin)
		all.Wait()
		version += 1 + different
		if got, want := one(t, conns[0], `SELECT count(*) || ' ' || max(version) || ' ' || (SELECT count(*) FROM events WHERE type = 'policy.changed') FROM policy_versions`),
			fmt.Sprintf("%d %d %d", version, version, version); got != want {
			t.Fatalf("round %d: versions, the last one, and events: %s, want %s", round, got, want)
		}
	}
	// Each event names the version before its own.
	if got := one(t, conns[0], `SELECT count(*)::text FROM events WHERE type = 'policy.changed' AND COALESCE((data->>'previous_version')::int, 0) <> (data->>'version')::int - 1`); got != "0" {
		t.Errorf("%s events name another version before", got)
	}
}
