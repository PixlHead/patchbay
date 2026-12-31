package main

import (
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
)

// Both commands sign in as wf_engine with that role's password and nothing else.
func TestRunAndCancelCommands(t *testing.T) {
	cfg := testdb.New(t)
	env := map[string]string{
		"PATCHBAY_DB_HOST":            cfg.Host,
		"PATCHBAY_DB_PORT":            strconv.Itoa(int(cfg.Port)),
		"PATCHBAY_DB_NAME":            cfg.Database,
		"PATCHBAY_DB_ENGINE_PASSWORD": cfg.EnginePassword,
	}
	var notes strings.Builder
	engine := func(args ...string) (string, error) {
		t.Helper()
		var out strings.Builder
		notes.Reset()
		err := run(t.Context(), testnodes.Examples(), args, func(k string) string { return env[k] }, nil, &out, &notes)
		return out.String(), err
	}
	dir := t.TempDir()
	for _, example := range []string{"minimal", "disk-cleanup"} {
		if out, err := engine("apply", writeFile(t, dir, example+".json", specFile(t, example+".workflow.json"))); err != nil {
			t.Fatalf("%s %v", out, err)
		}
	}

	id := regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\n$`)
	conn := testdb.Engine(t, cfg)
	for _, args := range [][]string{{"run", "hello"}, {"run", "hello", "--input", `{"a": 1}`}, {"run", "--input", `{"a": 1}`, "hello"}} {
		out, err := engine(args...)
		if err != nil || !id.MatchString(out) || notes.Len() > 0 {
			t.Fatalf("%v printed %q and %q, error %v", args, out, &notes, err)
		}
		started := strings.TrimSpace(out)
		var got string
		if err := conn.QueryRow(t.Context(), `SELECT r.status || ' ' || r.input::text || ' ' || s.path || ' ' || s.status || ' ' || (s.input->'with'->>'content')
			FROM runs r JOIN steps s ON s.run_id = r.id WHERE r.id = $1`, started).Scan(&got); err != nil {
			t.Fatal(err)
		}
		input := `{}`
		if len(args) > 2 {
			input = `{"a": 1}`
		}
		if want := "running " + input + " greet queued Hello from run " + started; got != want {
			t.Errorf("%v: got %q, want %q", args, got, want)
		}
		if out, err := engine("cancel", started); err != nil || out != started+": cancelled\n" {
			t.Errorf("cancel printed %q, error %v", out, err)
		}
		if out, err := engine("cancel", started); out != "" || err == nil || err.Error() != "run "+started+" is over already: canceled" {
			t.Errorf("a second cancel printed %q, error %v", out, err)
		}
	}

	// A step that is running ends with its worker's next heartbeat.
	out, err := engine("run", "hello")
	if err != nil {
		t.Fatal(err)
	}
	started := strings.TrimSpace(out)
	if _, err := conn.Exec(t.Context(), `UPDATE steps SET status = 'running', worker_id = 'w', attempt = 1, last_ping = now() WHERE run_id = $1`, started); err != nil {
		t.Fatal(err)
	}
	if out, err := engine("cancel", started); err != nil || out != started+": being cancelled; steps still running: 1\n" {
		t.Errorf("cancel printed %q, error %v", out, err)
	}

	for _, tc := range []struct {
		args     []string
		out, err string
	}{
		{[]string{"run", "nope"}, "", `nope was not started: there is no workflow "nope"`},
		{[]string{"run", "hello", "--input", "5"}, "", "hello was not started: input: schema: must be a JSON object"},
		{[]string{"cancel", "hello"}, "", `"hello" is not the id of a run`},
	} {
		if out, err := engine(tc.args...); out != tc.out || err == nil || err.Error() != tc.err {
			t.Errorf("%v printed %q, error %v", tc.args, out, err)
		}
	}
	// It names each step and field that this version cannot do.
	out, err = engine("run", "disk_cleanup", "--input", `{"hosts": ["a"]}`)
	for _, want := range []string{"triage: type: ", "confirm_report: type: "} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing in %q", want, out)
		}
	}
	if err == nil || !strings.HasPrefix(err.Error(), "disk_cleanup was not started: ") {
		t.Errorf("error %v", err)
	}

	// A limit on runs at once. Only the id goes to standard output, also of a run that waits.
	limited := func(onLimit string) {
		t.Helper()
		definition := strings.Replace(string(specFile(t, "minimal.workflow.json")), `"steps"`, `"concurrency": {"limit": 1, "on_limit": "`+onLimit+`"}, "steps"`, 1)
		if _, err := engine("apply", writeFile(t, dir, "limited.json", []byte(strings.Replace(definition, `"hello"`, `"limited"`, 1)))); err != nil {
			t.Fatal(err)
		}
	}
	limited("queue")
	if out, err := engine("run", "limited"); err != nil || !id.MatchString(out) || notes.Len() > 0 {
		t.Fatalf("printed %q and %q, error %v", out, &notes, err)
	}
	out, err = engine("run", "limited")
	if err != nil || !id.MatchString(out) || notes.String() != "limited has reached its limit on runs at once, 1, so this run waits until another one ends\n" {
		t.Errorf("a run that waits: printed %q and %q, error %v", out, &notes, err)
	}
	queued := strings.TrimSpace(out)
	if out, err := engine("cancel", queued); err != nil || out != queued+": cancelled\n" {
		t.Errorf("cancel printed %q, error %v", out, err)
	}
	for onLimit, status := range map[string]string{"skip": "skipped", "fail": "failed"} {
		limited(onLimit)
		out, err := engine("run", "limited")
		var stored string
		if err := conn.QueryRow(t.Context(), `SELECT id::text FROM runs WHERE status = $1`, status).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if want := "limited was not started: its limit on runs at once, 1, is reached. Run " + stored + " is stored as " + status; out != "" || err == nil || err.Error() != want {
			t.Errorf("%s: printed %q, error %v, want %s", onLimit, out, err, want)
		}
	}

	env["PATCHBAY_DB_ENGINE_PASSWORD"] = "wrong-password"
	if out, err := engine("run", "hello"); err == nil || strings.Contains(out+err.Error(), "wrong-password") {
		t.Errorf("a wrong password: printed %q, error %v", out, err)
	}
	delete(env, "PATCHBAY_DB_ENGINE_PASSWORD")
	for _, command := range []string{"run", "cancel"} {
		if _, err := engine(command, "hello"); err == nil || err.Error() != "PATCHBAY_DB_ENGINE_PASSWORD is not set" {
			t.Errorf("%s without a password: %v", command, err)
		}
	}
}

func TestRunAndCancelUsage(t *testing.T) {
	for _, args := range [][]string{{"run"}, {"run", ""}, {"run", "a", "b"}, {"run", "a", "--input"}, {"run", "a", "--what", "b"}, {"cancel"}, {"cancel", "a", "b"}, {"cancel", "a", "--input", "{}"}} {
		if err := run(t.Context(), testnodes.Examples(), args, noEnv, nil, &strings.Builder{}, io.Discard); err == nil || !strings.Contains(err.Error(), "usage: engine") {
			t.Errorf("%v: %v", args, err)
		}
	}
}
