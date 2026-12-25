package definition

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/spec"
)

// testNodes adds nodes to the examples: one that may be retried, one that
// agents may not use, and one with rules about several parameters at once.
const testNodes = `{
  "manifest_version": "v1alpha1", "module": "test", "version": "0.1.0", "title": "Test",
  "nodes": [
    {"name": "get", "title": "Get", "description": "Reads.", "capabilities": [], "idempotency": "safe",
     "params": {"type": "object", "additionalProperties": false, "properties": {
       "url": {"type": "string", "maxLength": 10}, "limit": {"type": "integer"}, "options": {"type": "object"}}}},
    {"name": "one_of", "title": "One of", "description": "Wants one.", "capabilities": [], "idempotency": "keyed", "agent_tool": true,
     "params": {"type": "object", "properties": {"a": {"type": "string"}, "b": {"type": "string"}}, "maxProperties": 1}}
  ]
}`

func specExample(name string) ([]byte, error) {
	return spec.FS.ReadFile("examples/" + name + ".workflow.json")
}

func nodes(t testing.TB) *catalog.Catalog {
	t.Helper()
	return testnodes.Catalog(t, sdk.Module{Manifest: []byte(testNodes), Nodes: map[string]sdk.Node{
		"get": testnodes.Idle[sdk.None](), "one_of": testnodes.Idle[sdk.None](),
	}})
}

