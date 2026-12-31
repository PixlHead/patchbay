// Package catalog holds the nodes that are part of this build of the engine, with the
// manifests that definitions are checked against.
package catalog

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/sdk/manifest"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// Node is one node as a workflow names it.
type Node struct {
	manifest.Node
	Ref         string             // module.node, for example ssh.exec
	Func        sdk.Node           // runs it
	ParamSchema *jsonschema.Schema // Params, ready for use
}

// CredentialType returns the type of credential a slot takes, such as ssh.key.
func (n Node) CredentialType(slot string) string {
	module, _, _ := strings.Cut(n.Ref, ".")
	return module + "." + n.Credentials[slot]
}

// CredentialType is one kind of credential.
type CredentialType struct {
	Ref    string             // module.credential_type, for example ssh.key
	Fields []string           // every field it lists, sorted
	Schema *jsonschema.Schema // what the fields must look like
}

// Catalog is the set of nodes a definition may use.
type Catalog struct {
	nodes   map[string]Node
	modules map[string]string
	types   map[string]CredentialType
}

// Node finds a node by its reference, such as ssh.exec.
func (c *Catalog) Node(ref string) (Node, bool) {
	n, ok := c.nodes[ref]
	return n, ok
}

// Nodes returns every node, sorted by reference.
func (c *Catalog) Nodes() []Node {
	var all []Node
	for _, ref := range slices.Sorted(maps.Keys(c.nodes)) {
		all = append(all, c.nodes[ref])
	}
	return all
}

// CredentialType finds a type of credential by its reference, such as ssh.key. WebhookSecret is
// always there.
func (c *Catalog) CredentialType(ref string) (CredentialType, bool) {
	t, ok := c.types[ref]
	return t, ok
}

// Modules returns the version of every module, by name.
func (c *Catalog) Modules() map[string]string { return c.modules }

// reserved is kept for secrets that belong to no node.
const reserved = "engine"

// WebhookSecret is the engine's own type of credential. It says who may call a webhook.
const WebhookSecret = reserved + ".webhook_secret"

// webhookSecret refuses space at either end. A header cannot carry it, and a newline that slipped
// in from a file would make every signature look wrong.
var webhookSecret = sync.OnceValue(func() CredentialType {
	schema, err := schemas.Compile(map[string]any{
		"type": "object", "required": []any{"secret"},
		"properties": map[string]any{"secret": map[string]any{"type": "string", "minLength": 16, "pattern": `^\S[\s\S]*\S$`}},
	})
	if err != nil {
		panic(err)
	}
	return CredentialType{Ref: WebhookSecret, Fields: []string{"secret"}, Schema: schema}
})

// New checks the modules and makes a catalog of them. The error lists everything that is
// wrong, one line each, with the module and the node.
func New(modules ...sdk.Module) (*Catalog, error) {
	c := &Catalog{nodes: map[string]Node{}, modules: map[string]string{}, types: map[string]CredentialType{WebhookSecret: webhookSecret()}}
	var faults []error
	for i, m := range modules {
		name, found := c.add(m)
		if name == "" {
			name = fmt.Sprintf("number %d in the list", i+1)
		}
		for _, f := range found {
			faults = append(faults, fmt.Errorf("module %s: %w", name, f))
		}
	}
	if len(faults) > 0 {
		return nil, errors.Join(faults...)
	}
	return c, nil
}

// add checks one module and adds its nodes. The name is empty when the manifest has none
// that can be read.
func (c *Catalog) add(module sdk.Module) (name string, faults []error) {
	fault := func(format string, args ...any) { faults = append(faults, fmt.Errorf(format, args...)) }

	// First against the schema. Nothing else can be trusted before that passes.
	var doc any
	if err := schemas.Decode(module.Manifest, &doc); err != nil {
		fault("the manifest: %w", err)
		return "", faults
	}
	if d, ok := doc.(map[string]any); ok {
		name, _ = d["module"].(string)
	}
	if err := schemas.Manifest().Schema.Validate(doc); err != nil {
		for _, text := range explain(err) {
			fault("the manifest: %s", text)
		}
		return name, faults
	}
	var m manifest.Manifest
	if err := schemas.Decode(module.Manifest, &m); err != nil {
		fault("the manifest: %w", err)
		return name, faults
	}

	// Then for what the schema leaves to the engine.
	if name == reserved {
		fault("the name is reserved for the engine")
	}
	if _, taken := c.modules[name]; taken {
		fault("another module has the same name")
	}
	c.modules[name] = m.Version
	compile := func(what string, schema map[string]any) *jsonschema.Schema {
		compiled, err := schemas.Compile(schema)
		if err != nil {
			for _, text := range explain(err) {
				fault("%s: %s", what, text)
			}
		}
		return compiled
	}
	for _, secret := range slices.Sorted(maps.Keys(m.CredentialTypes)) {
		schema := m.CredentialTypes[secret].Schema
		compiled := compile("the schema of the credential type "+secret, schema)
		properties, _ := schema["properties"].(map[string]any)
		fields := slices.Sorted(maps.Keys(properties))
		ref := name + "." + secret
		c.types[ref] = CredentialType{Ref: ref, Fields: fields, Schema: compiled}
		for _, field := range fields {
			if p, _ := properties[field].(map[string]any); p["type"] != "string" {
				fault("the field %q of the credential type %s must have the type string", field, secret)
			}
		}
	}
	declared := map[string]bool{}
	for _, n := range m.Nodes {
		if declared[n.Name] {
			fault("two nodes are named %s", n.Name)
			continue
		}
		declared[n.Name] = true
		params := compile(n.Name+": the params", n.Params)
		if n.Output != nil {
			compile(n.Name+": the output", n.Output)
		}
		for _, slot := range slices.Sorted(maps.Keys(n.Credentials)) {
			if secret := n.Credentials[slot]; m.CredentialTypes[secret].Schema == nil {
				fault("%s: the credential slot %q uses the type %q, which the module does not declare", n.Name, slot, secret)
			}
		}
		// And against the Go code.
		run, ok := module.Nodes[n.Name]
		if !ok {
			fault("%s: the manifest has this node, but the Go code does not", n.Name)
			continue
		}
		if err := run.Check(n, m.CredentialTypes); err != nil {
			for text := range strings.Lines(err.Error()) {
				fault("%s: %s", n.Name, strings.TrimSpace(text))
			}
		}
		ref := name + "." + n.Name
		c.nodes[ref] = Node{Node: n, Ref: ref, Func: run, ParamSchema: params}
	}
	for _, extra := range slices.Sorted(maps.Keys(module.Nodes)) {
		if !declared[extra] {
			fault("%s: the Go code has this node, but the manifest does not", extra)
		}
	}
	return name, faults
}

// explain writes each error of the validator on one line, with its place.
func explain(err error) []string {
	var found []string
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		_, oneOf := e.ErrorKind.(*kind.OneOf)
		if len(e.Causes) > 0 && !oneOf { // of a list of choices, each one that does not fit is a cause
			for _, c := range e.Causes {
				walk(c)
			}
			return
		}
		text := schemas.Text(e)
		if oneOf {
			text = "the value is not one of those allowed"
		}
		found = append(found, fmt.Sprintf("/%s: %s", strings.Join(e.InstanceLocation, "/"), text))
	}
	if s, ok := errors.AsType[*jsonschema.SchemaValidationError](err); ok {
		err = s.Err
	}
	if e, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
		walk(e)
		slices.Sort(found) // the validator's order is not always the same
		return found
	}
	return []string{strings.Join(strings.Fields(err.Error()), " ")}
}
