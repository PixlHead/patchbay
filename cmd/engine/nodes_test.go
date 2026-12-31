package main

import (
	"bytes"
	"io"
	"io/fs"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/spec"
)

func noEnv(string) string { return "" }

func TestNodesCommand(t *testing.T) {
	for _, tc := range []struct {
		modules []sdk.Module
		want    string
	}{
		{testnodes.Examples(), "discord.send_message  net.outbound, message.send\nssh.exec              net.outbound, remote.exec\n"},
		{nil, "this build has no nodes\n"},
	} {
		var out strings.Builder
		if err := run(t.Context(), tc.modules, []string{"nodes"}, noEnv, nil, &out, io.Discard); err != nil || out.String() != tc.want {
			t.Errorf("printed %q, error %v", &out, err)
		}
	}
}

// Every command that uses nodes stops when a module is wrong. There are no database
// settings here, so an apply that got as far as the database would say that instead.
func TestBrokenModule(t *testing.T) {
	broken := testnodes.Examples()
	broken[0].Nodes = map[string]sdk.Node{"exec": testnodes.Idle[sdk.None]()}
	broken[1].Manifest = []byte(`{"module": "discord"}`)
	flow := writeFile(t, t.TempDir(), "flow.json", specFile(t, "minimal.workflow.json"))
	const want = "the nodes of this build are not usable:\n" +
		"module ssh: exec: the manifest has the credential slot \"key\", but the Go type does not\n" +
		"module discord: the manifest: /: missing properties 'manifest_version', 'version', 'title', 'nodes'"
	for _, args := range [][]string{{"nodes"}, {"validate", flow}, {"apply", flow}, {"credentials", "add", "x", "--type", "ssh.key"}, {"credentials", "rotate", "x"}} {
		var out strings.Builder
		if err := run(t.Context(), broken, args, noEnv, nil, &out, io.Discard); err == nil || err.Error() != want || out.Len() != 0 {
			t.Errorf("%s: printed %q, error %v", args[0], &out, err)
		}
	}
}

// The build with the tag testkit has more nodes, which TestTestkitBuild lists.
func TestModulesOfThisBuild(t *testing.T) {
	var out strings.Builder
	if err := run(t.Context(), modules(), []string{"nodes"}, noEnv, nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`discord\.send_message +net\.outbound, message\.send`, `ssh\.exec +net\.outbound, remote\.exec`} {
		if !regexp.MustCompile(`(?m)^` + line + `$`).MatchString(out.String()) {
			t.Errorf("no line like %q in\n%s", line, &out)
		}
	}

	nodes, err := loadNodes(modules())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"minimal", "disk-cleanup"} {
		if _, err := definition.Load(specFile(t, name+".workflow.json"), nodes); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Go cannot embed a file from outside a module, so each node module has a copy of its
// manifest. Every manifest in spec/examples must have a module here with the same one.
func TestManifestsMatchTheSpec(t *testing.T) {
	examples, err := fs.Glob(spec.FS, "examples/*.manifest.json")
	if err != nil || len(examples) == 0 {
		t.Fatalf("manifests in spec/examples: %v, %v", examples, err)
	}
	for _, example := range examples {
		want := specFile(t, path.Base(example))
		if !slices.ContainsFunc(modules(), func(m sdk.Module) bool { return bytes.Equal(m.Manifest, want) }) {
			t.Errorf("no module of this build has the manifest spec/%s", example)
		}
	}
}

// deps lists the packages that a pattern needs, with those of its tests.
func deps(t *testing.T, args ...string) []string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "go", append([]string{"list", "-deps", "-test"}, args...)...).Output()
	if err != nil {
		t.Fatalf("go list %v: %v", args, err)
	}
	var found []string
	for line := range strings.Lines(string(out)) {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "github.com/PixlHead/patchbay/"); ok {
			found = append(found, p)
		}
	}
	if len(found) == 0 {
		t.Fatalf("go list %v found no package of this repository", args)
	}
	return found
}

// The core never imports a node's dependencies, and a node module imports sdk only (D5).
// The workspace would let a forbidden import compile, so this looks for one.
func TestImports(t *testing.T) {
	const repository = "github.com/PixlHead/patchbay/"
	for _, tc := range []struct {
		name      string
		args      []string
		forbidden []string
	}{
		{"core", []string{repository + "core/..."}, []string{"nodes/", "cmd/"}},
		{"sdk", []string{repository + "sdk/..."}, []string{"nodes/", "cmd/", "core", "spec"}},
		{"nodes", []string{repository + "nodes/ssh/...", repository + "nodes/discord/...", repository + "nodes/testkit/..."}, []string{"cmd/", "core", "spec"}},
		{"the normal binary", []string{repository + "cmd/engine"}, []string{"nodes/testkit"}},
	} {
		for _, p := range deps(t, tc.args...) {
			for _, f := range tc.forbidden {
				if strings.HasPrefix(p, f) {
					t.Errorf("%s depends on %s", tc.name, p)
				}
			}
		}
	}
}
