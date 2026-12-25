package credentials

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// check reads the JSON of a credential: an object with a text for each field, and only
// fields that the type lists. The type's schema may leave both of these open, but the
// filter knows only texts, and a node only the fields that are listed.
//
// The errors never quote the input. What is in the wrong place may be the secret, a
// name included, so they name only fields that the type lists.
func check(t catalog.CredentialType, b []byte) (map[string]string, error) {
	var doc any
	if err := schemas.Decode(b, &doc); err != nil {
		if s, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
			return nil, fmt.Errorf("it is not valid JSON, or has a name twice, near byte %d", s.ByteOffset)
		}
		return nil, errors.New("it is not valid JSON")
	}
	object, ok := doc.(map[string]any)
	if !ok {
		return nil, errors.New("it is not a JSON object")
	}
	for name := range object {
		if !slices.Contains(t.Fields, name) {
			return nil, fmt.Errorf("it has a field that the type %s does not list. The type has: %s", t.Ref, strings.Join(t.Fields, ", "))
		}
	}
	value := map[string]string{}
	for _, field := range t.Fields {
		v, set := object[field]
		if !set {
			continue
		}
		if value[field], ok = v.(string); !ok {
			return nil, fmt.Errorf("the field %q is not a string", field)
		}
	}
	if err := t.Schema.Validate(doc); err != nil {
		return nil, errors.New(explain(t, err))
	}
	return value, nil
}

// explain says what does not fit, without the validator's own words: some of them quote
// the value.
func explain(t catalog.CredentialType, err error) string {
	var found []string
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		for _, c := range e.Causes {
			walk(c)
		}
		if len(e.Causes) > 0 {
			return
		}
		if r, ok := e.ErrorKind.(*kind.Required); ok {
			for _, field := range r.Missing {
				found = append(found, fmt.Sprintf("the field %q is missing", field))
			}
			return
		}
		what := "it"
		if len(e.InstanceLocation) > 0 {
			what = fmt.Sprintf("the field %q", e.InstanceLocation[0])
		}
		found = append(found, fmt.Sprintf("%s breaks the rule %q of the type %s", what, strings.Join(e.ErrorKind.KeywordPath(), "/"), t.Ref))
	}
	if e, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
		walk(e)
	}
	if len(found) == 0 {
		return "it does not fit the type " + t.Ref
	}
	slices.Sort(found)
	return strings.Join(slices.Compact(found), "; ")
}
