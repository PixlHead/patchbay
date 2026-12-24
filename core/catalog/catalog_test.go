package catalog

import (
	"maps"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/PixlHead/patchbay/sdk/manifest"
	"github.com/PixlHead/patchbay/spec"
)

func TestLoadTheExamples(t *testing.T) {
	c, err := Load(spec.FS, "examples")
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"ssh": "0.1.0", "discord": "0.1.0"}; !maps.Equal(c.Modules(), want) {
		t.Errorf("modules: %v", c.Modules())
	}
	n, ok := c.Node("ssh.exec")
	if !ok || n.Ref != "ssh.exec" || n.Idempotency != manifest.Unsafe || !n.AgentTool ||
		time.Duration(n.DefaultTimeout) != 5*time.Minute || len(n.Capabilities) != 2 || n.Capabilities[1] != manifest.RemoteExec {
		t.Errorf("ssh.exec: %+v, %v", n, ok)
	}
	if _, ok := c.Node("ssh.copy"); ok {
		t.Error("found a node that is not there")
	}
}

func TestLoadRefusesABrokenManifest(t *testing.T) {
	doc := func(module, rest string) string {
		return `{"manifest_version": "v1alpha1", "module": "` + module + `", "version": "0.1.0", "title": "T", ` + rest + `}`
	}
	node := func(name, more string) string {
		return `{"name": "` + name + `", "title": "N", "description": "D", "capabilities": [], "idempotency": "safe", ` + more + `}`
	}
	const params = `"params": {"type": "object"}`
	good := doc("a", `"nodes": [`+node("x", params)+`]`)
	for name, tc := range map[string]struct {
		files []string
		want  string
	}{
		"nothing there":         {nil, "no *.manifest.json files"},
		"breaks the schema":     {[]string{doc("a", `"nodes": []`)}, "minItems"},
		"a key twice":           {[]string{doc("a", `"title": "again", "nodes": [`+node("x", params)+`]`)}, "duplicate"},
		"two nodes, one name":   {[]string{doc("a", `"nodes": [`+node("x", params)+`, `+node("x", params)+`]`)}, "two nodes are named x"},
		"two modules, one name": {[]string{good, good}, "the module a is already loaded"},
		"an undeclared credential type": {[]string{doc("a", `"nodes": [`+node("x", params+`, "credentials": {"key": "ssh_key"}`)+`]`)},
			"the credential slot key uses the type ssh_key, which the module does not declare"},
		"params that are no schema": {[]string{doc("a", `"nodes": [`+node("x", `"params": {"type": "object", "properties": {"p": {"type": "strnig"}}}`)+`]`)},
			"the params of x"},
		"output that is no schema": {[]string{doc("a", `"nodes": [`+node("x", params+`, "output": {"type": "object", "required": "p"}`)+`]`)},
			"the output of x"},
		"a credential type that is no schema": {[]string{doc("a", `"credential_types": {"k": {"title": "K", "schema": {"type": "object", "required": "p"}}}, "nodes": [`+node("x", params)+`]`)},
			"the schema of credential type k"},
		"a schema that reads a file": {[]string{doc("a", `"nodes": [`+node("x", `"params": {"type": "object", "properties": {"p": {"$ref": "file:///etc/hosts"}}}`)+`]`)},
			"may not refer to file:///etc/hosts"},
	} {
		files := fstest.MapFS{}
		for i, f := range tc.files {
			files[string(rune('a'+i))+".manifest.json"] = &fstest.MapFile{Data: []byte(f)}
		}
		if _, err := Load(files, "."); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", name, err, tc.want)
		}
	}
	if _, err := Load(fstest.MapFS{"a.manifest.json": {Data: []byte(good)}}, "."); err != nil {
		t.Errorf("the good one: %v", err)
	}
}
