// Package sdktest runs a node in a test, the way the engine runs it.
package sdktest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/sdk/manifest"
)

// Call is what the node is given.
type Call struct {
	Params      any                          // written as JSON; nil for none
	Credentials map[string]map[string]string // slot -> field -> value
	Key         string                       // the idempotency key; "test-run/step" when empty
}

// Result is what came back.
type Result struct {
	Output                []byte     // JSON; nil when the node failed
	Err                   *sdk.Error // nil when it worked
	Stdout, Stderr, Notes string     // what it logged
}

const (
	lastResort = 10 * time.Minute // the time limit of a node whose manifest has none
	shortest   = 8                // the engine's filter skips values with fewer characters
)

// grace is how long the engine waits for a node after its context has ended.
var grace = 10 * time.Second

// Run calls one node of a module and returns its result. As in the engine, defaults of
// the manifest are filled in, and the context has the manifest's time limit unless it
// already has a deadline.
//
// The test fails if the node does not agree with its manifest, if a parameter is
// missing or unknown, if the value of a credential is in the output, the error or the
// log, or if the node does not return within 10 seconds after ctx has ended. To test
// that last point, cancel ctx while the node is busy, for example from a fake server
// that then never answers.
//
// The values are not checked against the manifest's JSON Schemas, because this module
// uses the standard library only.
func Run(ctx context.Context, t testing.TB, m sdk.Module, name string, call Call) Result {
	t.Helper()
	var mf manifest.Manifest
	if err := json.Unmarshal(m.Manifest, &mf); err != nil {
		t.Fatalf("the manifest: %v", err)
	}
	i := slices.IndexFunc(mf.Nodes, func(n manifest.Node) bool { return n.Name == name })
	node, ok := m.Nodes[name]
	if i < 0 || !ok {
		t.Fatalf("there is no node %q in both the manifest and Module.Nodes", name)
	}
	n := mf.Nodes[i]
	if err := node.Check(n, mf.CredentialTypes); err != nil {
		t.Fatalf("%s does not agree with its manifest:\n%v", name, err)
	}

	var stdout, stderr, notes buffer
	request := sdk.Request{
		Params:      withDefaults(t, n, call.Params),
		Credentials: map[string][]byte{},
		Key:         call.Key,
		Log:         &sdk.Log{Stdout: &stdout, Stderr: &stderr, Notes: &notes},
	}
	if request.Key == "" {
		request.Key = "test-run/step"
	}
	for slot, fields := range call.Credentials {
		b, err := json.Marshal(fields)
		if err != nil {
			t.Fatalf("the credential for %s cannot be written as JSON", slot)
		}
		request.Credentials[slot] = b
	}
	secrets := secretsOf(t, call.Credentials)

	if _, has := ctx.Deadline(); !has {
		limit := time.Duration(n.DefaultTimeout)
		if limit == 0 {
			limit = lastResort
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	type answer struct {
		output []byte
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		output, err := node.Run(ctx, request)
		answered <- answer{output, err}
	}()
	var a answer
	select {
	case a = <-answered:
	case <-ctx.Done():
		select {
		case a = <-answered:
		case <-time.After(grace):
			t.Fatalf("%s is still running %v after its context ended", name, grace)
		}
	}

	r := Result{Output: a.output, Stdout: stdout.String(), Stderr: stderr.String(), Notes: notes.String()}
	if a.err != nil {
		r.Err = a.err.(*sdk.Error) // Node.Run promises this
	}
	for _, leak := range leaks(r, secrets) {
		t.Errorf("%s: %s", name, leak)
	}
	return r
}

// withDefaults fills in the manifest's defaults, as the engine does before it stores the
// step's input.
func withDefaults(t testing.TB, n manifest.Node, given any) []byte {
	t.Helper()
	with := map[string]json.RawMessage{}
	if given != nil {
		b, err := json.Marshal(given)
		if err == nil {
			err = json.Unmarshal(b, &with)
		}
		if err != nil {
			t.Fatalf("the parameters are not a JSON object: %v", err)
		}
	}
	properties, _ := n.Params["properties"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		schema, _ := properties[name].(map[string]any)
		value, has := schema["default"]
		if _, set := with[name]; set || !has {
			continue
		}
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("the default of %s: %v", name, err)
		}
		with[name] = b
	}
	required, _ := n.Params["required"].([]any)
	for _, r := range required {
		if name, _ := r.(string); with[name] == nil {
			t.Fatalf("%s needs the parameter %q", n.Name, name)
		}
	}
	if n.Params["additionalProperties"] == false && n.Params["patternProperties"] == nil {
		for _, name := range slices.Sorted(maps.Keys(with)) {
			if _, known := properties[name]; !known {
				t.Fatalf("%s has no parameter %q", n.Name, name)
			}
		}
	}
	b, err := json.Marshal(with)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// secret is a text that may not come out of the node, and where it is from.
type secret struct{ from, text string }

// secretsOf lists every value and, as the engine's filter does, every line of a value
// that has several, such as a private key.
func secretsOf(t testing.TB, credentials map[string]map[string]string) []secret {
	t.Helper()
	var all []secret
	for _, slot := range slices.Sorted(maps.Keys(credentials)) {
		for _, field := range slices.Sorted(maps.Keys(credentials[slot])) {
			value, from := credentials[slot][field], slot+"."+field
			if value == "" {
				continue
			}
			if len(value) < shortest {
				t.Fatalf("the test value of %s is too short to look for: use at least %d characters", from, shortest)
			}
			all = append(all, secret{from, value})
			for line := range strings.Lines(value) {
				if line = strings.TrimSpace(line); len(line) >= shortest && line != value {
					all = append(all, secret{"a line of " + from, line})
				}
			}
		}
	}
	return all
}

// leaks says where a secret came out, without showing it.
func leaks(r Result, secrets []secret) []string {
	places := []struct{ name, text string }{{"stdout", r.Stdout}, {"stderr", r.Stderr}, {"notes", r.Notes}}
	if r.Err != nil {
		places = append(places, struct{ name, text string }{"error", r.Err.Code + "\n" + r.Err.Message})
	}
	if r.Output != nil {
		// Read back, because JSON writes a line break as \n.
		var v any
		text := string(r.Output)
		if json.Unmarshal(r.Output, &v) == nil {
			text += "\n" + strings.Join(texts(v), "\n")
		}
		places = append(places, struct{ name, text string }{"output", text})
	}
	var found []string
	for _, p := range places {
		for _, s := range secrets {
			if strings.Contains(p.text, s.text) {
				found = append(found, fmt.Sprintf("%s is in the %s", s.from, p.name))
			}
		}
	}
	return found
}

// texts returns every string in a JSON value, names included.
func texts(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var all []string
		for _, x := range v {
			all = append(all, texts(x)...)
		}
		return all
	case map[string]any:
		var all []string
		for k, x := range v {
			all = append(append(all, k), texts(x)...)
		}
		return all
	}
	return nil
}

// buffer can be written to by several goroutines, and by a node that was abandoned.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}
