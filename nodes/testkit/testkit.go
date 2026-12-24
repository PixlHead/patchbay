// Package testkit provides nodes for the engine's own tests: echo, fail, sleep and
// crash. They need no network. Crash kills the worker, so the engine only has them when
// it is built with the tag testkit.
package testkit

import (
	"context"
	_ "embed"
	"encoding/json"
	"os"
	"time"

	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/sdk/manifest"
)

//go:embed manifest.json
var manifestJSON []byte

// Module returns the nodes of this package.
func Module() sdk.Module {
	return sdk.Module{
		Manifest: manifestJSON,
		Nodes: map[string]sdk.Node{
			"echo":  sdk.New(echo),
			"fail":  sdk.New(fail),
			"sleep": sdk.New(sleep),
			"crash": sdk.New(crash),
		},
	}
}

// object keeps each value as it was written, so that echo changes no number.
type object map[string]json.RawMessage

func echo(_ context.Context, call sdk.Call[object, sdk.None]) (object, error) {
	return call.Params, nil
}

type failure struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

func fail(_ context.Context, call sdk.Call[failure, sdk.None]) (sdk.None, error) {
	p := call.Params
	if p.Retryable {
		return sdk.None{}, sdk.Retry(p.Code, "%s", p.Message)
	}
	return sdk.None{}, sdk.Fail(p.Code, "%s", p.Message)
}

type nap struct {
	For manifest.Duration `json:"for"`
}

func sleep(ctx context.Context, call sdk.Call[nap, sdk.None]) (sdk.None, error) {
	timer := time.NewTimer(time.Duration(call.Params.For))
	defer timer.Stop()
	select {
	case <-timer.C:
		return sdk.None{}, nil
	case <-ctx.Done():
		return sdk.None{}, ctx.Err()
	}
}

// CrashCode is the exit code of a worker that the crash node ended.
const CrashCode = 70

func crash(context.Context, sdk.Call[sdk.None, sdk.None]) (sdk.None, error) {
	os.Exit(CrashCode) // no deferred call runs, and no result is reported
	return sdk.None{}, nil
}
