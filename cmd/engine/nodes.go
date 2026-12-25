package main

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/nodes/discord"
	"github.com/PixlHead/patchbay/nodes/ssh"
	"github.com/PixlHead/patchbay/sdk"
)

// modules is the only list of the node modules in this binary.
func modules() []sdk.Module {
	return append([]sdk.Module{discord.Module(), ssh.Module()}, testModules()...)
}

// loadNodes checks the modules. Every command that uses nodes calls it first, before it
// connects to the database.
func loadNodes(modules []sdk.Module) (*catalog.Catalog, error) {
	nodes, err := catalog.New(modules...)
	if err != nil {
		return nil, fmt.Errorf("the nodes of this build are not usable:\n%w", err)
	}
	return nodes, nil
}

// runNodes lists every node with what it is able to do.
func runNodes(modules []sdk.Module, out io.Writer) error {
	nodes, err := loadNodes(modules)
	if err != nil {
		return err
	}
	if len(nodes.Nodes()) == 0 {
		fmt.Fprintln(out, "this build has no nodes")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	for _, n := range nodes.Nodes() {
		labels := make([]string, len(n.Capabilities))
		for i, c := range n.Capabilities {
			labels[i] = string(c)
		}
		able := strings.Join(labels, ", ")
		if able == "" {
			able = "no capabilities"
		}
		fmt.Fprintf(w, "%s\t%s\n", n.Ref, able)
	}
	return w.Flush()
}
