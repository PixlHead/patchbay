package definition

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/sdk/manifest"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type checker struct {
	nodes    *catalog.Catalog
	problems Problems
	inside   map[string]string // a step inside a container -> the path of that container
	unsound  bool              // the schema of the workflow's input is not one
}

func (c *checker) add(path, field, rule, format string, args ...any) {
	c.problems = append(c.problems, Problem{path, field, rule, fmt.Sprintf(format, args...)})
}

// checkRules is the second stage: the seven rules in milestone M1 of the plan. It
// also checks what the schema's own descriptions leave to the engine: that tool
// names are unique within an agent, that only admin may approve, that a schedule
// has a next slot and an input that fits, that no two webhooks share a route and
// each can tell who calls, that a wait ends at a time, and that a JSON Schema is a
// sound one.
func checkRules(w *Workflow, nodes *catalog.Catalog) Problems {
	c := &checker{nodes: nodes, inside: map[string]string{}}
	c.findNested(w.Steps, "")
	c.findNested(w.OnFailure, "")

	c.checkJSONSchema(workflowPath, "input", w.Input)
	c.unsound = len(c.problems) > 0
	seen := map[string]bool{}
	routes := map[string]string{} // method and path -> the first trigger that has them
	for _, t := range w.Triggers {
		if seen[t.ID] {
			c.add("trigger "+t.ID, "", RuleUnique, "another trigger has the same id")
		}
		seen[t.ID] = true
		// The input is static, so a ${...} in it is plain text and is not checked.
		c.noMarker("trigger "+t.ID, "input", t.Input)
		if t.Type == Schedule {
			c.checkSchedule("trigger "+t.ID, t)
			c.checkInput("trigger "+t.ID, w, t)
			continue
		}
		c.checkWebhook("trigger "+t.ID, t)
		// A trigger that is not enabled holds its route all the same.
		route := t.Method + " " + t.Path
		if owner, taken := routes[route]; taken {
			c.add("trigger "+t.ID, "path", RuleRoute, "%s is used by trigger %s", route, owner)
		} else {
			routes[route] = t.ID
		}
	}
	top := c.checkSteps(w.Steps, "", &reach{})
	c.checkSteps(w.OnFailure, onFailurePath, &reach{outer: top})
	c.noMarker(workflowPath, "output", w.Output)
	c.checkValue(workflowPath, "output", w.Output, top)
	return c.problems
}

// findNested notes which container each inner step is in, for a better message.
func (c *checker) findNested(steps []Step, in string) {
	for _, s := range steps {
		if in != "" {
			c.inside[s.ID] = in
		}
		at := strings.TrimPrefix(in+"/"+s.ID, "/")
		c.findNested(s.Steps, at)
		for _, b := range s.Cases {
			c.findNested(b.Steps, at)
		}
		c.findNested(s.Default, at)
	}
}

// checkSteps checks the steps of one scope. It returns what can be read once all
// of them have finished.
func (c *checker) checkSteps(steps []Step, scope string, outer *reach) *reach {
	pathOf := func(id string) string { return strings.TrimPrefix(scope+"/"+id, "/") }
	index := map[string]int{}
	sound := true
	for i, s := range steps {
		if _, taken := index[s.ID]; taken {
			c.add(pathOf(s.ID), "", RuleUnique, "another step in the same list has the same id")
			sound = false
			continue
		}
		index[s.ID] = i
	}

	needs := make([][]int, len(steps))
	for i, s := range steps {
		if s.Needs == nil && i > 0 {
			needs[i] = []int{i - 1}
		}
		for _, id := range s.Needs {
			n, found := index[id]
			switch {
			case !found:
				c.add(pathOf(s.ID), "needs", RuleNeeds, "there is no step %q in the same list", id)
			case n == i:
				c.add(pathOf(s.ID), "needs", RuleNeeds, "a step cannot need itself")
				sound = false
			default:
				needs[i] = append(needs[i], n)
			}
		}
	}
	if cycle := findCycle(needs); cycle != nil {
		names := make([]string, len(cycle))
		for i, n := range cycle {
			names[i] = steps[n].ID
		}
		c.add(pathOf(names[0]), "needs", RuleNeeds,
			"the steps wait for each other: %s (a step without needs waits for the one before it)", strings.Join(names, " -> "))
		sound = false
	}

	all := map[string]bool{}
	for _, s := range steps {
		all[s.ID] = true
	}
	for i, s := range steps {
		ready := maps.Clone(all)
		if sound { // otherwise the order is not known, and every message about it would be noise
			for id := range ready {
				ready[id] = false
			}
			for _, n := range before(needs, i) {
				ready[steps[n].ID] = true
			}
		}
		c.checkStep(&s, pathOf(s.ID), &reach{outer: outer, siblings: ready, vars: outer.vars})
	}
	return &reach{outer: outer, siblings: all, vars: outer.vars}
}