func example(t *testing.T, name string) []byte {
	t.Helper()
	b, err := specExample(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// flow is a definition with the steps given, and more top-level fields before them.
func flow(steps string, more ...string) string {
	return fmt.Sprintf(`{"schema_version": "v1alpha1", "id": "test", %s "steps": [%s]}`, strings.Join(more, ""), steps)
}

// problemsOf loads a definition and returns what is wrong with it, a line each.
func problemsOf(t *testing.T, nodes *catalog.Catalog, doc string) []string {
	t.Helper()
	_, err := Load([]byte(doc), nodes)
	if err == nil {
		return nil
	}
	problems, ok := err.(Problems)
	if !ok {
		t.Fatalf("the error is a %T: %v", err, err)
	}
	for _, p := range problems {
		if p.Path == "" || p.Rule == "" || p.Message == "" {
			t.Errorf("a problem must name its place and its rule: %+v", p)
		}
	}
	return strings.Split(problems.Error(), "\n")
}

type wrong struct {
	name string
	doc  string
	want []string // every line, in order; none means the definition is right
}

func check(t *testing.T, cases []wrong) {
	t.Helper()
	c := nodes(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := problemsOf(t, c, tc.doc); !slices.Equal(got, tc.want) {
				t.Errorf("got\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(tc.want, "\n  "))
			}
		})
	}
}

func TestExamplesLoad(t *testing.T) {
	c := nodes(t)
	w, err := Load(example(t, "disk-cleanup"), c)
	if err != nil {
		t.Fatal(err)
	}
	check := w.Steps[0]
	if w.ID != "disk_cleanup" || *w.Priority != 70 || len(w.Steps) != 7 || check.As != "host" || check.Steps[0].Node != "ssh.exec" {
		t.Errorf("read wrongly: %+v", w)
	}
	if c := w.Triggers[0].CatchUp; c == nil || *c != (CatchUp{Max: 1}) {
		t.Errorf("catch_up: %+v", c)
	}
	if d := time.Duration(w.Steps[5].Timeout); d != 12*time.Hour {
		t.Errorf("timeout: %v", d)
	}
	with := w.Steps[1].Tools[0].With
	if text, ok := FromAgent(with["host"]); !ok || text != "One of the hosts named in the task." {
		t.Errorf("host: %q, %v", text, ok)
	}
	if text, ok := FromAgent(with["command"]); !ok || text != "" {
		t.Errorf("command: %q, %v", text, ok)
	}
	if _, ok := FromAgent(with["user"]); ok {
		t.Error("user is fixed, not handed to the model")
	}
	if _, err := Load(example(t, "minimal"), c); err != nil {
		t.Error(err)
	}
}

// Every default in the schema is the one Load fills in. A default that is new in
// the schema fails here until Load knows it.
func TestDefaultsMatchTheSchema(t *testing.T) {
	w, err := Load([]byte(flow(`
		{"id": "a", "type": "node", "node": "test.get", "retry": {"max_attempts": 2}},
		{"id": "b", "type": "foreach", "items": [], "steps": [{"id": "x", "type": "wait", "for": "1s"}]},
		{"id": "c", "type": "loop", "max_iterations": 1, "steps": [{"id": "x", "type": "wait", "for": "1s"}]},
		{"id": "d", "type": "agent", "model": {"provider": "p", "name": "n"}, "prompt": "x", "budget": {"max_turns": 1},
		 "tools": [{"node": "test.one_of"}]},
		{"id": "e", "type": "approval", "message": "x"}`,
		`"concurrency": {"limit": 1}, "triggers": [
			{"id": "s", "type": "schedule", "cron": "0 2 * * *"},
			{"id": "w", "type": "webhook", "path": "/x", "auth": {"type": "none"}}],`)), nodes(t))
	if err != nil {
		t.Fatal(err)
	}
	node, foreach, loop, agent, approval := w.Steps[0], w.Steps[1], w.Steps[2], w.Steps[3], w.Steps[4]
	filled := map[string]any{
		"/properties/priority":                          *w.Priority,
		"/$defs/concurrency/properties/on_limit":        w.Concurrency.OnLimit,
		"/$defs/retry/properties/backoff":               node.Retry.Backoff,
		"/$defs/retry/properties/initial_delay":         "5s",
		"/$defs/retry/properties/max_delay":             "5m",
		"/$defs/retry/properties/factor":                node.Retry.Factor,
		"/$defs/retry/properties/jitter":                *node.Retry.Jitter,
		"/$defs/trigger/properties/enabled":             *w.Triggers[0].Enabled,
		"/$defs/trigger_schedule/properties/timezone":   w.Triggers[0].Timezone,
		"/$defs/trigger_schedule/properties/catch_up":   10, // left to the engine's setting, see below
		"/$defs/trigger_webhook/properties/method":      w.Triggers[1].Method,
		"/$defs/trigger_webhook/properties/respond":     w.Triggers[1].Respond,
		"/$defs/step/properties/on_error":               node.OnError,
		"/$defs/step_node/properties/require_approval":  node.RequireApproval,
		"/$defs/step_foreach/properties/as":             foreach.As,
		"/$defs/step_foreach/properties/concurrency":    foreach.Concurrency,
		"/$defs/step_foreach/properties/max_items":      foreach.MaxItems,
		"/$defs/step_foreach/properties/on_item_error":  foreach.OnItemError,
		"/$defs/step_loop/properties/on_exhausted":      loop.OnExhausted,
		"/$defs/step_agent/properties/on_exhausted":     agent.OnExhausted,
		"/$defs/step_agent/properties/tools":            []any{},
		"/$defs/tool_grant/properties/require_approval": agent.Tools[0].RequireApproval,
		"/$defs/step_approval/properties/approvers":     approval.Approvers,
	}
	var initial, longest Duration
	initial.UnmarshalText([]byte("5s"))
	longest.UnmarshalText([]byte("5m"))
	if node.Retry.InitialDelay != initial || node.Retry.MaxDelay != longest {
		t.Errorf("retry delays: %v", node.Retry)
	}
	if w.Triggers[0].CatchUp != nil {
		t.Error("a trigger without catch_up must leave the choice to the engine (D16)")
	}
	if name := agent.Tools[0].Name; name != "test_one_of" {
		t.Errorf("tool name: %s", name)
	}

	inSchema := map[string]any{}
	var walk func(at string, v any)
	walk = func(at string, v any) {
		m, _ := v.(map[string]any)
		for k, x := range m {
			if k == "default" && !strings.HasSuffix(at, "/properties") {
				inSchema[at] = x
				continue
			}
			walk(at+"/"+k, x)
		}
	}
	walk("", schemas.Workflow().Doc)
	for _, at := range slices.Sorted(maps.Keys(inSchema)) {
		want, _ := json.Marshal(inSchema[at])
		got, known := filled[at]
		if b, _ := json.Marshal(got); !known || string(b) != string(want) {
			t.Errorf("%s: the schema says %s, Load gives %s", at, want, b)
		}
		delete(filled, at)
	}
	if len(filled) > 0 {
		t.Errorf("not in the schema: %v", filled)
	}
}

// Each of the places where a definition can have steps, with one step in it.
func nested(step string) map[string]string {
	return map[string]string{
		"foreach":    flow(`{"id": "f", "type": "foreach", "items": [1], "steps": [` + step + `]}`),
		"loop":       flow(`{"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + step + `]}`),
		"case":       flow(`{"id": "s", "type": "switch", "cases": [{"id": "c", "when": "${true}", "steps": [` + step + `]}]}`),
		"default":    flow(`{"id": "s", "type": "switch", "cases": [{"id": "c", "when": "${true}", "steps": [` + wait("w") + `]}], "default": [` + step + `]}`),
		"on_failure": flow(wait("w"), `"on_failure": [`+step+`],`),
	}
}

func TestDefaultsReachEveryStep(t *testing.T) {
	c := nodes(t)
	places := map[string]func(*Workflow) Step{
		"foreach":    func(w *Workflow) Step { return w.Steps[0].Steps[0] },
		"loop":       func(w *Workflow) Step { return w.Steps[0].Steps[0] },
		"case":       func(w *Workflow) Step { return w.Steps[0].Cases[0].Steps[0] },
		"default":    func(w *Workflow) Step { return w.Steps[0].Default[0] },
		"on_failure": func(w *Workflow) Step { return w.OnFailure[0] },
	}
	for name, doc := range nested(`{"id": "a", "type": "node", "node": "test.get", "retry": {"max_attempts": 2}}`) {
		w, err := Load([]byte(doc), c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if s := places[name](w); s.ID != "a" || s.OnError != "fail" || s.Retry.Backoff != "exponential" {
			t.Errorf("%s: %+v, retry %+v", name, s, s.Retry)
		}
	}

	w, err := Load([]byte(flow(wait("a"), `"defaults": {"retry": {"max_attempts": 2}},`)), c)
	if err != nil {
		t.Fatal(err)
	}
	if r := w.Defaults.Retry; r.Backoff != "exponential" || r.Factor != 2 {
		t.Errorf("defaults.retry: %+v", r)
	}
}

func TestReadingJSON(t *testing.T) {
	wait := `{"id": "a", "type": "wait", "for": "1m"}`
	check(t, []wrong{
		{"not JSON", "{\n\"id\": ", []string{`workflow: json: id: line 2: unexpected EOF`}},
		{"a key that appears twice", "{\n\"id\": \"a\",\n\"id\": \"b\"}", []string{`workflow: json: id: line 3: duplicate object member name`}},
		{"something after the end", flow(wait) + "x", []string{`workflow: json: line 1: invalid character 'x' after top-level value`}},
		{"a whole number written as a fraction", flow(wait, `"priority": 5.0,`),
			[]string{`workflow: schema: priority: 5.0 must be written as a plain whole number`}},
		{"catch_up written as a fraction", flow(wait, `"triggers": [{"id": "t", "type": "schedule", "cron": "0 2 * * *", "catch_up": 5.0}],`),
			[]string{`trigger t: schema: catch_up: must be written as a plain whole number`}},
		{"a number too large to use", flow(`{"id": "a", "type": "loop", "max_iterations": 99999999999999999999, "steps": [` + wait + `]}`),
			[]string{`a: schema: max_iterations: 99999999999999999999 is too large`}},
		{"a duration too long to use", flow(`{"id": "a", "type": "wait", "for": "999999999999d"}`),
			[]string{`a: schema: for: "999999999999d" is too long; the limit is about 292 years`}},
	})
}

// A large number in a parameter must reach the node as it was written.
func TestNumbersAreNotRounded(t *testing.T) {
	w, err := Load([]byte(flow(`{"id": "a", "type": "node", "node": "test.get", "with": {"limit": 9007199254740993}}`)), nodes(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(w.Steps[0].With["limit"]); got != "9007199254740993" {
		t.Errorf("got %s", got)
	}
}

func TestSchemaStage(t *testing.T) {
	check(t, []wrong{
		{"an unknown field of the workflow", flow(`{"id": "a", "type": "wait", "for": "1m"}`, `"stepz": [],`),
			[]string{`workflow: schema: "stepz" is not allowed here`}},
		{"a misspelled field", flow(`{"id": "a", "type": "foreach", "items": [], "concurency": 3, "steps": [{"id": "b", "type": "wait", "for": "1m"}]}`),
			[]string{`a: schema: "concurency" is not a field of a foreach step`}},
		{"a field of another type of step", flow(`{"id": "a", "type": "wait", "for": "1m", "retry": {"max_attempts": 2}}`),
			[]string{`a: schema: "retry" is not a field of a wait step`}},
		{"a field on an approval, and no expression", flow(`{"id": "a", "type": "approval", "message": "x", "if": "true", "retry": {"max_attempts": 2}}`),
			[]string{`a: schema: "retry" is not a field of an approval step`, `a: schema: if: "true" is not an expression: write ${...}`}},
		{"a timeout on a wait", flow(`{"id": "a", "type": "wait", "for": "1m", "timeout": "1h"}`),
			[]string{`a: schema: "timeout" is not a field of a wait step`}},
		{"a deep mistake is reported once, where it is", flow(`{"id": "a", "type": "loop", "max_iterations": 2, "delay": "1s", "steps": [
			{"id": "b", "type": "switch", "cases": [{"id": "c", "when": "${true}", "steps": [{"id": "d", "type": "node", "node": "ssh"}]}],
			 "default": [{"id": "e", "type": "wait", "for": "soon"}]}]}`),
			[]string{
				`a/b/c/d: schema: node: "ssh" is not a node: write module.node, such as ssh.exec`,
				`a/b/default/e: schema: for: "soon" is not a duration, such as 30s, 5m, 12h or 3d`,
			}},
		{"an unknown type, and a field no step has", flow(`{"id": "a", "type": "parallel", "for": "1m", "nope": 1}`),
			[]string{
				`a: schema: "nope" is not a field of any step`,
				`a: schema: type: value must be one of 'node', 'switch', 'foreach', 'loop', 'agent', 'approval', 'wait'`,
			}},
		{"a step without a usable id", flow(`{"id": "Bad-Id", "type": "wait", "for": "1m"}`),
			[]string{`steps[0]: schema: id: "Bad-Id" is not an id: use lowercase letters, digits and underscores, and start with a letter`}},
		{"a wait with both", flow(`{"id": "a", "type": "wait", "for": "1m", "until": "2027-01-01T00:00:00Z"}`),
			[]string{`a: schema: give either "for" or "until", and only one of them`}},
		{"a case named default", flow(`{"id": "a", "type": "switch", "cases": [{"id": "default", "when": "${true}", "steps": [{"id": "b", "type": "wait", "for": "1m"}]}]}`),
			[]string{`a/default: schema: id: the id "default" is reserved for the default branch`}},
		{"a trigger", flow(`{"id": "a", "type": "wait", "for": "1m"}`, `"triggers": [{"id": "t", "type": "schedule", "cron": "0 2 * *", "path": "/x", "catch_up": 0}],`),
			[]string{
				`trigger t: schema: "path" is not a field of a schedule trigger`,
				`trigger t: schema: catch_up: minimum: got 0, want 1; or value must be one of 'none', 'unlimited'`,
				`trigger t: schema: cron: "0 2 * *" is not a schedule: write five fields, such as 0 2 * * *`,
			}},
		{"a bad name is reported where it is", flow(`{"id": "l", "type": "loop", "max_iterations": 1, "steps": [
			{"id": "a", "type": "node", "node": "ssh.exec", "credentials": {"Key": "ops"}}, ` + wait("b") + `]}, ` + wait("c")),
			[]string{`l/a: schema: credentials: "Key" is not an allowed name`}},
		{"credentials that can never exist", flow(`{"id": "a", "type": "node", "node": "ssh.exec", "credentials": {"key": "Ops SSH"}}`,
			`"triggers": [{"id": "h", "type": "webhook", "path": "/x", "auth": {"type": "bearer", "credential": "ops-hook"}}],`),
			[]string{
				`a: schema: credentials.key: "Ops SSH" is not the name of a credential: use lowercase letters, digits and underscores, start with a letter, and use at most 63 characters`,
				`trigger h: schema: auth.credential: "ops-hook" is not the name of a credential: use lowercase letters, digits and underscores, start with a letter, and use at most 63 characters`,
			}},
		{"in on_failure", flow(`{"id": "a", "type": "wait", "for": "1m"}`, `"on_failure": [{"id": "b", "type": "wait"}],`),
			[]string{`@on_failure/b: schema: give either "for" or "until", and only one of them`}},
	})
}
