package definition

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Read reads a definition that was saved earlier, with its defaults. It does not check it,
// because the definition may no longer pass.
func Read(stored []byte) (*Workflow, error) {
	w := new(Workflow)
	if err := schemas.Decode(stored, w); err != nil {
		return nil, err
	}
	w.setDefaults()
	return w, nil
}

// inputPath is what a problem with a run's input names as its place.
const inputPath = "input"

// RunInput gives the input that a run is stored with: the defaults of the top-level fields
// filled in, and the result checked against the workflow's schema for it. An input that is
// wrong gives an error of type Problems. So does one whose check would take too much work.
func (w *Workflow) RunInput(b []byte) ([]byte, error) { return w.WebhookInput(Trigger{}, b) }

// WebhookInput gives the input of a run that a webhook starts, in the same way. A field of the
// trigger's own input wins over the same field of the call.
func (w *Workflow) WebhookInput(t Trigger, b []byte) ([]byte, error) {
	var doc any
	if err := schemas.Decode(b, &doc); err != nil {
		p := decodeProblem(b, nil, err)
		p.Path = inputPath
		return nil, Problems{p}
	}
	input, ok := doc.(map[string]any)
	if !ok {
		return nil, Problems{{Path: inputPath, Rule: RuleSchema, Message: "must be a JSON object"}}
	}
	maps.Copy(input, t.Input)
	return w.runInput(input)
}

// QueryInput writes the query of a call without a body as JSON, with every value as a text. A
// name may not come twice, as in a body. An error is of type Problems.
func QueryInput(query string) ([]byte, error) {
	wrong := func(format string, args ...any) ([]byte, error) {
		return nil, Problems{{Path: inputPath, Rule: RuleSchema, Message: "the query " + fmt.Sprintf(format, args...)}}
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return wrong("cannot be read: %v", err)
	}
	input := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if len(values[name]) > 1 {
			return wrong("has %q more than once", name)
		}
		input[name] = values[name][0]
		if !utf8.ValidString(name) || !utf8.ValidString(input[name]) {
			return wrong("has a text that is not UTF-8: %q", name)
		}
	}
	return json.Marshal(input)
}

// TriggerInput gives the input of a run that a schedule starts, in the same way.
func (w *Workflow) TriggerInput(t Trigger) ([]byte, error) {
	input := maps.Clone(t.Input)
	if input == nil {
		input = map[string]any{}
	}
	return w.runInput(input)
}

// runInput fills in the defaults in input itself.
func (w *Workflow) runInput(input map[string]any) ([]byte, error) {
	properties, _ := w.Input["properties"].(map[string]any)
	for name, p := range properties {
		p, _ := p.(map[string]any)
		fallback, has := p["default"]
		if _, given := input[name]; has && !given {
			input[name] = fallback
		}
	}
	// Under a name of its own, or a field called steps would be taken for the workflow's.
	problems := checkValues(map[string]any{inputPath: input}, hardToRead)
	for i := range problems {
		problems[i].Path = inputPath
		problems[i].Field = strings.TrimPrefix(strings.TrimPrefix(problems[i].Field, inputPath), ".")
	}
	if len(problems) == 0 && w.Input != nil {
		schema, anchored, err := schemas.CompileParts(w.Input)
		if err != nil {
			return nil, err
		}
		if err := new(meter).checkMetered(schema, anchored, input); err != nil {
			if errors.Is(err, errTooMuchWork) {
				return nil, Problems{{Path: inputPath, Rule: RuleSchema, Message: "checking it takes too much work"}}
			}
			failure, ok := errors.AsType[*jsonschema.ValidationError](err)
			if !ok {
				return nil, err
			}
			for _, f := range explain(failure, nil, nil) {
				problems = append(problems, Problem{Path: inputPath, Field: fieldOf(f.at), Rule: RuleSchema, Message: f.message})
			}
			slices.SortFunc(problems, func(a, b Problem) int {
				return cmp.Or(cmp.Compare(a.Field, b.Field), cmp.Compare(a.Message, b.Message))
			})
		}
	}
	if len(problems) > 0 {
		return nil, slices.Compact(problems)
	}
	return json.Marshal(input)
}