// before returns every step that must finish before step i can start.
func before(needs [][]int, i int) []int {
	var found []int
	var visit func(int)
	visit = func(at int) {
		for _, n := range needs[at] {
			if !slices.Contains(found, n) {
				found = append(found, n)
				visit(n)
			}
		}
	}
	visit(i)
	return found
}

// findCycle returns steps that wait for each other, the first one repeated at the
// end, or nil.
func findCycle(needs [][]int) []int {
	const (
		unseen = iota
		open
		closed
	)
	state := make([]int, len(needs))
	var trail []int
	var visit func(int) []int
	visit = func(i int) []int {
		state[i] = open
		trail = append(trail, i)
		for _, n := range needs[i] {
			if state[n] == open {
				return append(slices.Clone(trail[slices.Index(trail, n):]), n)
			}
			if state[n] == unseen {
				if cycle := visit(n); cycle != nil {
					return cycle
				}
			}
		}
		state[i] = closed
		trail = trail[:len(trail)-1]
		return nil
	}
	for i := range needs {
		if state[i] == unseen {
			if cycle := visit(i); cycle != nil {
				return cycle
			}
		}
	}
	return nil
}

func (c *checker) checkStep(s *Step, path string, r *reach) {
	if s.If != "" {
		c.checkWhole(path, "if", s.If, reflect.Bool, r)
	}
	switch s.Type {
	case NodeStep:
		c.checkNode(s, path, r)
	case SwitchStep:
		seen := map[string]bool{}
		for i, b := range s.Cases {
			if seen[b.ID] {
				c.add(path+"/"+b.ID, "", RuleUnique, "another case of the same switch has the same id")
			}
			seen[b.ID] = true
			c.checkWhole(path, fmt.Sprintf("cases[%d].when", i), b.When, reflect.Bool, r)
			c.checkSteps(b.Steps, path+"/"+b.ID, r)
		}
		c.checkSteps(s.Default, path+"/"+DefaultBranch, r)
	case ForeachStep:
		if text, ok := s.Items.(string); ok {
			c.checkWhole(path, "items", text, reflect.Slice, r)
		} else {
			c.noMarker(path, "items", s.Items)
			c.checkValue(path, "items", s.Items, r)
		}
		if slices.Contains(reserved, s.As) {
			c.add(path, "as", RuleExpression, "%q already has a meaning in expressions; choose another name", s.As)
		}
		c.checkSteps(s.Steps, path, r.with(varsOf(s.As, "index")))
	case LoopStep:
		inner := r.with(varsOf("loop"))
		done := c.checkSteps(s.Steps, path, inner)
		if s.Until != "" {
			c.checkWhole(path, "until", s.Until, reflect.Bool, done)
		}
	case AgentStep:
		c.checkValue(path, "system", s.System, r)
		c.checkValue(path, "prompt", s.Prompt, r)
		c.checkTools(s, path, r)
		c.checkJSONSchema(path, "output_schema", s.OutputSchema)
	case ApprovalStep:
		c.checkValue(path, "message", s.Message, r)
		c.noMarker(path, "details", s.Details)
		c.checkValue(path, "details", s.Details, r)
		for _, who := range s.Approvers {
			if who != "admin" {
				c.add(path, "approvers", RuleApprovers, "%q cannot approve; the first build has admin only", who)
			}
		}
	case WaitStep:
		if s.For == 0 { // the schema asks for one of the two, so until is given
			c.checkUntil(path, s.Until, r)
		}
	}
}

