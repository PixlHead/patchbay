package definition

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func workflowWith(t *testing.T, inputSchema string) *Workflow {
	t.Helper()
	w := new(Workflow)
	if err := schemas.Decode([]byte(inputSchema), &w.Input); err != nil {
		t.Fatal(err)
	}
	return w
}

func listOf(n int, item func(int) string) string {
	items := make([]string, n)
	for i := range items {
		items[i] = item(i)
	}
	return "[" + strings.Join(items, ",") + "]"
}

func repeated(n int, item string) string { return listOf(n, func(int) string { return item }) }

func within(deep int, inside string) string {
	return strings.Repeat("[", deep) + inside + strings.Repeat("]", deep)
}

func ofA(n int) string { return `"` + strings.Repeat("a", n) + `"` }

// twice is a schema whose parts each lead to the one before in two ways.
func twice(parts int, how, last string) string {
	defs := []string{`"p0": ` + last}
	for i := range parts {
		defs = append(defs, fmt.Sprintf(`"p%d": {"%s": [{"$ref": "#/$defs/p%d"}, {"$ref": "#/$defs/p%d"}]}`, i+1, how, i, i))
	}
	return fmt.Sprintf(`{"$defs": {%s}, "$ref": "#/$defs/p%d"}`, strings.Join(defs, ", "), parts)
}

func inARow(parts int) string {
	defs := []string{`"p0": {}`}
	for i := range parts {
		defs = append(defs, fmt.Sprintf(`"p%d": {"$ref": "#/$defs/p%d"}`, i+1, i))
	}
	return fmt.Sprintf(`{"$defs": {%s}, "items": {"$ref": "#/$defs/p%d"}}`, strings.Join(defs, ", "), parts)
}

// tree accepts a text, or a list of trees.
const tree = `{"$defs": {"t": {"anyOf": [{"type": "string"}, {"type": "array", "items": {"$ref": "#/$defs/t"}}]}}, "$ref": "#/$defs/t"}`

const megabyte = 1 << 20

