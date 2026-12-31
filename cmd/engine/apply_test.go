package main

import (
	"io"
	"strconv"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
)

// The command signs in as wf_engine with that role's password and nothing else, and
// says what a save did.
func TestApplyCommand(t *testing.T) {
	cfg := testdb.New(t)
	env := map[string]string{
		"PATCHBAY_DB_HOST":            cfg.Host,
		"PATCHBAY_DB_PORT":            strconv.Itoa(int(cfg.Port)),
		"PATCHBAY_DB_NAME":            cfg.Database,
		"PATCHBAY_DB_ENGINE_PASSWORD": cfg.EnginePassword,
	}
	dir := t.TempDir()
	apply := func(content string) (string, error) {
		t.Helper()
		var out strings.Builder
		err := run(t.Context(), testnodes.Examples(), []string{"apply", writeFile(t, dir, "flow.json", []byte(content))}, func(k string) string { return env[k] }, nil, &out, io.Discard)
		return out.String(), err
	}
	first := string(specFile(t, "disk-cleanup.workflow.json"))
	second := strings.Replace(first, `"priority": 70`, `"priority": 71`, 1)
	moved := strings.Replace(first, "\n  \"ui\": {", "\n  \"ui\": {\"moved\": true,", 1)
	for _, tc := range []struct{ name, content, want string }{
		{"new", first, "disk_cleanup: saved version 1\n"},
		{"unchanged", first, "disk_cleanup: version 1 is unchanged\n"},
		{"layout only", moved, "disk_cleanup: version 1 is unchanged; layout saved\n"},
		{"another", second, "disk_cleanup: saved version 2\n"},
		{"the first again", first, "disk_cleanup: version 1 is current again (was version 2)\n"},
	} {
		if out, err := apply(tc.content); err != nil || out != tc.want {
			t.Errorf("%s: printed %q, error %v", tc.name, out, err)
		}
	}

	out, err := apply(strings.Replace(first, `"id": "disk_cleanup"`, `"id": "other"`, 1))
	if err == nil || err.Error() != "flow.json was not saved: 1 found" ||
		out != "trigger disk_alert: route: path: POST /hooks/disk-alert is used by trigger disk_alert of workflow disk_cleanup\n" {
		t.Errorf("a route that is taken: printed %q, error %v", out, err)
	}
	out, err = apply(strings.Replace(first, `"needs": ["triage"]`, `"needs": ["tirage"]`, 1))
	if err == nil || !strings.Contains(out, `there is no step "tirage"`) {
		t.Errorf("a definition that is wrong: printed %q, error %v", out, err)
	}

	env["PATCHBAY_DB_ENGINE_PASSWORD"] = "wrong-password"
	if out, err = apply(first); err == nil || strings.Contains(out+err.Error(), "wrong-password") {
		t.Errorf("a wrong password: printed %q, error %v", out, err)
	}
	delete(env, "PATCHBAY_DB_ENGINE_PASSWORD")
	if _, err = apply(first); err == nil || err.Error() != "PATCHBAY_DB_ENGINE_PASSWORD is not set" {
		t.Errorf("no password: %v", err)
	}
}

func TestApplyUsage(t *testing.T) {
	for _, args := range [][]string{{"apply"}, {"apply", "a.json", "b.json"}, {"apply", "--manifests", "spec/examples", "a.json"}} {
		if err := run(t.Context(), testnodes.Examples(), args, func(string) string { return "" }, nil, &strings.Builder{}, io.Discard); err == nil || !strings.Contains(err.Error(), "usage: engine") {
			t.Errorf("%v: %v", args, err)
		}
	}
}