// timestamp is the form of RFC 3339. Go's own parser lets some others through,
// such as an hour of one digit.
var timestamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

func parseTimestamp(s string) (time.Time, error) {
	if !timestamp.MatchString(s) {
		return time.Time{}, errors.New("not in the form of RFC 3339")
	}
	return time.Parse(time.RFC3339, s)
}

// checkUntil checks when a wait ends: a timestamp, or one expression that gives it.
func (c *checker) checkUntil(path, until string, r *reach) {
	if hasExpr(until) {
		c.checkWhole(path, "until", until, reflect.Invalid, r)
		return
	}
	if _, err := parseTimestamp(until); err != nil {
		c.add(path, "until", RuleWait, "%q is neither a timestamp, such as 2027-01-31T09:00:00Z, nor an expression", until)
	}
}

const draft = "https://json-schema.org/draft/2020-12/schema"

// ownAddress takes the address that schemas.Compile gives a schema out of a message.
var ownAddress = strings.NewReplacer("https://example.invalid/schema.json", "", "https://example.invalid/", "")

// checkJSONSchema checks a JSON Schema that the definition holds. Nil means that
// none is given.
func (c *checker) checkJSONSchema(path, field string, schema map[string]any) {
	if schema == nil {
		return
	}
	if named, ok := schema["$schema"].(string); ok && strings.TrimSuffix(named, "#") != draft {
		c.add(path, field+".$schema", RuleJSONSchema, "%q is not the draft in use, %s", named, draft)
		return
	}
	_, err := schemas.Compile(schema)
	if err == nil {
		return
	}
	if invalid, ok := errors.AsType[*jsonschema.SchemaValidationError](err); ok {
		if failure, ok := errors.AsType[*jsonschema.ValidationError](invalid.Err); ok {
			faults := explain(failure, nil, nil)
			slices.SortStableFunc(faults, func(a, b fault) int { return slices.Compare(a.at, b.at) })
			for _, f := range faults {
				c.add(path, strings.TrimSuffix(field+"."+fieldOf(f.at), "."), RuleJSONSchema, "%s", f.message)
			}
			return
		}
	}
	c.add(path, field, RuleJSONSchema, "%s", ownAddress.Replace(err.Error()))
}

func (c *checker) checkNode(s *Step, path string, r *reach) {
	c.checkValue(path, "with", s.With, r)
	c.noMarker(path, "with", s.With)
	n, known := c.nodes.Node(s.Node)
	if !known {
		c.add(path, "node", RuleNode, "there is no node %q", s.Node)
		return
	}
	for _, name := range missing(n, s.With) {
		c.add(path, "with", RuleNode, "%s needs the parameter %q", n.Ref, name)
	}
	c.checkParams(path, "with", n, s.With)
	c.checkCredentials(path, "credentials", n, s.Credentials)
	if s.Retry != nil && n.Idempotency == manifest.Unsafe {
		c.add(path, "retry", RuleRetry, "%s is marked unsafe, so the step runs once and cannot have a retry", n.Ref)
	}
}

