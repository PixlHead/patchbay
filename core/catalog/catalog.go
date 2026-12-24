// Package catalog holds the node manifests that definitions are checked against.
package catalog

import (
	"fmt"
	"io/fs"
	"path"

	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/sdk/manifest"
)

// Node is one node as a workflow names it.
type Node struct {
	manifest.Node
	Ref string // module.node, for example ssh.exec
}

// Catalog is the set of nodes a definition may use.
type Catalog struct {
	nodes   map[string]Node
	modules map[string]string
}

// Node finds a node by its reference, such as ssh.exec.
func (c *Catalog) Node(ref string) (Node, bool) {
	n, ok := c.nodes[ref]
	return n, ok
}

// Modules returns the version of every module, by name.
func (c *Catalog) Modules() map[string]string { return c.modules }

// Load reads every *.manifest.json file in a directory.
func Load(fsys fs.FS, dir string) (*Catalog, error) {
	files, err := fs.Glob(fsys, path.Join(dir, "*.manifest.json"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no *.manifest.json files in %s", dir)
	}
	c := &Catalog{nodes: map[string]Node{}, modules: map[string]string{}}
	for _, name := range files {
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, err
		}
		if err := c.add(b); err != nil {
			return nil, fmt.Errorf("%s: %w", path.Base(name), err)
		}
	}
	return c, nil
}

// add checks one manifest: first against the schema, then for what the schema
// leaves to the engine.
func (c *Catalog) add(b []byte) error {
	var doc any
	if err := schemas.Decode(b, &doc); err != nil {
		return err
	}
	if err := schemas.Manifest().Schema.Validate(doc); err != nil {
		return err
	}
	var m manifest.Manifest
	if err := schemas.Decode(b, &m); err != nil {
		return err
	}
	if _, taken := c.modules[m.Module]; taken {
		return fmt.Errorf("the module %s is already loaded", m.Module)
	}
	for name, t := range m.CredentialTypes {
		if _, err := schemas.Compile(t.Schema); err != nil {
			return fmt.Errorf("the schema of credential type %s: %w", name, err)
		}
	}
	for _, n := range m.Nodes {
		ref := m.Module + "." + n.Name
		if _, taken := c.nodes[ref]; taken {
			return fmt.Errorf("two nodes are named %s", n.Name)
		}
		if _, err := schemas.Compile(n.Params); err != nil {
			return fmt.Errorf("the params of %s: %w", n.Name, err)
		}
		if n.Output != nil {
			if _, err := schemas.Compile(n.Output); err != nil {
				return fmt.Errorf("the output of %s: %w", n.Name, err)
			}
		}
		for slot, kind := range n.Credentials {
			if _, known := m.CredentialTypes[kind]; !known {
				return fmt.Errorf("%s: the credential slot %s uses the type %s, which the module does not declare", n.Name, slot, kind)
			}
		}
		c.nodes[ref] = Node{Node: n, Ref: ref}
	}
	c.modules[m.Module] = m.Version
	return nil
}
