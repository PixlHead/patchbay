package sdk

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/PixlHead/patchbay/sdk/manifest"
)

var errNoFunction = errors.New("it has no function: make the node with sdk.New")

// check compares the Go types of a node with its manifest.
func check(params, credentials, output reflect.Type, n manifest.Node, types map[string]manifest.CredentialType) error {
	var faults []error
	add := func(format string, args ...any) { faults = append(faults, fmt.Errorf(format, args...)) }

	// compare reports the names that only one of the two sides has. where is empty, or
	// says which credential type the names belong to.
	compare := func(what, where string, declared, inGo []string) {
		for _, name := range declared {
			if !slices.Contains(inGo, name) {
				add("the manifest has the %s %q%s, but the Go type does not", what, name, where)
			}
		}
		for _, name := range inGo {
			if !slices.Contains(declared, name) {
				add("the Go type has the %s %q%s, but the manifest does not", what, name, where)
			}
		}
	}
	// open is for the parameters and the output, where a map takes anything.
	open := func(what string, t reflect.Type, schema map[string]any) {
		if t.Kind() == reflect.Map && t.Key().Kind() == reflect.String {
			return
		}
		inGo, ok, err := fields(t)
		if err != nil {
			add("the Go type of the %ss: %w", what, err)
		} else if !ok {
			add("the Go type of the %ss is %s: it must be a struct or a map with string keys", what, t)
		} else {
			compare(what, "", properties(schema), sorted(inGo))
		}
	}
	open("parameter", params, n.Params)

	slots, ok, err := fields(credentials)
	switch {
	case err != nil:
		add("the Go type of the credentials: %w", err)
	case !ok:
		add("the Go type of the credentials is %s: it must be a struct with a field for each slot", credentials)
	default:
		compare("credential slot", "", sorted(n.Credentials), sorted(slots))
		for _, slot := range sorted(slots) {
			name, declared := n.Credentials[slot]
			kind, known := types[name]
			if !declared || !known { // reported above, or by the engine
				continue
			}
			secrets, ok, err := fields(slots[slot].Type)
			if err != nil {
				add("the Go type of the credential slot %q: %w", slot, err)
				continue
			}
			if !ok || slots[slot].Type == secretType {
				add("the Go type of the credential slot %q is %s: it must be a struct with an sdk.Secret for each field", slot, slots[slot].Type)
				continue
			}
			compare("field", fmt.Sprintf(" in the credential type %q", name), properties(kind.Schema), sorted(secrets))
			for _, field := range sorted(secrets) {
				if t := secrets[field].Type; t != secretType {
					add("the field %q of the credential slot %q is a %s in Go: it must be an sdk.Secret", field, slot, t)
				}
			}
		}
	}

	open("output field", output, n.Output)
	return errors.Join(faults...)
}

func sorted[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func properties(schema map[string]any) []string {
	p, _ := schema["properties"].(map[string]any)
	return sorted(p)
}

// fields returns the fields of a struct by the names encoding/json gives them. ok is
// false when t is no struct.
func fields(t reflect.Type) (byName map[string]reflect.StructField, ok bool, err error) {
	if t.Kind() != reflect.Struct {
		return nil, false, nil
	}
	byName = map[string]reflect.StructField{}
	for f := range t.Fields() {
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			// Its fields would count as fields of t, by rules that are not worth repeating here.
			return nil, true, fmt.Errorf("%s is embedded in %s: write its fields out, or give it a name", f.Name, t)
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if _, twice := byName[name]; twice {
			return nil, true, fmt.Errorf("%s has two fields named %q", t, name)
		}
		byName[name] = f
	}
	return byName, true, nil
}