// Finding 3 of docs/reviews/2026-12-28.md, and what else keeps the validator busy. Most of these
// took seconds to weeks. Each one now ends in well under a second. The test allows more, because
// it can run beside others on a busy machine.
func TestInputsThatTakeLongToCheck(t *testing.T) {
	const tooMuch = "input: schema: checking it takes too much work"
	// Nothing refers to n by its place, and what it leads to takes weeks.
	hidden := strings.Replace(strings.Replace(twice(40, "allOf", `{}`), `"$ref": "#/$defs/p40"}`, `"$ref": "https://a.example/"}`, 1),
		`{"$defs": {`, `{"$defs": {"a/b~c %d": {"$dynamicAnchor": "n", "$ref": "#/$defs/p40"},
			"other": {"$id": "https://a.example/", "$defs": {"n": {"$dynamicAnchor": "n"}}, "items": {"$dynamicRef": "#n"}}, `, 1)
	words := listOf(1000, func(i int) string { return fmt.Sprintf(`"w%d"`, i) })
	many := repeated(4000, `"a"`)
	number := func(why string) string { return "input: storable: x[0]: " + why }
	for _, tc := range []struct{ name, schema, x, want string }{
		{"the schema of the review", twice(21, "allOf", `{}`), `1`, tooMuch},
		{"with 40 parts", twice(40, "allOf", `{}`), `1`, tooMuch},
		{"with 40 parts, where nothing fits", twice(40, "anyOf", `{"type": "string"}`), `1`, tooMuch},
		{"where const never fits", twice(40, "oneOf", `{"const": [1]}`), `1`, tooMuch},
		{"a long text again and again", twice(40, "allOf", `{"minLength": 1}`), ofA(megabyte), tooMuch},
		{"a pattern with many instructions", `{"pattern": "((a?){30}){30}b"}`, ofA(megabyte), tooMuch},
		{"the same for a name", `{"patternProperties": {"((a?){30}){30}b": true}}`, `{` + ofA(megabyte) + `: 1}`, tooMuch},
		{"many texts of an enum", `{"items": {"enum": ` + words + `}}`, repeated(100_000, `"a"`), tooMuch},
		{"some numbers of an enum, which are read each time", `{"items": {"enum": ` + listOf(100, func(i int) string { return fmt.Sprint(i + 10) }) + `}}`, repeated(20_000, "1"), tooMuch},
		{"a $dynamicRef that leads to an enum elsewhere", `{"$defs": {"n": {"$dynamicAnchor": "n", "enum": ` + words + `},
			"other": {"$id": "https://a.example/", "$defs": {"n": {"$dynamicAnchor": "n"}}, "items": {"$dynamicRef": "#n"}}}, "$ref": "https://a.example/"}`, repeated(100_000, `"a"`), tooMuch},
		{"a $dynamicRef that is the only way to a slow part", hidden, `[1]`, tooMuch},
		{"a $recursiveRef that leads to an enum elsewhere", `{"$defs": {
			"outer": {"$id": "https://a.example/", "$schema": "https://json-schema.org/draft/2019-09/schema", "$recursiveAnchor": true, "$ref": "https://b.example/",
				"enum": [` + strings.Repeat(`"w", `, 5000) + many + `]},
			"inner": {"$id": "https://b.example/", "$schema": "https://json-schema.org/draft/2019-09/schema", "$recursiveAnchor": true, "items": {"$recursiveRef": "#"}}
			}, "$ref": "https://a.example/"}`, many, tooMuch},
		{"many numbers of an enum", `{"items": {"enum": ` + listOf(1000, func(i int) string { return fmt.Sprint(i + 10) }) + `}}`, repeated(100_000, "1"), tooMuch},
		{"items that are compared with each other", `{"uniqueItems": true}`, listOf(20, func(i int) string { return "[" + strings.Repeat("5,", 25_000) + fmt.Sprint(i) + "]" }), tooMuch},
		{"many parts in a row", inARow(5000), repeated(100_000, "1"), tooMuch},
		{"lists in lists, with an error at the bottom", tree, within(9000, `1`), tooMuch},
		{"the same with many errors", tree, within(1000, repeated(100_000, "1")), tooMuch},
		{"more digits than can be read in time", `{"items": {"type": "integer"}}`, repeated(524_000, "1"), tooMuch},
		{"a format of an older draft", `{"$defs": {"old": {"$id": "https://a.example/", "$schema": "http://json-schema.org/draft-07/schema#", "format": "regex"}}, "$ref": "#/$defs/old"}`,
			ofA(megabyte), tooMuch},

		{"next to nothing", `{"items": {"type": "integer"}}`, repeated(87_000, "1e-1000000"), number("1e-1000000 is too close to zero: a number must fit in 64 bits")},
		{"a number of a megabyte", `{"items": {"type": "integer"}}`, "[" + strings.Repeat("1", megabyte) + "]", number(strings.Repeat("1", 40) + "... is too long: a number can have 400 characters")},
		{"zero with a large exponent", `{}`, `[-0.0e-1000000]`, number("-0.0e-1000000 has an exponent that is too large")},
		{"an exponent without end", `{}`, `[0e99999999999999999999]`, number("0e99999999999999999999 has an exponent that is too large")},

		{"150,000 numbers", `{"items": {"type": "integer"}}`, repeated(150_000, "123456"), ""},
		{"45,000 objects", `{"items": {"required": ["a"], "properties": {"a": {"type": "integer"}, "b": {"type": "string"}}}}`, repeated(45_000, `{"a": 12, "b": "abc"}`), ""},
		{"a simple pattern", `{"pattern": "^[a-z]+$"}`, ofA(megabyte), ""},
		{"lists in lists", tree, within(500, `"a"`), ""},
		{"lists in lists that nobody looks into", `{}`, within(9900, ""), ""},
		{"the longest number", `{"items": {"type": "number"}}`, "[0." + strings.Repeat("3", 398) + "]", ""},
		{"the smallest numbers", `{"items": {"type": "number"}}`, "[5e-324, 0e-400, 0.0, -0, 0E+3]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := workflowWith(t, `{"type": "object", "properties": {"x": `+tc.schema+`}}`)
			// The references in it start at the whole schema.
			x := w.Input["properties"].(map[string]any)["x"].(map[string]any)
			if defs, ok := x["$defs"]; ok {
				w.Input["$defs"] = defs
				delete(x, "$defs")
			}
			input := []byte(`{"x": ` + tc.x + `}`)
			began := time.Now()
			_, err := w.RunInput(input)
			if took := time.Since(began); took > 5*time.Second {
				t.Errorf("took %v", took)
			}
			got := ""
			if err != nil {
				got, _, _ = strings.Cut(err.Error(), "\n")
			}
			if got != tc.want {
				t.Errorf("got %.200q, want %q", got, tc.want)
			}
		})
	}
}

