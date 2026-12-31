package definition

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/core/internal/text"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// checkSchema is the first stage.
func checkSchema(doc any) Problems {
	contract := schemas.Workflow()
	err := contract.Schema.Validate(doc)
	if err == nil {
		return nil
	}
	failure, ok := errors.AsType[*jsonschema.ValidationError](err)
	if !ok {
		return Problems{{Path: workflowPath, Rule: RuleSchema, Message: err.Error()}}
	}
	var problems Problems
	for _, f := range explain(failure, contract.Doc, doc) {
		p := Problem{Rule: f.rule, Message: f.message}
		p.Path, p.Field = locate(doc, f.at)
		if !slices.Contains(problems, p) {
			problems = append(problems, p)
		}
	}
	slices.SortStableFunc(problems, func(a, b Problem) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Field, b.Field))
	})
	return problems
}

// forms says in words what the patterns in the schema ask for.
var forms = map[string]string{
	"/$defs/duration":                         "a duration, such as 30s, 5m, 12h or 3d",
	"/$defs/step_id":                          "an id: use lowercase letters, digits and underscores, and start with a letter",
	"/$defs/workflow_id":                      "an id: use lowercase letters, digits, underscores and dashes, and start with a letter",
	"/$defs/credential_name":                  "the name of a credential: use lowercase letters, digits and underscores, start with a letter, and use at most 63 characters",
	"/$defs/node_ref":                         "a node: write module.node, such as ssh.exec",
	"/$defs/expression":                       "an expression: write ${...}",
	"/$defs/trigger_schedule/properties/cron": "a schedule: write five fields, such as 0 2 * * *",
}

// fault is one error of the validator, in words.
type fault struct {
	at      []string
	rule    string
	message string
}

// A document of a megabyte can have a hundred thousand errors, and a text of a megabyte in one
// of them. Nobody reads more than this, and putting it all in words would take minutes.
const (
	mostFaults   = 1000
	longestFault = 2000 // bytes
)

// explain turns the validator's tree of errors into the ones worth reading, up to mostFaults.
// schema and doc are the whole schema and the whole document. They are nil for a
// node's parameters, which have none of the special cases.
func explain(e *jsonschema.ValidationError, schema map[string]any, doc any) []fault {
	left := mostFaults
	return explainUpTo(&left, e, schema, doc)
}

func explainUpTo(left *int, e *jsonschema.ValidationError, schema map[string]any, doc any) []fault {
	one := func(format string, args ...any) []fault {
		return []fault{{at: e.InstanceLocation, rule: RuleSchema, message: text.Cut(fmt.Sprintf(format, args...), longestFault)}}
	}
	if len(e.Causes) == 0 {
		*left--
	}
	var below []fault
	for _, c := range e.Causes {
		if *left <= 0 {
			break
		}
		if _, ok := c.ErrorKind.(*kind.PropertyNames); ok {
			c.InstanceLocation = ownerOfName(e, c)
		}
		below = append(below, explainUpTo(left, c, schema, doc)...)
	}
	switch k := e.ErrorKind.(type) {
	case *kind.FalseSchema:
		return unexpected(e, schema, doc)
	case *kind.Not:
		if strings.Contains(e.SchemaURL, "/step_switch/") {
			return one(`the id "default" is reserved for the default branch`)
		}
		if strings.Contains(e.SchemaURL, "/step_node/") {
			return []fault{{e.InstanceLocation, RuleFromAgent, `only a tool of an agent can hand a parameter to the model`}}
		}
		return one("this value is not allowed here")
	case *kind.OneOf:
		if strings.Contains(e.SchemaURL, "/step_wait") {
			return one(`give either "for" or "until", and only one of them`)
		}
		if len(k.Subschemas) > 0 {
			return one("fits more than one of the forms allowed here")
		}
		return either(e, below)
	case *kind.AnyOf:
		return either(e, below)
	case *kind.PropertyNames:
		return one("%q is not an allowed name", k.Property)
	case *kind.Required:
		return one("%s missing", list(k.Missing))
	case *kind.AdditionalProperties:
		return one("%s not allowed here", list(k.Properties))
	case *kind.MinItems:
		return one("needs at least %d, has %d", k.Want, k.Got)
	case *kind.Pattern:
		for def, form := range forms {
			if strings.HasSuffix(e.SchemaURL, def) {
				return one("%q is not %s", k.Got, form)
			}
		}
	case *kind.MinLength:
		if k.Got == 0 {
			return one("must not be empty")
		}
	}
	if len(below) > 0 || len(e.Causes) > 0 {
		return below
	}
	return one("%s", schemas.Text(e))
}

var ownName = regexp.MustCompile(`/properties/([\w-]+)/propertyNames$`)

// ownerOfName finds the object that has a name it may not have. The validator
// overwrites that place as it goes on, so that it can point into another step. The
// place of the error around it is right, and is the object itself or just above it.
func ownerOfName(around, e *jsonschema.ValidationError) []string {
	at := slices.Clone(around.InstanceLocation)
	if m := ownName.FindStringSubmatch(e.SchemaURL); m != nil && len(e.InstanceLocation) == len(at)+1 {
		at = append(at, m[1])
	}
	return at
}

// list writes names as in: "a" is, or "a", "b" are.
func list(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	verb := " is"
	if len(names) > 1 {
		verb = " are"
	}
	return strings.Join(quoted, ", ") + verb
}

// either joins the reasons why none of several forms fits.
func either(e *jsonschema.ValidationError, below []fault) []fault {
	var reasons []string
	for _, f := range below {
		if !slices.Contains(reasons, f.message) {
			reasons = append(reasons, f.message)
		}
	}
	return []fault{{e.InstanceLocation, RuleSchema, text.Cut(strings.Join(reasons, "; or "), longestFault)}}
}

// unexpected explains a field that may not be there. When a step breaks a rule of
// its type, the validator also reports every field that belongs to the type,
// because it gave up on the type before it had looked at them. Those are left out.
func unexpected(e *jsonschema.ValidationError, schema map[string]any, doc any) []fault {
	last := len(e.InstanceLocation) - 1
	if schema == nil || last < 0 {
		return []fault{{e.InstanceLocation, RuleSchema, "is not allowed here"}}
	}
	field, owner := e.InstanceLocation[last], e.InstanceLocation[:last]
	what := "step"
	if strings.Contains(e.SchemaURL, "/$defs/trigger") {
		what = "trigger"
	}
	defs := schema["$defs"].(map[string]any)
	fields := func(def string) map[string]any {
		d, _ := defs[def].(map[string]any)
		p, _ := d["properties"].(map[string]any)
		return p
	}
	m, _ := lookup(doc, owner).(map[string]any)
	typ, _ := m["type"].(string)
	known := maps.Clone(fields(what))
	if own := fields(what + "_" + typ); own != nil {
		maps.Copy(known, own)
	} else {
		// The type itself is wrong, so any field of any type may be meant.
		typ = ""
		for name := range defs {
			if strings.HasPrefix(name, what+"_") {
				maps.Copy(known, fields(name))
			}
		}
	}
	if allowed, isKnown := known[field]; isKnown && allowed != false {
		return nil
	}
	if typ == "" {
		return []fault{{owner, RuleSchema, fmt.Sprintf("%q is not a field of any %s", field, what)}}
	}
	return []fault{{owner, RuleSchema, fmt.Sprintf("%q is not a field of %s %s", field, article(typ), what)}}
}

func article(word string) string {
	if strings.ContainsRune("aeiou", rune(word[0])) {
		return "an " + word
	}
	return "a " + word
}
