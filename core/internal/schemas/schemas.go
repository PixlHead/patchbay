// Package schemas reads JSON and checks it against the schemas in spec/.
package schemas

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"sync"

	"github.com/PixlHead/patchbay/spec"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

const base = "https://example.invalid/"

// Workflow and Manifest are the two schemas of the contract: the document itself
// and the compiled form. They are part of the binary, so a fault in one is a bug.
var (
	Workflow = load("schema/workflow.schema.json")
	Manifest = load("schema/node-manifest.schema.json")
)

// Contract is one of the schemas in spec/.
type Contract struct {
	Doc    map[string]any
	Schema *jsonschema.Schema
}

func load(name string) func() Contract {
	return sync.OnceValue(func() Contract {
		b, err := spec.FS.ReadFile(name)
		if err != nil {
			panic(err)
		}
		var doc map[string]any
		if err := Decode(b, &doc); err != nil {
			panic(fmt.Sprintf("%s: %v", name, err))
		}
		s, err := Compile(doc)
		if err != nil {
			panic(fmt.Sprintf("%s: %v", name, err))
		}
		return Contract{doc, s}
	})
}

// Decode reads one JSON value. It refuses a key that appears twice, which other
// readers may resolve differently, and keeps numbers as json.Number, so that a
// large one is not rounded.
func Decode(b []byte, v any) error {
	return jsonv2.UnmarshalRead(bytes.NewReader(b), v, jsonv2.WithUnmarshalers(
		jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, v *any) error {
			if d.PeekKind() == '0' { // any number
				n, err := d.ReadValue()
				*v = json.Number(n)
				return err
			}
			return errors.ErrUnsupported
		})))
}

// Compile checks a schema against draft 2020-12 and gets it ready for use. The
// schema can refer to its own parts only, never to a file or an address.
func Compile(doc map[string]any) (*jsonschema.Schema, error) {
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(noLoader{})
	const url = base + "schema.json"
	if err := c.AddResource(url, doc); err != nil {
		return nil, err
	}
	return c.Compile(url)
}

type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("a schema may not refer to %s", url)
}

var english = message.NewPrinter(language.English)

// Text is the validator's own message for one error, without its causes.
func Text(e *jsonschema.ValidationError) string { return e.ErrorKind.LocalizedString(english) }
