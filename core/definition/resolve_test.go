package definition

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
)

// began and moment are in a zone of their own, as the driver returns them.
var (
	zone   = time.FixedZone("somewhere", 5*3600+45*60)
	moment = time.Date(2026, 12, 25, 10, 30, 0, 123456000, zone) // 04:45 UTC
	began  = moment.Add(-90 * time.Second)
)

func facts() Facts {
	return Facts{
		Now: moment, RunID: "run-1", StartedAt: began,
		Input: []byte(`{"n": 5, "whole": 5.0, "half": 0.5, "large": 100000000000000000001, "id": 9007199254740993, "round": 1e21,
			"host": "a.example", "yes": true, "none": null, "list": [1, "x", null], "object": {"b": 1, "a": "<é>"}, "ports": ["22", "80"]}`),
		Steps: map[string]StepFacts{
			"done":    {Status: "success", Output: []byte(`{"code": 3}`)},
			"broken":  {Status: "failed", Error: []byte(`{"code": "busy", "message": "no", "retryable": true}`)},
			"skipped": {Status: "skipped"},
			"stopped": {Status: "canceled"},
			"open":    {Status: "running"},
		},
	}
}

func resolver(t testing.TB, f Facts) *Resolver {
	t.Helper()
	r, err := NewResolver(f)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func decoded(t testing.TB, s string) any {
	t.Helper()
	var v any
	if err := schemas.Decode([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// failsWith checks that err is what the step should record.
func failsWith(t *testing.T, err error, code, message string) {
	t.Helper()
	e, ok := errors.AsType[*sdk.Error](err)
	if !ok {
		t.Fatalf("got %T: %v", err, err)
	}
	if e.Code != code || e.Message != message || e.Retryable {
		t.Errorf("got  %s: %s (retryable: %v)\nwant %s: %s", e.Code, e.Message, e.Retryable, code, message)
	}
}

// The table of values in docs/design/m3-running.md.
func TestValues(t *testing.T) {
	r := resolver(t, facts())
	for in, want := range map[string]string{
		// Alone, everything but a time keeps its type.
		"${input.host}": `"a.example"`, "${input.n}": `5`, "${input.whole}": `5`, "${input.half}": `0.5`, "${input.yes}": `true`,
		"${input.none}": `null`, "${input.missing}": `null`, "${input.list}": `[1, "x", null]`, "${input.object}": `{"b": 1, "a": "<é>"}`,
		"${input.n + input.half}": `5.5`, "${1..3}": `[1, 2, 3]`, "${split('a,b', ',')}": `["a", "b"]`, "${[]}": `[]`,
		"${groupBy(input.ports, #)}": `{"22": ["22"], "80": ["80"]}`,
		"${toPairs({'a': 1})}":       `[["a", 1]]`, "${now().Month()}": `12`,
		"${now()}": `"2026-12-25T04:45:00.123456Z"`, "${[now()]}": `["2026-12-25T04:45:00.123456Z"]`,
		`${now(timezone("Europe/Berlin"))}`: `"2026-12-25T05:45:00.123456+01:00"`, "${now().Truncate(duration('1h'))}": `"2026-12-25T04:00:00Z"`,
		"${(now() - run.started_at).Seconds()}": `90`,
		// Whole numbers keep every digit.
		"${input.id}": `9007199254740993`, "${input.id + 1}": `9007199254740994`, "${input.large}": `100000000000000000001`, "${input.round}": `1000000000000000000000`,
		// In a text, what is no text is written as JSON.
		"on ${input.host}!": `"on a.example!"`, " ${input.n}": `" 5"`, "${input.n}${input.yes}": `"5true"`, "<${input.none}>": `"<null>"`,
		"x ${input.list}": `"x [1,\"x\",null]"`, "x ${input.object}": `"x {\"a\":\"<é>\",\"b\":1}"`, "x ${input.half}": `"x 0.5"`, "x ${input.round}": `"x 1000000000000000000000"`,
		"x ${input.large}": `"x 100000000000000000001"`, "at ${now()}": `"at 2026-12-25T04:45:00.123456Z"`,
		// Without an expression.
		"": `""`, "plain": `"plain"`, "$${input.n}": `"${input.n}"`, "$${a} ${input.n}": `"${a} 5"`,
	} {
		got, err := r.Value("with.x", in)
		if err != nil || !reflect.DeepEqual(got, decoded(t, want)) {
			t.Errorf("%s: got %#v, %v; want %s", in, got, err, want)
		}
	}
	for in, want := range map[string]string{
		"${now() - run.started_at}":           "gives a length of time, which JSON does not have; take a number from it, as in (a - b).Seconds()",
		"${ {'x': [duration('1h')]} }":        "gives a length of time, which JSON does not have; take a number from it, as in (a - b).Seconds()",
		"${1 / 0}":                            "gives a number that is not finite, such as a division by zero",
		"${0 / 0}":                            "gives a number that is not finite, such as a division by zero",
		"${run.started_at.Unix}":              "gives a function and not a value; add brackets to call it",
		"${timezone('Asia/Tokyo')}":           "gives a *time.Location, which is not a JSON value",
		"${fromBase64('AA==')}":               `gives a text with \u0000, which the database cannot store`,
		"${fromBase64('/w==')}":               "gives a text that is not valid UTF-8",
		"${groupBy([1], #)}":                  "gives an object with a name that is not a text; use string(...) for the names",
		"${groupBy(['AA=='], fromBase64(#))}": `gives a text with \u0000, which the database cannot store`,
		"${now().AddDate(9000, 0, 0)}":        "gives a time that RFC 3339 cannot write",
		"${now}":                              "now is a function and not a value; add brackets to call it",
		"${input.large + 1}":                  "invalid operation: json.Number + int",
		"${input.none.x}":                     "cannot fetch x from <nil>",
		"${date(fromBase64('AP8='))}":         "invalid date \uFFFD\uFFFD", // it goes into the database
		"${nope}":                             "unknown name nope",
		"${1 +}":                              "unexpected token EOF",
		"${steps.nope.output}":                `there is no step "nope"`,
		"${steps.open.output}":                `step "open" is not sure to have finished at this point; add it to needs`,
	} {
		for _, text := range []string{in, "text " + in} {
			got, err := r.Value("with.x", text)
			if err == nil {
				t.Errorf("%s: got %#v, want an error", text, got)
				continue
			}
			failsWith(t, err, "bad_expression", "with.x: "+want+", in "+in)
		}
	}
	_, err := r.Value("with.x", "${input.n")
	failsWith(t, err, "bad_expression", `with.x: "${" is never closed; write "$${" for a plain "${"`)
}

// Expressions are found at any depth, and the error says where.
func TestValueOfAnyShape(t *testing.T) {
	r := resolver(t, facts())
	in := decoded(t, `{"a": ["${input.n}", {"b": "$${x} ${input.host}"}], "${input.n}": 1.50, "c": null, "d": {}, "e": []}`)
	got, err := r.Value("output", in)
	if want := decoded(t, `{"a": [5, {"b": "${x} a.example"}], "${input.n}": 1.50, "c": null, "d": {}, "e": []}`); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, %v", got, err)
	}
	if !reflect.DeepEqual(in, decoded(t, `{"a": ["${input.n}", {"b": "$${x} ${input.host}"}], "${input.n}": 1.50, "c": null, "d": {}, "e": []}`)) {
		t.Errorf("the definition was changed: %#v", in)
	}
	_, err = r.Value("output", decoded(t, `{"a": [1, {"b": "${1 / 0}"}]}`))
	failsWith(t, err, "bad_expression", "output.a[1].b: gives a number that is not finite, such as a division by zero, in ${1 / 0}")
}

// A field that is always a text: what an expression that fills it gives is written as JSON.
func TestText(t *testing.T) {
	r := resolver(t, facts())
	for in, want := range map[string]string{
		"plain $${x}": "plain ${x}", "${input.host}": "a.example", "${input.n}": "5", "${input.half}": "0.5", "${input.id}": "9007199254740993", "${input.none}": "null",
		"${input.list}": `[1,"x",null]`, "${input.object}": `{"a":"<é>","b":1}`, "on ${input.host}: ${input.list}": `on a.example: [1,"x",null]`, "${''}": "",
	} {
		if got, err := r.Text("message", in); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", in, got, err, want)
		}
	}
	_, err := r.Text("message", "${1 / 0}")
	failsWith(t, err, "bad_expression", "message: gives a number that is not finite, such as a division by zero, in ${1 / 0}")
}

func TestCondition(t *testing.T) {
	manual, scheduled := facts(), facts()
	scheduled.TriggerID, scheduled.TriggerType, scheduled.ScheduledFor = "nightly", "schedule", began
	failed := facts()
	failed.FailedStep, failed.Error = "broken", []byte(`{"code": "busy", "message": "no"}`)
	for _, tc := range []struct {
		name  string
		facts Facts
		text  string
		want  bool
	}{
		{"input", manual, `${input.n == 5 && input.whole == 5 && input.half < 1 && input.n > 4.5}`, true},
		{"false", manual, `${input.n == 6}`, false},
		{"a person started it", manual, `${trigger.type == 'manual' && trigger.id == nil && trigger.scheduled_for == nil && trigger.id != 'nightly'}`, true},
		{"a schedule started it", scheduled, `${trigger.type == 'schedule' && trigger.id == 'nightly' && trigger.scheduled_for == run.started_at}`, true},
		{"nothing failed", manual, `${run.failed_step == nil && run.error == nil && run.failed_step != 'broken'}`, true},
		{"in on_failure", failed, `${run.failed_step == 'broken' && run.error.code == 'busy'}`, true},
		{"the run", manual, `${run.id == 'run-1' && now() > run.started_at && run.started_at.Location().String() == 'UTC'}`, true},
		{"a step that succeeded", manual, `${steps.done.status == 'success' && steps.done.output.code == 3 && steps.done.error == nil}`, true},
		{"a step that failed", manual, `${steps.broken.status == 'failed' && steps.broken.error.retryable && steps.broken.output == nil}`, true},
		{"a step that was skipped", manual, `${steps.skipped.output == nil && steps.skipped.status == 'skipped' && steps.stopped.status == 'canceled'}`, true},
	} {
		if got, err := resolver(t, tc.facts).Condition("if", tc.text); err != nil || got != tc.want {
			t.Errorf("%s: got %v, %v", tc.name, got, err)
		}
	}
	r := resolver(t, manual)
	for text, want := range map[string]string{
		"${input.missing}":           "must give true or false, not null, in ${input.missing}",
		"${input.host}":              "must give true or false, not string, in ${input.host}",
		"${input.yes} ":              "must be one ${...} expression and nothing else",
		"yes":                        "must be one ${...} expression and nothing else",
		"${input.yes":                `"${" is never closed; write "$${" for a plain "${"`,
		"${input.n > 'a'}":           "invalid operation: int > string, in ${input.n > 'a'}",
		"${steps.open.status == ''}": `step "open" is not sure to have finished at this point; add it to needs, in ${steps.open.status == ''}`,
	} {
		_, err := r.Condition("if", text)
		failsWith(t, err, "bad_expression", "if: "+want)
	}
}

const paramNodes = `{
  "manifest_version": "v1alpha1", "module": "params", "version": "0.1.0", "title": "Params",
  "nodes": [
    {"name": "typed", "title": "Typed", "description": "Has defaults.", "capabilities": [], "idempotency": "safe",
     "params": {"type": "object", "additionalProperties": false, "required": ["host"], "properties": {
       "host": {"type": "string"}, "port": {"type": "integer", "default": 22, "maximum": 65535}, "ports": {"type": "array", "items": {"type": "integer"}},
       "note": {"type": "string", "default": "${input.n}"}, "quiet": {"type": ["boolean", "null"], "default": false},
       "nested": {"type": "object", "properties": {"deep": {"default": 1}}}}}},
    {"name": "wrong_default", "title": "Wrong", "description": "Its default does not fit.", "capabilities": [], "idempotency": "safe",
     "params": {"type": "object", "properties": {"n": {"type": "integer", "default": "x"}}}}
  ]
}`

func TestParams(t *testing.T) {
	idle := testnodes.Idle[sdk.None]()
	c := testnodes.Catalog(t, sdk.Module{Manifest: []byte(paramNodes), Nodes: map[string]sdk.Node{"typed": idle, "wrong_default": idle}})
	r := resolver(t, facts())
	params := func(node, with string) (map[string]any, error) {
		v, _ := decoded(t, with).(map[string]any)
		return r.Params(c, node, v)
	}
	for _, tc := range []struct{ name, node, with, want string }{
		{"defaults are filled in, at the top level only, and are plain text", "params.typed", `{"host": "${input.host}", "nested": {}}`,
			`{"host": "a.example", "port": 22, "note": "${input.n}", "quiet": false, "nested": {}}`},
		{"what is given wins, also a null", "params.typed", `{"host": "h", "port": "${input.n}", "note": "", "quiet": null, "ports": [1, "${input.whole}"]}`,
			`{"host": "h", "port": 5, "note": "", "quiet": null, "ports": [1, 5]}`},
		{"the example ssh.exec", "ssh.exec", `{"host": "${input.host}", "user": "ops", "command": "df -P /"}`,
			`{"host": "a.example", "port": 22, "user": "ops", "command": "df -P /"}`},
	} {
		got, err := params(tc.node, tc.with)
		if err != nil || !reflect.DeepEqual(got, decoded(t, tc.want)) {
			t.Errorf("%s: got %#v, %v", tc.name, got, err)
		}
		if _, err := json.Marshal(got); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	for _, tc := range []struct{ name, node, with, code, message string }{
		{"no such node", "params.nope", `{"host": "${1 / 0}"}`, "unknown_node", `there is no node "params.nope" in this build of the engine`},
		{"a wrong expression", "params.typed", `{"host": "h", "ports": [1, "${nope}"]}`, "bad_expression", "with.ports[1]: unknown name nope, in ${nope}"},
		{"a value of the wrong type", "params.typed", `{"host": "h", "port": "${input.host}"}`, "bad_params", "with.port: got string, want integer"},
		{"a null for a text", "params.typed", `{"host": "${input.missing}"}`, "bad_params", "with.host: got null, want string"},
		{"text around a number", "params.typed", `{"host": "h", "port": " ${input.n}"}`, "bad_params", "with.port: got string, want integer"},
		{"deep in a value", "params.typed", `{"host": "h", "ports": "${input.ports}"}`, "bad_params", "with.ports[0]: got string, want integer; with.ports[1]: got string, want integer"},
		{"left out", "params.typed", `{}`, "bad_params", `with: "host" is missing`},
		{"not declared", "params.typed", `{"host": "h", "x": 1}`, "bad_params", `with: "x" is not allowed here`},
		{"nothing given", "params.typed", `null`, "bad_params", `with: "host" is missing`},
		{"a default that does not fit", "params.wrong_default", `{}`, "bad_params", "with.n: got string, want integer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := params(tc.node, tc.with)
			if err == nil {
				t.Fatalf("got %#v, want an error", got)
			}
			failsWith(t, err, tc.code, tc.message)
		})
	}
	// The catalog serves every run, so filling in a default must not change it.
	if n, _ := c.Node("params.typed"); !reflect.DeepEqual(n.Params, decoded(t, paramNodes).(map[string]any)["nodes"].([]any)[0].(map[string]any)["params"]) {
		t.Error("the manifest was changed")
	}
}

// What a container adds: its item under the name it gives it, index and loop. The inner
// scopes come first.
func TestVars(t *testing.T) {
	f := facts()
	f.Vars = [][]byte{
		[]byte(`{"loop": {"iteration": 0}}`), nil,
		[]byte(`{"disk": {"size": 1.50, "id": 9007199254740993}, "index": 2}`),
		[]byte(`{"loop": {"iteration": 7}}`),
		[]byte(`{"host": null, "disk": "hidden", "index": 9}`),
	}
	r := resolver(t, f)
	for in, want := range map[string]string{
		"${disk}": `{"size": 1.5, "id": 9007199254740993}`, "${disk.size * 2}": `3`, "${host}": `null`, "${index}": `2`, "${loop.iteration}": `0`,
		"${input.ports[index - 1]}": `"80"`, "disk ${index} of ${input.host}": `"disk 2 of a.example"`, "${loop.iteration + index == 2}": `true`,
		"${filter(input.list, # == 1)[loop.iteration]}": `1`, "${steps.done.output.code + index}": `5`,
	} {
		if got, err := r.Value("with.x", in); err != nil || !reflect.DeepEqual(got, decoded(t, want)) {
			t.Errorf("%s: got %#v, %v; want %s", in, got, err, want)
		}
	}
	// A run refuses what the checks on saving refuse, with the same words.
	for expression, want := range map[string]string{
		"${loop.nope}":        "unknown field nope",
		"${index + 'x'}":      `invalid operation: + (mismatched types int and string)`,
		"${loop.iteration.x}": "type int has no field x",
		"${other}":            "unknown name other",
	} {
		_, err := r.Value("with.x", expression)
		failsWith(t, err, "bad_expression", "with.x: "+want+", in "+expression)
		doc := flow(`{"id": "f", "type": "foreach", "items": [1], "as": "disk", "steps": [
			{"id": "l", "type": "loop", "max_iterations": 1, "steps": [{"id": "n", "type": "node", "node": "test.get", "with": {"url": "` + expression + `"}}]}]}`)
		if got := problemsOf(t, nodes(t), doc); len(got) != 1 || !strings.Contains(got[0], want+", in "+expression) {
			t.Errorf("on saving, %s: %q", expression, got)
		}
	}
	// Without a container around it, none of them is there.
	for _, name := range []string{"disk", "index", "loop"} {
		_, err := resolver(t, facts()).Value("with.x", "${"+name+"}")
		failsWith(t, err, "bad_expression", "with.x: unknown name "+name+", in ${"+name+"}")
	}

	f.Vars = [][]byte{[]byte(`{"index": `)}
	if _, err := NewResolver(f); err == nil || !strings.Contains(err.Error(), "the variables of a scope: ") {
		t.Errorf("got %v", err)
	}
}

// Steps can be added after the resolver was made, and a copy for one step sees them too.
func TestSetStep(t *testing.T) {
	f := facts()
	f.Steps = nil
	r := resolver(t, f)
	one := r.ForStep()
	const read = "${steps.late.output.x}"
	_, err := one.Value("with.x", read)
	failsWith(t, err, "bad_expression", `with.x: there is no step "late", in `+read)
	for _, tc := range []struct {
		step StepFacts
		want string // empty: it has not ended
	}{
		{StepFacts{Status: "running"}, ""},
		{StepFacts{Status: "success", Output: []byte(`{"x": 5}`)}, "5"},
		{StepFacts{Status: "pending"}, ""},
		{StepFacts{Status: "success", Output: []byte(`{"x": 6}`)}, "6"},
	} {
		if err := r.SetStep("late", tc.step); err != nil {
			t.Fatal(err)
		}
		got, err := one.Value("with.x", read)
		if tc.want == "" {
			failsWith(t, err, "bad_expression", `with.x: step "late" is not sure to have finished at this point; add it to needs, in `+read)
		} else if err != nil || got != json.Number(tc.want) {
			t.Errorf("got %v, %v; want %s", got, err, tc.want)
		}
	}
}

func TestStepsRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []any
		want   []string
	}{
		{"nothing", nil, nil},
		{"no expression", []any{"steps.a", "$${steps.a.output}", 5, nil, true, map[string]any(nil)}, nil},
		{"one", []any{"${steps.a.output.x}"}, []string{"a"}},
		{"each once and in order", []any{"${steps.b.output + steps.a.output} ${steps.b.status}", "${steps.a.error.code}"}, []string{"a", "b"}},
		{"in brackets", []any{"${steps['a'].output}", `${steps["b"]?.output}`}, []string{"a", "b"}},
		{"at any depth", []any{decoded(t, `{"x": [1, {"y": "at ${steps.a.output}"}], "${steps.no.output}": "${steps.b.output}"}`)}, []string{"a", "b"}},
		{"inside a function", []any{"${filter(steps.a.output.list, # == steps.b.output.x)[0]}", "${let s = steps.c.output; s.x}"}, []string{"a", "b", "c"}},
		{"in a text and in a field", []any{"${'steps.no.output' + input.steps.no}"}, nil},
		{"one that is wrong adds none", []any{"${steps.a.}", "${steps.b.output", "${steps}", "${steps[input.x]}", "${steps.c.output}"}, []string{"c"}},
	} {
		if got := StepsRead(tc.values...); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFactsMustBeRight(t *testing.T) {
	f := facts()
	f.Now = time.Time{}
	if _, err := NewResolver(f); err == nil {
		t.Error("without the time of the transaction, now() would give year 1")
	}
	f = facts()
	f.Input, f.Error = []byte(`{"a": `), []byte(`x`)
	if _, err := NewResolver(f); err == nil || !strings.Contains(err.Error(), "the input: ") || !strings.Contains(err.Error(), "the error of the run: ") {
		t.Errorf("got %v", err)
	}
}

// Facts.Spent has the work of everything together: reading, and the expressions of all steps.
func TestSpent(t *testing.T) {
	spent := 0
	r, err := NewResolver(Facts{Now: time.Now(), Input: []byte(`{"a": [1, 2, 3]}`), Spent: &spent}) // 1, 2 for the name, 1, 3
	if err != nil {
		t.Fatal(err)
	}
	if spent != 7*readPrice {
		t.Errorf("reading the input: %d", spent)
	}
	for range 2 {
		before := spent
		step := r.ForStep()
		if _, err := step.Value("x", "${map(1..100, #)}"); err != nil {
			t.Fatal(err)
		}
		if spent-before != step.work.used || step.work.used == 0 {
			t.Errorf("a step has used %d, and the sum grew by %d", step.work.used, spent-before)
		}
	}
	before := spent
	if err := r.SetStep("s", StepFacts{Status: "success", Output: []byte(`[1, 2]`)}); err != nil || spent-before != 3*readPrice {
		t.Errorf("reading an output: %d, %v", spent-before, err)
	}
	before = spent
	step := r.ForStep()
	if _, err := step.Value("x", "${reduce(1..40, [#acc, #acc], 1)}"); err == nil || spent-before != WorkLimit {
		t.Errorf("one that is refused: %d, %v", spent-before, err)
	}
}
