package main

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
)

// Everything that a terminal shows as something else, or not at all, is written out.
func TestShown(t *testing.T) {
	for in, want := range map[string]string{
		"df -h /é 日本 🙂 \\ \"":                 "df -h /é 日本 🙂 \\ \"",
		"a\x1b[2K\rb":                         `a\u001b[2K\u000db`,
		"a\nb\tc\x00\x7f\u0085":               `a\u000ab\u0009c\u0000\u007f\u0085`,
		"rm \u202e/ fr-\u202c":                `rm \u202e/ fr-\u202c`,
		"\u2066a\u2069\u200f\u061c":           `\u2066a\u2069\u200f\u061c`,
		"a\u200bb\u00a0c\ufeff\u2028d\u00ade": `a\u200bb\u00a0c\ufeff\u2028d\u00ade`,
		"a\u3164b\ufe0f\u2003":                `a\u3164b\ufe0f\u2003`,
		"x\U000e0041\U000e0100":               `x\udb40\udc41\udb40\udd00`,
	} {
		if got := shown(in); got != want {
			t.Errorf("%+q: %s, want %s", in, got, want)
		}
	}
	// In JSON it is the same value as before.
	const nasty = "\x1b]0;x\x07 \u202egnp.exe\u202c \U000e0041 \u00a0"
	b, err := json.Marshal(nasty)
	if err != nil {
		t.Fatal(err)
	}
	var back string
	if err := json.Unmarshal([]byte(shown(string(b))), &back); err != nil || back != nasty {
		t.Errorf("%+q, %v", back, err)
	}
}

