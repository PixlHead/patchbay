// Package sdk is what a node author imports.
//
// A node is a function that receives a [Call] and returns an output or an error made
// with [Fail] or [Retry]. [New] turns the function into a [Node], and a node package
// hands its nodes to the engine as a [Module], next to its manifest. The manifest types
// are in sdk/manifest, and sdk/sdktest runs a node in a test. The reasons behind all of
// this are in docs/design/node-interface.md.
package sdk
