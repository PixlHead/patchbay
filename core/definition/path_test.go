package definition

import (
	"testing"
)

// Every step has a path of its own as a run stores it, at any depth, also in on_failure.
func TestStepAt(t *testing.T) {
	// The names are given to a step more than once on purpose.
	inner := `{"id": "x", "type": "switch", "cases": [
		{"id": "x", "when": "${true}", "steps": [` + wait("x", `"name": "case x"`) + `]},
		{"id": "y", "when": "${true}", "steps": [{"id": "x", "type": "loop", "max_iterations": 2, "steps": [` + wait("x", `"name": "in a loop"`) + `]}]}
	], "default": [` + wait("x", `"name": "default"`) + `, ` + wait("last", `"name": "last"`) + `]}`
	each := `{"id": "x", "type": "foreach", "items": [1], "as": "item", "steps": [` + inner + `, ` + wait("after", `"name": "after"`) + `]}`
	w, err := Load([]byte(flow(wait("top", `"name": "top"`)+", "+each, `"on_failure": [`+wait("top", `"name": "failure"`)+", "+each+`],`)), nodes(t))
	if err != nil {
		t.Fatal(err)
	}
	for path, name := range map[string]string{
		"top": "top", "x[0]/after": "after", "x[12]/after": "after", "x[3]/x/x/x": "case x", "x[3]/x/y/x[1]/x": "in a loop",
		"x[3]/x/default/x": "default", "x[3]/x/default/last": "last",
	} {
		if s, found := w.StepAt(path); !found || s.Name != name {
			t.Errorf("%s: got %q, found: %v", path, s.Name, found)
		}
		if name == "top" {
			name = "failure"
		}
		if s, found := w.StepAt("@on_failure/" + path); !found || s.Name != name {
			t.Errorf("@on_failure/%s: got %q, found: %v", path, s.Name, found)
		}
	}
	for path, id := range map[string]string{"x": ForeachStep, "x[0]/x": SwitchStep, "x[0]/x/y/x": LoopStep, "@on_failure/x[0]/x": SwitchStep} {
		if s, found := w.StepAt(path); !found || s.Type != id {
			t.Errorf("%s: got %q, found: %v", path, s.Type, found)
		}
	}
	for _, path := range []string{
		"", "nope", "@on_failure", "@on_failure/nope", "nope[0]/x", "x[0]/nope", "x/x", "x/after", "x[0]", "top/x", "top[0]/x",
		"x[0]/x[0]/x", "x[0]/x[0]/x/x", "x[0]/x/x", "x[0]/x/nope/x", "x[0]/x/y/x/x", "x[0]/@on_failure/top",
	} {
		if s, found := w.StepAt(path); found {
			t.Errorf("%q: got %q", path, s.Name)
		}
	}
	for scope, n := range map[string]int{"": 2, "@on_failure": 2, "x[7]": 2, "x[7]/x/default": 2, "x[7]/x/y": 1, "x[7]/x": 0, "x": 0, "top": 0, "nope": 0} {
		if got := w.StepsOf(scope); len(got) != n {
			t.Errorf("the scope %q has %d steps, want %d", scope, len(got), n)
		}
	}
}

// The steps of an agent are not in the definition, so its scope has none.
func TestStepsOfAnAgent(t *testing.T) {
	w, err := Load(example(t, "disk-cleanup"), nodes(t))
	if err != nil {
		t.Fatal(err)
	}
	agents := 0
	for _, s := range w.Steps {
		if s.Type == AgentStep {
			agents++
			if got := w.StepsOf(s.ID); got != nil {
				t.Errorf("%s: got %v", s.ID, got)
			}
		}
	}
	if agents == 0 {
		t.Error("the example has no agent any more")
	}
}
