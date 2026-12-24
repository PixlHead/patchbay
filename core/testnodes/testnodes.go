// Package testnodes stands in for the nodes whose manifests are in spec/examples. Core
// may not import a node module (D5), not even in a test, so its tests use these. They
// have the real manifests and do nothing.
package testnodes

import (
	"context"
	"testing"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/spec"
)

type ssh struct {
	Key struct {
		PrivateKey sdk.Secret `json:"private_key"`
		Passphrase sdk.Secret `json:"passphrase"`
		KnownHosts sdk.Secret `json:"known_hosts"`
	} `json:"key"`
}

type discord struct {
	Webhook struct {
		URL sdk.Secret `json:"url"`
	} `json:"webhook"`
}

// Idle makes a node that takes any parameters and returns nothing.
func Idle[C any]() sdk.Node {
	return sdk.New(func(context.Context, sdk.Call[map[string]any, C]) (map[string]any, error) { return nil, nil })
}

// Examples returns the ssh and discord modules.
func Examples() []sdk.Module {
	return []sdk.Module{
		{Manifest: example("ssh"), Nodes: map[string]sdk.Node{"exec": Idle[ssh]()}},
		{Manifest: example("discord"), Nodes: map[string]sdk.Node{"send_message": Idle[discord]()}},
	}
}

func example(module string) []byte {
	b, err := spec.FS.ReadFile("examples/" + module + ".manifest.json")
	if err != nil {
		panic(err) // the file is part of the binary
	}
	return b
}

// Catalog returns a catalog of the examples and any modules that a test adds.
func Catalog(t testing.TB, more ...sdk.Module) *catalog.Catalog {
	t.Helper()
	c, err := catalog.New(append(Examples(), more...)...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
