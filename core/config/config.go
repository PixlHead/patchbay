// Package config reads the engine's config file, as docs/design/engine-config.md describes.
//
// No error quotes a value from the file, in case someone wrote a secret there all the same.
package config

import (
	"bytes"
	"cmp"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/core/policy"
	"github.com/PixlHead/patchbay/core/run"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// Config is what the file says, with the defaults for what it leaves out.
type Config struct {
	Policy   *policy.Policy // nil if the file says nothing about it. One without rules is not nil
	Notifier *Notifier      // nil: no pings are sent
	CatchUp  definition.CatchUp
	Restarts int32
	Listen   string // where webhooks are received; empty for nowhere
}

// Notifier is where the engine's own pings go.
type Notifier struct {
	Credential string `json:"credential"`
	WebURL     string `json:"web_url"` // for links to the web interface; may be empty
}

// Default is the config without a file.
func Default() *Config {
	return &Config{CatchUp: definition.DefaultCatchUp, Restarts: run.DefaultRestarts}
}

// Read reads the file. The error lists everything that is wrong, one line each, with the file and
// the key.
func Read(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, faults := parse(b)
	if len(faults) > 0 {
		lines := make([]string, len(faults))
		for i, f := range faults {
			lines[i] = path + ": " + f
		}
		return nil, errors.New(strings.Join(lines, "\n"))
	}
	return c, nil
}

func parse(b []byte) (*Config, []string) {
	var doc any
	if err := schemas.Decode(b, &doc); err != nil {
		if s, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
			read := b[:min(max(s.ByteOffset, 0), int64(len(b)))]
			return nil, []string{fmt.Sprintf("line %d: %s", 1+bytes.Count(read, []byte("\n")), named(slices.Collect(s.JSONPointer.Tokens()), s.Err.Error()))}
		}
		return nil, []string{"is not valid JSON"}
	}
	if err := schemas.Config().Schema.Validate(doc); err != nil {
		failure, ok := errors.AsType[*jsonschema.ValidationError](err)
		if !ok {
			return nil, []string{"does not fit the schema"}
		}
		faults := explain(failure)
		slices.Sort(faults)
		return nil, slices.Compact(faults)
	}
	var file struct {
		Policy   json.RawMessage `json:"policy"`
		Notifier *Notifier       `json:"notifier"`
		Defaults struct {
			CatchUp  *definition.CatchUp `json:"catch_up"`
			Restarts *int32              `json:"restarts"`
		} `json:"defaults"`
		Webhooks struct {
			Listen string `json:"listen"`
		} `json:"webhooks"`
	}
	// The schema takes 3.0 for a whole number, and one of any length.
	if err := schemas.Decode(b, &file); err != nil {
		if s, ok := errors.AsType[*jsonv2.SemanticError](err); ok {
			return nil, []string{wrong(slices.Collect(s.JSONPointer.Tokens()))}
		}
		return nil, []string{"cannot be read"}
	}
	c := Default()
	c.Notifier, c.Listen = file.Notifier, file.Webhooks.Listen
	c.CatchUp = *cmp.Or(file.Defaults.CatchUp, &c.CatchUp)
	c.Restarts = *cmp.Or(file.Defaults.Restarts, &c.Restarts)
	if file.Policy != nil {
		p, err := policy.Read(file.Policy)
		if err != nil {
			return nil, []string{"policy: " + err.Error()}
		}
		c.Policy = p
	}
	return c, nil
}

// forms says what each value must be. The others are objects.
var forms = map[string]string{
	"config_version":            `"v1alpha1"`,
	"policy.require_approval.*": `"always" or "agents"`,
	"policy.approval_timeout":   "a duration, such as 30m, 24h or 3d",
	"notifier.credential":       "the name of a stored credential: lowercase letters, digits and underscores, a letter first, and at most 63 characters",
	"notifier.web_url":          "an address that begins with http:// or https://, without a user, a password, a query or a fragment, and with at most 300 characters",
	"defaults.catch_up":         `a plain whole number above 0, "none" or "unlimited"`,
	"defaults.restarts":         "a plain whole number from 0 to 20",
	"webhooks.listen":           "an address with a port, such as 127.0.0.1:8080",
}

// wrong is the message for a value that is not what it must be.
func wrong(at []string) string {
	key := strings.Join(at, ".")
	if len(at) > 2 { // the name of a capability, which has a dot in it
		key = strings.Join(at[:2], ".") + ".*"
	}
	form, ok := forms[key]
	if !ok {
		form = "a JSON object"
	}
	return named(at, "must be "+form)
}

func named(at []string, message string) string {
	if len(at) == 0 {
		return message
	}
	return strings.Join(at, ".") + ": " + message
}

// explain turns the validator's tree of errors into one line for each value that is wrong.
func explain(e *jsonschema.ValidationError) (faults []string) {
	at := e.InstanceLocation
	switch k := e.ErrorKind.(type) {
	case *kind.Required:
		for _, key := range k.Missing {
			faults = append(faults, named(append(slices.Clone(at), key), "is missing"))
		}
		return faults
	case *kind.AdditionalProperties:
		for _, key := range k.Properties {
			faults = append(faults, named(at, fmt.Sprintf("there is no key %q here, only %s", key, strings.Join(keysAt(at), ", "))))
		}
		return faults
	}
	if _, either := e.ErrorKind.(*kind.OneOf); either || len(e.Causes) == 0 {
		return []string{wrong(at)}
	}
	for _, c := range e.Causes {
		faults = append(faults, explain(c)...)
	}
	return faults
}

// keysAt lists the keys that the schema has for the object at this place.
func keysAt(at []string) []string {
	schema := schemas.Config().Doc
	properties := func() map[string]any {
		if ref, ok := schema["$ref"].(string); ok {
			defs := schemas.Config().Doc["$defs"].(map[string]any)
			schema = defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		}
		p, _ := schema["properties"].(map[string]any)
		return p
	}
	for _, key := range at {
		schema = properties()[key].(map[string]any)
	}
	return slices.Sorted(maps.Keys(properties()))
}