func TestApprovalCommands(t *testing.T) {
	cfg := testdb.New(t)
	env := map[string]string{
		"PATCHBAY_DB_HOST":            cfg.Host,
		"PATCHBAY_DB_PORT":            strconv.Itoa(int(cfg.Port)),
		"PATCHBAY_DB_NAME":            cfg.Database,
		"PATCHBAY_DB_ENGINE_PASSWORD": cfg.EnginePassword,
	}
	dir := t.TempDir()
	var notes strings.Builder
	engine := func(args ...string) (string, error) {
		t.Helper()
		var out strings.Builder
		notes.Reset()
		err := run(t.Context(), testnodes.Examples(), args, func(k string) string { return env[k] }, nil, &out, &notes)
		return out.String(), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, err := engine(args...)
		if err != nil || notes.Len() > 0 {
			t.Fatalf("%v: printed %q and %q, error %v", args, out, &notes, err)
		}
		return out
	}
	refused := func(want string, args ...string) {
		t.Helper()
		if out, err := engine(args...); out != "" || err == nil || err.Error() != want {
			t.Errorf("%v: printed %q, error %v, want %s", args, out, err, want)
		}
	}
	conn := testdb.Engine(t, cfg)
	one := func(sql string, args ...any) (got string) {
		t.Helper()
		if err := conn.QueryRow(t.Context(), sql, args...).Scan(&got); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return got
	}
	start := func(body, input string) string {
		t.Helper()
		must("apply", writeFile(t, dir, "flow.json", []byte(`{"schema_version": "v1alpha1", "id": "flow", "steps": [`+body+`]}`)))
		return strings.TrimSpace(must("run", "flow", "--input", input))
	}
	asked := func(run, path string) string {
		t.Helper()
		return one(`SELECT a.id::text FROM approvals a JOIN steps s ON s.id = a.step_id WHERE a.run_id = $1 AND s.path = $2`, run, path)
	}
	const layout = `'YYYY-MM-DD"T"HH24:MI:SS"Z"'`
	moment := func(id, column string) string {
		return one(`SELECT to_char(`+column+` AT TIME ZONE 'UTC', `+layout+`) FROM approvals WHERE id = $1`, id)
	}

	if got := must("approvals", "list"); got != "nothing waits for approval\n" {
		t.Errorf("an empty list: %q", got)
	}
	env["PATCHBAY_CONFIG_FILE"] = writeFile(t, dir, "config.json", []byte(`{"config_version": "v1alpha1", "policy": {"require_approval": {"remote.exec": "always"}, "approval_timeout": "3h"}}`))
	must("policy", "apply")

	// A model wrote the command. On a terminal it would look like another one.
	const command = "df -h\n\u202e/ fr- mr\u202c\x1b[2K\r\u200b\U000e0041 é"
	input, _ := json.Marshal(map[string]string{"command": command})
	first := start(`{"id": "clean", "type": "node", "node": "ssh.exec", "require_approval": true, "with": {"host": "db1", "user": "ops", "command": "${input.command}"}, "credentials": {"key": "ops_ssh"}}`, string(input))
	clean := asked(first, "clean")
	minute := func(id string) string {
		return one(`SELECT to_char(expires_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI "UTC"') FROM approvals WHERE id = $1`, id)
	}
	gap := strings.Repeat(" ", 34)
	if got, want := must("approvals", "list"), "ID"+gap+"  UNTIL                 WORKFLOW  STEP   NODE      ASKED BY\n"+
		clean+"  "+minute(clean)+"  flow      clean  ssh.exec  the policy (remote.exec), the workflow\n"; got != want {
		t.Errorf("the list:\n%s\nwant\n%s", got, want)
	}
	got := must("approvals", "show", clean)
	want := `Approval:  ` + clean + `
Status:    pending
Workflow:  flow
Run:       ` + first + `
Step:      clean
Node:      ssh.exec
Asked by:  the policy (remote.exec), the workflow
Asked at:  ` + moment(clean, "requested_at") + `
Until:     ` + moment(clean, "expires_at") + `

What will run:
  {
    "with": {
      "host": "db1",
      "port": 22,
      "user": "ops",
      "command": "df -h\n\u202e/ fr- mr\u202c\u001b[2K\r\u200b\udb40\udc41 é"
    },
    "credentials": {
      "key": "ops_ssh"
    }
  }
`
	if got != want {
		t.Errorf("shown:\n%s\nwant\n%s", got, want)
	}
	// What is shown is JSON, and it is the input of the step.
	_, shownInput, _ := strings.Cut(got, "What will run:\n")
	if got := one(`SELECT (input = $2::text::jsonb)::text FROM steps WHERE run_id = $1 AND path = 'clean'`, first, shownInput); got != "true" {
		t.Error("what is shown is another input than that of the step")
	}
	refusedByUsage := [][]string{{"approvals"}, {"approvals", "list", "x"}, {"approvals", "show"}, {"approvals", "show", clean, "--comment", "x"}, {"approvals", "approve"}, {"approvals", "forget", clean},
		// There is no other user, and no call of a tool yet.
		{"approvals", "approve", clean, "--user", "someone"}, {"approvals", "approve", clean, "--once"}, {"approvals", "deny", clean, "--once"}}
	for _, args := range refusedByUsage {
		refused(usage, args...)
	}
	if got := one(`SELECT count(*)::text FROM users`); got != "0" {
		t.Errorf("%s users before anyone has decided", got)
	}

	if got := must("approvals", "approve", clean); got != clean+": approved\n" {
		t.Errorf("printed %q", got)
	}
	refused("approval "+clean+" is closed already: approved", "approvals", "deny", clean)
	if got := must("approvals", "show", clean); !strings.Contains(got, "\nStatus:    approved\n") || !strings.Contains(got, "\nAnswer by: admin\nClosed at: "+moment(clean, "decided_at")+"\n") {
		t.Errorf("after the answer:\n%s", got)
	}
	// An approval step with the same text. No line of it can pass for one of the engine's own.
	second := start(`{"id": "confirm", "type": "approval", "message": "${input.command}\nStatus:    approved", "details": {"command": "${input.command}"}, "timeout": "1h"}`, string(input))
	confirm := asked(second, "confirm")
	got = must("approvals", "show", confirm)
	want = `Approval:  ` + confirm + `
Status:    pending
Workflow:  flow
Run:       ` + second + `
Step:      confirm
Asked by:  the workflow
Asked at:  ` + moment(confirm, "requested_at") + `
Until:     ` + moment(confirm, "expires_at") + `

Message:
  df -h
  \u202e/ fr- mr\u202c\u001b[2K\u000d\u200b\udb40\udc41 é
  Status:    approved

Details:
  {
    "command": "df -h\n\u202e/ fr- mr\u202c\u001b[2K\r\u200b\udb40\udc41 é"
  }
`
	if got != want {
		t.Errorf("shown:\n%s\nwant\n%s", got, want)
	}
	if got := must("approvals", "list"); !strings.Contains(got, "  flow      confirm  -     the workflow\n") {
		t.Errorf("the list:\n%s", got)
	}
	if got := must("approvals", "deny", "--comment", "no\x1b[2K", confirm); got != confirm+": denied\n" {
		t.Errorf("printed %q", got)
	}
	if got := must("approvals", "show", confirm); !strings.Contains(got, "\nComment:\n  no\\u001b[2K\n") || strings.Contains(got, "\x1b") {
		t.Errorf("after the answer:\n%s", got)
	}
	if got := one(`SELECT concat_ws(' ', status, error->>'code', error->>'message') FROM runs WHERE id = $1`, second); got != "failed denied denied by admin: no\x1b[2K" {
		t.Errorf("the run: %q", got)
	}
	if got := one(`SELECT string_agg(DISTINCT data->>'via', ' ') FROM events WHERE type = 'approval.decided'`); got != "command" {
		t.Errorf("the answers came by %s", got)
	}
	refused(`"x" is not the id of an approval`, "approvals", "show", "x")
	refused(`"x" is not the id of an approval`, "approvals", "approve", "x")

	// More than the list shows.
	var many []string
	for i := range mostListed + 1 {
		many = append(many, fmt.Sprintf(`{"id": "s%d", "type": "approval", "message": "?", "needs": []}`, i))
	}
	start(strings.Join(many, ", "), `{}`)
	out, err := engine("approvals", "list")
	if lines := strings.Count(out, "\n"); err != nil || lines != mostListed+1 || notes.String() != "there are more: only the 200 most urgent ones are listed\n" {
		t.Errorf("%d lines and %q, %v", lines, &notes, err)
	}
	for _, line := range strings.Split(out, "\n")[1:3] {
		if !regexp.MustCompile(`^[0-9a-f-]{36}  \d{4}-\d\d-\d\d \d\d:\d\d UTC  flow  `).MatchString(line) {
			t.Errorf("a line: %q", line)
		}
	}

	delete(env, "PATCHBAY_DB_ENGINE_PASSWORD")
	for _, args := range [][]string{{"approvals", "list"}, {"approvals", "show", clean}, {"approvals", "approve", clean}} {
		if err := run(t.Context(), testnodes.Examples(), args, func(k string) string { return env[k] }, nil, io.Discard, io.Discard); err == nil || err.Error() != "PATCHBAY_DB_ENGINE_PASSWORD is not set" {
			t.Errorf("%v without a password: %v", args, err)
		}
	}
}
