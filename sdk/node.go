package sdk

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"reflect"
	"runtime/debug"

	"github.com/PixlHead/patchbay/sdk/manifest"
)

// Module is what a node package hands to the engine.
type Module struct {
	Manifest []byte          // the embedded manifest.json
	Nodes    map[string]Node // by the name each one has in the manifest
}

// Call is what a node receives for one attempt at one step.
type Call[P, C any] struct {
	Params      P      // resolved, defaults filled in, checked against the manifest
	Credentials C      // one field per slot; None for a node without credentials
	Key         string // the idempotency key, the same on every attempt
	Log         *Log   // feeds step_logs
}

// None stands for no parameters, no credentials or no output.
type None struct{}

// Node is one node, ready for the engine. Make it with New.
type Node struct {
	run   func(context.Context, Request) ([]byte, error)
	check func(manifest.Node, map[string]manifest.CredentialType) error
}

// Request is a call before its types are known. Node authors do not need it.
type Request struct {
	Params      []byte            // JSON
	Credentials map[string][]byte // slot -> JSON
	Key         string
	Log         *Log
}

// maxOutput is how much JSON a node may return.
const maxOutput = 4 << 20

// New makes a node from a function. P, C and O are the types of its parameters, its
// credentials and its output:
//
//   - P is a struct with a field for each parameter in the manifest, or a map.
//   - C is a struct with a field for each credential slot. Each of these is a struct of
//     its own, with a Secret for each field of the credential type.
//   - O is a struct with a field for each output in the manifest, or a map.
//
// The names are those of encoding/json, upper and lower case included. The engine
// compares them with the manifest when it starts.
//
// One node serves many steps at once, so the function must be safe to call
// concurrently. It must return soon after its context ends. A goroutine that it starts
// needs its own recover: a panic there ends the whole worker.
func New[P, C, O any](run func(context.Context, Call[P, C]) (O, error)) Node {
	if run == nil {
		return Node{}
	}
	return Node{
		run: func(ctx context.Context, r Request) ([]byte, error) {
			call := Call[P, C]{Key: r.Key, Log: r.Log}
			if err := decode(r.Params, &call.Params); err != nil {
				return nil, &Error{Code: codeBadParams, Message: "the parameters do not fit the node: " + err.Error(), cause: err}
			}
			if err := decodeCredentials(r.Credentials, &call.Credentials); err != nil {
				return nil, err
			}
			out, err := run(ctx, call)
			if err != nil {
				return nil, fromNode(err)
			}
			return encode(out)
		},
		check: func(n manifest.Node, types map[string]manifest.CredentialType) error {
			return check(reflect.TypeFor[P](), reflect.TypeFor[C](), reflect.TypeFor[O](), n, types)
		},
	}
}

// Run is for the engine. It decodes the request, calls the node and encodes its output.
// The error, if there is one, is always an *Error, as the step should record it, except
// that the caller knows better once the context has ended. A panic becomes an error,
// and its stack goes to the log.
func (n Node) Run(ctx context.Context, r Request) (output []byte, err error) {
	r.Log = r.Log.complete()
	defer func() {
		if p := recover(); p != nil {
			output, err = nil, &Error{Code: codePanic, Message: fmt.Sprintf("the node panicked: %v", p)}
			r.Log.Printf("panic: %v\n%s", p, debug.Stack())
		}
	}()
	return n.run(ctx, r)
}

// Check is for the engine. It compares the types of the node with the manifest, and
// returns every difference, joined with errors.Join.
func (n Node) Check(m manifest.Node, types map[string]manifest.CredentialType) error {
	if n.check == nil {
		return errNoFunction
	}
	return n.check(m, types)
}

// format is how values cross between JSON and Go: as encoding/json does it, but with
// exact names, and with an empty list or object where a slice or map is nil.
var format = jsonv2.JoinOptions(
	json.DefaultOptionsV1(),
	jsonv2.MatchCaseInsensitiveNames(false),
	jsonv2.FormatNilSliceAsNull(false),
	jsonv2.FormatNilMapAsNull(false),
	jsontext.EscapeForHTML(false),
)

func decode(b []byte, v any) error {
	if len(b) == 0 {
		return nil
	}
	return jsonv2.Unmarshal(b, v, format)
}

// decodeCredentials fills in one field per slot. The errors of the JSON package can
// quote what they could not read, so they are left out.
func decodeCredentials(slots map[string][]byte, v any) error {
	names, _, _ := fields(reflect.TypeOf(v).Elem())
	if len(names) != len(slots) {
		return &Error{Code: codeBadCredential, Message: fmt.Sprintf("the node takes %d credentials and was given %d", len(names), len(slots))}
	}
	target := reflect.ValueOf(v).Elem()
	for name, field := range names {
		b, bound := slots[name]
		if !bound {
			return &Error{Code: codeBadCredential, Message: fmt.Sprintf("there is no credential for the slot %q", name)}
		}
		if err := decode(b, target.FieldByIndex(field.Index).Addr().Interface()); err != nil {
			return &Error{Code: codeBadCredential, Message: fmt.Sprintf("the credential for the slot %q does not fit the node", name)}
		}
	}
	return nil
}

func encode(out any) ([]byte, error) {
	b, err := jsonv2.Marshal(out, format)
	switch {
	case err != nil:
		return nil, &Error{Code: codeBadOutput, Message: "the output cannot be written as JSON: " + err.Error(), cause: err}
	case b[0] != '{':
		return nil, &Error{Code: codeBadOutput, Message: "the output is not a JSON object"}
	case len(b) > maxOutput:
		return nil, &Error{Code: codeBadOutput, Message: fmt.Sprintf("the output has %d bytes, and the limit is %d", len(b), maxOutput)}
	}
	return b, nil
}