func (c *checker) checkTools(s *Step, path string, r *reach) {
	seen := map[string]bool{}
	for i, t := range s.Tools {
		field := fmt.Sprintf("tools[%d]", i)
		if seen[t.Name] {
			c.add(path, field+".name", RuleUnique, "another tool of this agent is also named %q", t.Name)
		}
		seen[t.Name] = true
		for _, k := range slices.Sorted(maps.Keys(t.With)) {
			if _, handed := FromAgent(t.With[k]); !handed {
				c.checkValue(path, field+".with."+k, t.With[k], r)
				c.noMarker(path, field+".with."+k, t.With[k])
			}
		}
		n, known := c.nodes.Node(t.Node)
		if !known {
			c.add(path, field+".node", RuleNode, "there is no node %q", t.Node)
			continue
		}
		if !n.AgentTool {
			c.add(path, field+".node", RuleFromAgent, "%s is not marked agent_tool, so an agent cannot call it", n.Ref)
		}
		for _, name := range missing(n, t.With) {
			c.add(path, field+".with", RuleFromAgent, "%s needs the parameter %q: fix it, or hand it to the model", n.Ref, name)
		}
		c.checkParams(path, field+".with", n, t.With)
		c.checkCredentials(path, field+".credentials", n, t.Credentials)
	}
}

// missing returns the required parameters of a node that are not given.
func missing(n catalog.Node, with map[string]any) []string {
	var names []string
	required, _ := n.Params["required"].([]any)
	for _, r := range required {
		if name, _ := r.(string); name != "" {
			if _, given := with[name]; !given {
				names = append(names, name)
			}
		}
	}
	return names
}

// checkParams checks what is known now of a node's parameters: the literal values.
// The rest comes from an expression or from the model and is checked at run time.
func (c *checker) checkParams(path, field string, n catalog.Node, with map[string]any) {
	schema := maps.Clone(n.Params)
	delete(schema, "required") // see missing
	properties, _ := schema["properties"].(map[string]any)
	_, patterns := schema["patternProperties"]
	closed := schema["additionalProperties"] == false && !patterns

	literal, partial := map[string]any{}, false
	for _, k := range slices.Sorted(maps.Keys(with)) {
		_, handed := FromAgent(with[k])
		if !handed && !hasExpr(with[k]) {
			literal[k] = plainValue(with[k])
			continue
		}
		partial = true
		if _, declared := properties[k]; !declared && (closed || handed) {
			c.add(path, field, RuleNode, "%s has no parameter %q", n.Ref, k)
		}
	}
	if partial {
		// A rule about several parameters at once cannot be judged with some unknown.
		maps.DeleteFunc(schema, func(k string, _ any) bool {
			switch k {
			case "type", "properties", "patternProperties", "additionalProperties", "propertyNames", "$defs", "$schema", "$id":
				return false
			}
			return true
		})
	}
	compiled, err := schemas.Compile(schema)
	if err != nil {
		c.add(path, field, RuleNode, "the parameters of %s cannot be checked: %v", n.Ref, err)
		return
	}
	failure, failed := errors.AsType[*jsonschema.ValidationError](compiled.Validate(literal))
	if !failed {
		return
	}
	for _, f := range explain(failure, nil, nil) {
		at := field
		if len(f.at) > 0 {
			at += "." + fieldOf(f.at)
		}
		c.add(path, at, RuleNode, "%s", f.message)
	}
}

func (c *checker) checkCredentials(path, field string, n catalog.Node, bound map[string]string) {
	for _, slot := range slices.Sorted(maps.Keys(n.Credentials)) {
		if _, ok := bound[slot]; !ok {
			c.add(path, field, RuleCredentials, "%s needs a credential for %q", n.Ref, slot)
		}
	}
	for _, slot := range slices.Sorted(maps.Keys(bound)) {
		if _, ok := n.Credentials[slot]; !ok {
			c.add(path, field, RuleCredentials, "%s has no credential slot %q", n.Ref, slot)
		}
	}
}

// noMarker refuses $from_agent at any depth of a value where it means nothing.
func (c *checker) noMarker(path, field string, v any) {
	switch v := v.(type) {
	case []any:
		for i, x := range v {
			c.noMarker(path, fmt.Sprintf("%s[%d]", field, i), x)
		}
	case map[string]any:
		if _, found := v[fromAgentKey]; found {
			c.add(path, field, RuleFromAgent, `"$from_agent" can only stand for a whole parameter of an agent's tool`)
			return
		}
		for _, k := range slices.Sorted(maps.Keys(v)) {
			c.noMarker(path, field+"."+k, v[k])
		}
	}
}
