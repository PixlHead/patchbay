package catalog_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/sdk/manifest"
)

func TestTheExamples(t *testing.T) {
	c := testnodes.Catalog(t)
	if want := map[string]string{"ssh": "0.1.0", "discord": "0.1.0"}; !maps.Equal(c.Modules(), want) {
		t.Errorf("modules: %v", c.Modules())
	}
	n, ok := c.Node("ssh.exec")
	if !ok || n.Ref != "ssh.exec" || n.Idempotency != manifest.Unsafe || !n.AgentTool ||
		time.Duration(n.DefaultTimeout) != 5*time.Minute || !slices.Equal(n.Capabilities, []manifest.Capability{manifest.NetOutbound, manifest.RemoteExec}) {
		t.Errorf("ssh.exec: %+v, %v", n, ok)
	}
	if _, ok := c.Node("ssh.copy"); ok {
		t.Error("found a node that is not there")
	}
	var refs []string
	for _, n := range c.Nodes() {
		refs = append(refs, n.Ref)
	}
	if !slices.Equal(refs, []string{"discord.send_message", "ssh.exec"}) {
		t.Errorf("nodes: %v", refs)
	}
}

func TestNoModules(t *testing.T) {
	c, err := catalog.New()
	if err != nil || len(c.Nodes()) != 0 || len(c.Modules()) != 0 {
		t.Errorf("%+v, %v", c, err)
	}
	// The engine's own type of credential needs no module.
	if own, ok := c.CredentialType("engine.webhook_secret"); !ok || !slices.Equal(own.Fields, []string{"secret"}) {
		t.Errorf("the secret of webhooks: %+v, %v", own, ok)
	}
}

// The catalog keeps the function of each node, not only its manifest.
func TestFunc(t *testing.T) {
	type params struct {
		Name string `json:"name"`
	}
	c, err := catalog.New(sdk.Module{
		Manifest: []byte(doc("a", `"nodes": [`+node("x", `"params": {"type": "object", "properties": {"name": {"type": "string"}}}, "output": {"type": "object", "properties": {"name": {"type": "string"}}}`)+`]`)),
		Nodes:    map[string]sdk.Node{"x": sdk.New(func(_ context.Context, c sdk.Call[params, sdk.None]) (params, error) { return c.Params, nil })},
	})
	if err != nil {
		t.Fatal(err)
	}
	n, _ := c.Node("a.x")
	if out, err := n.Func.Run(t.Context(), sdk.Request{Params: []byte(`{"name": "me"}`)}); err != nil || string(out) != `{"name":"me"}` {
		t.Errorf("%s, %v", out, err)
	}
}

func doc(module, rest string) string {
	return `{"manifest_version": "v1alpha1", "module": "` + module + `", "version": "0.1.0", "title": "T", ` + rest + `}`
}

func node(name, more string) string {
	return `{"name": "` + name + `", "title": "N", "description": "D", "capabilities": [], "idempotency": "safe", ` + more + `}`
}

