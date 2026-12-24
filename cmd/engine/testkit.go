//go:build testkit

package main

import (
	"github.com/PixlHead/patchbay/nodes/testkit"
	"github.com/PixlHead/patchbay/sdk"
)

// testModules adds the nodes for the engine's own tests. One of them kills the worker.
func testModules() []sdk.Module { return []sdk.Module{testkit.Module()} }