// The limits on what is reported.
func TestManyProblemsWithAnInput(t *testing.T) {
	for _, tc := range []struct {
		name, schema, x string
		most            int // bytes of one message
	}{
		{"wrong types", `{"items": {"type": "string"}}`, repeated(200_000, "1"), 100},
		{"wrong numbers", `{}`, within(5000, repeated(200_000, "1e999")), 100},
		{"long texts", `{"items": {"pattern": "b"}}`, repeated(20, ofA(50_000)), longestFault + 100},
		{"none of many forms", `{"items": {"anyOf": ` + listOf(500, func(i int) string { return fmt.Sprintf(`{"const": "%d%d"}`, i, i) }) + `}}`, repeated(100, "1"), longestFault + 100},
	} {
		_, err := workflowWith(t, `{"properties": {"x": `+tc.schema+`}}`).RunInput([]byte(`{"x": ` + tc.x + `}`))
		problems, ok := err.(Problems)
		if !ok || len(problems) == 0 || len(problems) > mostFaults {
			t.Errorf("%s: %d problems, error of the type %T", tc.name, len(problems), err)
		}
		for _, p := range problems {
			if len(p.Message) > tc.most {
				t.Errorf("%s: a message of %d bytes", tc.name, len(p.Message))
				break
			}
		}
	}
}