func TestFaults(t *testing.T) {
	const params = `"params": {"type": "object"}`
	x := `"nodes": [` + node("x", params) + `]`
	idle := func(names ...string) map[string]sdk.Node {
		nodes := map[string]sdk.Node{}
		for _, n := range names {
			nodes[n] = testnodes.Idle[sdk.None]()
		}
		return nodes
	}
	module := func(manifest string, nodes ...string) sdk.Module {
		return sdk.Module{Manifest: []byte(manifest), Nodes: idle(nodes...)}
	}
	key := func(field string) string {
		return `"credential_types": {"key": {"title": "K", "schema": {"type": "object", "properties": {"value": ` + field + `}}}}, `
	}
	type keyed struct {
		Key struct {
			Value sdk.Secret `json:"value"`
		} `json:"key"`
	}
	needsKey := `"nodes": [` + node("x", params+`, "credentials": {"key": "key"}`) + `]`

	for _, tc := range []struct {
		name    string
		modules []sdk.Module
		want    string // each line of the error
	}{
		// 1. The manifest.
		{"no manifest", []sdk.Module{module(doc("a", x), "x"), {}}, "module number 2 in the list: the manifest: jsontext: unexpected EOF"},
		{"breaks the schema", []sdk.Module{module(doc("a", `"color": "red", "nodes": [{"name": "X"}]`), "X")},
			"module a: the manifest: /: additional properties 'color' not allowed\n" +
				"module a: the manifest: /nodes/0/name: 'X' does not match pattern '^[a-z][a-z0-9_]{0,40}$'\n" +
				"module a: the manifest: /nodes/0: missing properties 'title', 'description', 'params', 'capabilities', 'idempotency'"},
		{"an unknown capability", []sdk.Module{module(strings.Replace(doc("a", x), `"capabilities": []`, `"capabilities": ["net.inbound"]`, 1), "x")},
			"module a: the manifest: /nodes/0/capabilities/0: the value is not one of those allowed"},
		{"a key twice", []sdk.Module{module(doc("a", `"title": "again", `+x), "x")},
			`module number 1 in the list: the manifest: jsontext: duplicate object member name "title"`},
		{"two nodes, one name", []sdk.Module{module(doc("a", `"nodes": [`+node("x", params)+`, `+node("x", params)+`]`), "x")}, "module a: two nodes are named x"},
		{"two modules, one name", []sdk.Module{module(doc("a", x), "x"), module(doc("a", x), "x")}, "module a: another module has the same name"},
		{"an undeclared credential type", []sdk.Module{{Manifest: []byte(doc("a", needsKey)), Nodes: map[string]sdk.Node{"x": testnodes.Idle[keyed]()}}},
			`module a: x: the credential slot "key" uses the type "key", which the module does not declare`},
		{"inner schemas", []sdk.Module{module(doc("a", `"credential_types": {"key": {"title": "K", "schema": {"type": "object", "required": "p"}}}, "nodes": [`+
			node("x", `"params": {"type": "object", "minProperties": -1}, "output": {"type": "object", "required": "p"}`)+`]`), "x")},
			"module a: the schema of the credential type key: /required: got string, want array\n" +
				"module a: x: the params: /minProperties: minimum: got -1, want 0\n" +
				"module a: x: the output: /required: got string, want array"},
		// 2. The same nodes on both sides.
		{"other nodes", []sdk.Module{module(doc("a", x), "y", "z")},
			"module a: x: the manifest has this node, but the Go code does not\n" +
				"module a: y: the Go code has this node, but the manifest does not\n" +
				"module a: z: the Go code has this node, but the manifest does not"},
		// 3. The Go types. TestCheck in sdk has the rest.
		{"the design's example", []sdk.Module{{
			Manifest: []byte(doc("ssh", `"nodes": [`+node("exec", `"params": {"type": "object", "properties": {"port": {"type": "integer"}}}`)+`]`)),
			Nodes:    map[string]sdk.Node{"exec": sdk.New(func(context.Context, sdk.Call[sdk.None, sdk.None]) (o sdk.None, err error) { return o, nil })},
		}}, `module ssh: exec: the manifest has the parameter "port", but the Go type does not`},
		{"no function", []sdk.Module{{Manifest: []byte(doc("a", x)), Nodes: map[string]sdk.Node{"x": {}}}}, "module a: x: it has no function: make the node with sdk.New"},
		// 4. Secrets are strings, also in a type that no node uses.
		{"a number for a secret", []sdk.Module{module(doc("a", key(`{"type": "integer"}`)+x), "x")}, `module a: the field "value" of the credential type key must have the type string`},
		{"a secret with no type", []sdk.Module{module(doc("a", key(`{}`)+x), "x")}, `module a: the field "value" of the credential type key must have the type string`},
		// 5. The reserved name.
		{"the name engine", []sdk.Module{module(doc("engine", x), "x")}, "module engine: the name is reserved for the engine"},

		{"every fault of every module", []sdk.Module{module(doc("a", x)), module(doc("good", x), "x"), module(doc("b", x), "y")},
			"module a: x: the manifest has this node, but the Go code does not\n" +
				"module b: x: the manifest has this node, but the Go code does not\n" +
				"module b: y: the Go code has this node, but the manifest does not"},
	} {
		c, err := catalog.New(tc.modules...)
		if err == nil || c != nil {
			t.Errorf("%s: accepted", tc.name)
		} else if err.Error() != tc.want {
			t.Errorf("%s:\n%v\nwant\n%s", tc.name, err, tc.want)
		}
	}

	// A schema may not reach out of itself.
	c, err := catalog.New(module(doc("a", `"nodes": [`+node("x", `"params": {"type": "object", "properties": {"p": {"$ref": "file:///etc/hosts"}}}`)+`]`), "x"))
	if err == nil || c != nil || !strings.Contains(err.Error(), "module a: x: the params: ") || !strings.Contains(err.Error(), "may not refer to file:///etc/hosts") {
		t.Errorf("a schema that reads a file: %v", err)
	}
	// The good forms of what is refused above.
	for _, good := range []sdk.Module{module(doc("a", x), "x"), {Manifest: []byte(doc("a", key(`{"type": "string"}`)+needsKey)), Nodes: map[string]sdk.Node{"x": testnodes.Idle[keyed]()}}} {
		if _, err := catalog.New(good); err != nil {
			t.Errorf("a good module: %v", err)
		}
	}
}
