package definition

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/PixlHead/patchbay/core/internal/schemas"
)

// Stored is a definition in the form it is saved in.
type Stored struct {
	Definition []byte // without its ui blocks, in the fixed form
	SHA256     string // of Definition, in lowercase hex
	Layout     []byte // the ui blocks by step path; nil when there are none
}

// Store takes the ui blocks out of a definition, writes the rest in one fixed form and
// hashes it. So the spacing, the order of the keys and the way a number is written make
// no difference. The form is RFC 8785, but with every digit of a whole number.
// Defaults are not filled in. The definition must have passed Load.
func Store(b []byte) (Stored, error) {
	var doc map[string]any
	if err := schemas.Decode(b, &doc); err != nil {
		return Stored{}, err
	}
	layout := map[string]any{}
	if ui, given := doc["ui"]; given {
		layout["workflow"] = ui
		delete(doc, "ui")
	}
	steps := map[string]any{}
	takeLayout(doc["steps"], "", steps)
	takeLayout(doc["on_failure"], onFailurePath+"/", steps)
	if len(steps) > 0 {
		layout["steps"] = steps
	}
	var s Stored
	var err error
	if s.Definition, err = appendCanonical(nil, doc); err != nil {
		return Stored{}, err
	}
	sum := sha256.Sum256(s.Definition)
	s.SHA256 = hex.EncodeToString(sum[:])
	if len(layout) > 0 {
		s.Layout, err = appendCanonical(nil, layout)
	}
	return s, err
}

// takeLayout moves the ui block of each step in a list, at any depth, into found. A key
// named ui anywhere else is the author's data and stays.
func takeLayout(list any, prefix string, found map[string]any) {
	steps, _ := list.([]any)
	for _, x := range steps {
		step, _ := x.(map[string]any)
		id, _ := step["id"].(string)
		path := prefix + id
		if ui, given := step["ui"]; given {
			found[path] = ui
			delete(step, "ui")
		}
		switch step["type"] {
		case ForeachStep, LoopStep:
			takeLayout(step["steps"], path+"/", found)
		case SwitchStep:
			cases, _ := step["cases"].([]any)
			for _, x := range cases {
				branch, _ := x.(map[string]any)
				id, _ := branch["id"].(string)
				takeLayout(branch["steps"], path+"/"+id+"/", found)
			}
			takeLayout(step["default"], path+"/default/", found)
		}
	}
}

func appendCanonical(b []byte, v any) ([]byte, error) {
	var err error
	switch v := v.(type) {
	case nil:
		return append(b, "null"...), nil
	case bool:
		return fmt.Append(b, v), nil
	case json.Number:
		if tooLarge(string(v)) {
			return nil, fmt.Errorf("%s is too large", v)
		}
		return append(b, canonicalNumber(string(v))...), nil
	case string:
		return jsontext.AppendQuote(b, v)
	case []any:
		b = append(b, '[')
		for i, x := range v {
			if i > 0 {
				b = append(b, ',')
			}
			if b, err = appendCanonical(b, x); err != nil {
				return nil, err
			}
		}
		return append(b, ']'), nil
	case map[string]any:
		b = append(b, '{')
		for i, k := range slices.SortedFunc(maps.Keys(v), byUTF16) {
			if i > 0 {
				b = append(b, ',')
			}
			if b, err = jsontext.AppendQuote(b, k); err != nil {
				return nil, err
			}
			b = append(b, ':')
			if b, err = appendCanonical(b, v[k]); err != nil {
				return nil, err
			}
		}
		return append(b, '}'), nil
	}
	return nil, fmt.Errorf("a %T is not a JSON value", v)
}

// byUTF16 is the order of keys that RFC 8785 asks for.
func byUTF16(a, b string) int {
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}

// TriggersOf reads the triggers of a definition that was saved earlier, with their
// defaults. It does not check them, because the definition may no longer pass.
func TriggersOf(stored []byte) ([]Trigger, error) {
	var w struct {
		Triggers []Trigger `json:"triggers"`
	}
	if err := schemas.Decode(stored, &w); err != nil {
		return nil, err
	}
	for i := range w.Triggers {
		w.Triggers[i].setDefaults()
	}
	return w.Triggers, nil
}

// Modules returns the node modules a definition uses, sorted.
func (w *Workflow) Modules() []string {
	used := map[string]bool{}
	add := func(node string) {
		module, _, _ := strings.Cut(node, ".")
		used[module] = true
	}
	var visit func([]Step)
	visit = func(steps []Step) {
		for _, s := range steps {
			if s.Type == NodeStep {
				add(s.Node)
			}
			for _, t := range s.Tools {
				add(t.Node)
			}
			visit(s.Steps)
			for _, c := range s.Cases {
				visit(c.Steps)
			}
			visit(s.Default)
		}
	}
	visit(w.Steps)
	visit(w.OnFailure)
	return slices.Sorted(maps.Keys(used))
}

// mostUnstorable is how many problems checkStorable reports. A document can have a hundred
// thousand of them, each a thousand lists deep.
const mostUnstorable = 1000

// checkStorable finds what Postgres or the fixed form cannot hold, anywhere in the
// document: \u0000 in a text or a name, and a number that does not fit in 64 bits.
func checkStorable(doc any) Problems { return checkValues(doc, outOfRange) }

// checkValues is checkStorable with another check of the numbers. wrong says what is wrong with
// one, or gives nothing.
func checkValues(doc any, wrong func(string) string) Problems {
	var problems Problems
	var visit func(v any, at []string) // at is only good until it returns
	visit = func(v any, at []string) {
		if len(problems) >= mostUnstorable {
			return
		}
		add := func(at []string, format string, args ...any) {
			p := Problem{Rule: RuleStorable, Message: fmt.Sprintf(format, args...)}
			p.Path, p.Field = locate(doc, at)
			problems = append(problems, p)
		}
		switch v := v.(type) {
		case string:
			if strings.ContainsRune(v, 0) {
				add(at, `contains \u0000, which the database cannot store`)
			}
		case json.Number:
			if why := wrong(string(v)); why != "" {
				add(at, "%s %s", shortened(string(v)), why)
			}
		case []any:
			for i, x := range v {
				visit(x, append(at, strconv.Itoa(i)))
			}
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(v)) {
				if strings.ContainsRune(k, 0) {
					add(at, `the name %q contains \u0000, which the database cannot store`, k)
					continue
				}
				visit(v[k], append(at, k))
			}
		}
	}
	visit(doc, nil)
	slices.SortStableFunc(problems, func(a, b Problem) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Field, b.Field))
	})
	return problems
}

// shortened keeps a number of hundreds of digits from filling a message.
func shortened(n string) string {
	if len(n) > 40 {
		return n[:40] + "..."
	}
	return n
}
