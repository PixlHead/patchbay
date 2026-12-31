package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/spec"
)

// writeFile writes a file for one test and returns its path.
func writeFile(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func validate(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := run(t.Context(), testnodes.Examples(), append([]string{"validate"}, args...), func(string) string { return "" }, nil, &out, io.Discard)
	return out.String(), err
}

func specFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := spec.FS.ReadFile("examples/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestValidateCommand(t *testing.T) {
	dir := t.TempDir()
	good := writeFile(t, dir, "good.json", specFile(t, "disk-cleanup.workflow.json"))
	out, err := validate(t, good)
	if want := "good.json is valid: workflow disk_cleanup, checked against discord 0.1.0, ssh 0.1.0\n"; err != nil || out != want {
		t.Errorf("printed %q, error %v", out, err)
	}

	bad := writeFile(t, dir, "bad.json", []byte(strings.Replace(string(specFile(t, "disk-cleanup.workflow.json")), `"needs": ["triage"]`, `"needs": ["tirage"]`, 1)))
	out, err = validate(t, bad)
	if err == nil || err.Error() != "bad.json is not valid: 1 found" ||
		out != "settle: needs: needs: there is no step \"tirage\" in the same list\n" {
		t.Errorf("printed %q, error %v", out, err)
	}
}

// A build without nodes can still check a workflow that uses none.
func TestValidateWithoutNodes(t *testing.T) {
	dir := t.TempDir()
	validate := func(content []byte) (string, error) {
		var out strings.Builder
		err := run(t.Context(), nil, []string{"validate", writeFile(t, dir, "flow.json", content)}, noEnv, nil, &out, io.Discard)
		return out.String(), err
	}
	out, err := validate([]byte(`{"schema_version": "v1alpha1", "id": "pause", "steps": [{"id": "a", "type": "wait", "for": "5m"}]}`))
	if err != nil || out != "flow.json is valid: workflow pause, checked against no nodes\n" {
		t.Errorf("printed %q, error %v", out, err)
	}
	out, err = validate(specFile(t, "minimal.workflow.json"))
	if err == nil || out != "greet: node: node: there is no node \"discord.send_message\"\n" {
		t.Errorf("printed %q, error %v", out, err)
	}
}

func TestValidateUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"a.json", "b.json"}, {"--manifests", "spec/examples", "a.json"}, {"--manifests=spec/examples", "a.json"}} {
		if _, err := validate(t, args...); err == nil || !strings.Contains(err.Error(), "usage: engine") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if _, err := validate(t, filepath.Join(t.TempDir(), "missing.json")); !os.IsNotExist(err) {
		t.Errorf("a missing file: %v", err)
	}
}