// Counting changes neither the answer nor the errors.
func TestCountingChangesNoCheck(t *testing.T) {
	values := []string{
		`null`, `true`, `0`, `5`, `5.0`, `-1.5`, `1e300`, `3e-300`, `""`, `"a"`, `"abc"`, `[]`, `[1]`, `[1, 1.0]`, `[1, "a", null]`, `["a", ["b", [1]]]`, `[[], {}]`,
		`{}`, `{"a": 1}`, `{"a": "x", "b": [1, 2]}`, `{"c": {"a": 1}}`, `{"ab": 1, "b": null}`,
	}
	for _, schema := range []string{
		`{}`, `{"type": "integer"}`, `{"type": ["integer", "string"]}`, `{"type": ["integer", "number"]}`, `{"const": 5}`, `{"const": [1, 1]}`, `{"enum": [1, "a", null, [1], {"a": 1}, 5e0]}`,
		`{"minimum": 1, "maximum": 5}`, `{"exclusiveMinimum": 0, "exclusiveMaximum": 5.5}`, `{"multipleOf": 2.5}`, `{"minLength": 1, "maxLength": 2}`, `{"pattern": "^a"}`,
		`{"minItems": 1, "maxItems": 2, "uniqueItems": true}`, `{"prefixItems": [{"type": "integer"}, false], "items": {"type": "string"}}`, `{"contains": {"const": 1}, "maxContains": 1}`,
		`{"prefixItems": [true], "unevaluatedItems": {"type": "string"}}`, `{"items": {"$ref": "#"}, "type": ["array", "string"]}`,
		`{"required": ["a"], "minProperties": 1, "maxProperties": 1}`, `{"properties": {"a": {"type": "integer"}, "c": {"$ref": "#"}}, "additionalProperties": false}`,
		`{"patternProperties": {"^a": {"type": "integer"}, "b$": {"type": "array"}}, "additionalProperties": {"type": "object"}}`, `{"propertyNames": {"maxLength": 1}}`,
		`{"properties": {"a": true}, "unevaluatedProperties": false}`, `{"allOf": [{"properties": {"a": true}}, {"properties": {"b": true}}], "unevaluatedProperties": {"type": "null"}}`,
		`{"dependentRequired": {"a": ["b"]}, "dependentSchemas": {"b": {"minProperties": 3}}}`, `{"dependencies": {"a": ["b"], "b": {"minProperties": 3}}}`,
		`{"not": {"type": "integer"}}`, `{"allOf": [{"type": "number"}, {"minimum": 1}]}`, `{"anyOf": [{"type": "string"}, {"minimum": 1}]}`, `{"oneOf": [{"type": "number"}, {"minimum": 1}]}`,
		`{"if": {"type": "string"}, "then": {"minLength": 2}, "else": {"type": "array"}}`, `{"$ref": "#"}`, `{"$defs": {"n": {"$dynamicAnchor": "n", "type": "array"}}, "items": {"$dynamicRef": "#n"}}`,
		`{"format": "email"}`, `{"properties": {"a": false, "b": true}}`,
		`{"$defs": {"old": {"$id": "https://a.example/", "$schema": "http://json-schema.org/draft-07/schema#", "items": [{"type": "integer"}], "additionalItems": {"type": "string"}, "format": "ipv4", "dependencies": {"b": {"required": ["c"]}}}}, "$ref": "#/$defs/old"}`,
	} {
		for _, value := range values {
			var v any
			if err := schemas.Decode([]byte(value), &v); err != nil {
				t.Fatal(err)
			}
			answer := func(check func(*jsonschema.Schema, []*jsonschema.Schema) error) []string {
				s, anchored, err := schemas.CompileParts(workflowWith(t, schema).Input)
				if err != nil {
					t.Fatalf("%s: %v", schema, err)
				}
				err = check(s, anchored)
				if err == nil {
					return nil
				}
				var faults []string
				for _, f := range explain(err.(*jsonschema.ValidationError), nil, nil) {
					// The fields of an object come in no fixed order, also inside a message.
					words := strings.Fields(strings.ReplaceAll(f.message, ",", ""))
					slices.Sort(words)
					faults = append(faults, fmt.Sprint(f.at, words))
				}
				slices.Sort(faults)
				return append(faults, "wrong")
			}
			want := answer(func(s *jsonschema.Schema, _ []*jsonschema.Schema) error { return s.Validate(v) })
			got := answer(func(s *jsonschema.Schema, anchored []*jsonschema.Schema) error {
				return new(meter).checkMetered(s, anchored, v)
			})
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s with %s: %q, and without counting %q", schema, value, got, want)
			}
		}
	}
}

// The numbers of a definition have the old limits: nobody but the author pays for them.
func TestNumbersOfAnInput(t *testing.T) {
	for n, want := range map[string]string{
		"0": "", "-0.00": "", "0e400": "", "1e308": "", "-1.5e-9": "", "5e-324": "", strings.Repeat("9", 300): "", "0." + strings.Repeat("0", 200) + "1": "",
		"1e309": "is too large: a number must fit in 64 bits", "1e-400": "is too close to zero: a number must fit in 64 bits", "-0.1e-99999999999999999999": "is too close to zero: a number must fit in 64 bits",
		"0e401": "has an exponent that is too large", "0E-401": "has an exponent that is too large", "0." + strings.Repeat("0", 399): "is too long: a number can have 400 characters",
	} {
		if got := hardToRead(n); got != want {
			t.Errorf("%s: %q, want %q", n, got, want)
		}
	}
	doc := map[string]any{"x": json.Number("1e-1000000")}
	if p := checkStorable(doc); p != nil {
		t.Errorf("in a definition: %v", p)
	}
}
