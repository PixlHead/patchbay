package definition

import (
	"slices"
	"testing"
)

// wait is a step that needs nothing else to be valid.
func wait(id string, more ...string) string {
	s := `{"id": "` + id + `", "type": "wait", "for": "1m"`
	for _, m := range more {
		s += ", " + m
	}
	return s + "}"
}

const ssh = `"type": "node", "node": "ssh.exec", "credentials": {"key": "ops"}`

// Rule 1: step ids are unique within a scope, case ids within a switch, trigger
// ids within a workflow. The schema adds tool names within an agent.
func TestRuleUniqueIDs(t *testing.T) {
	agent := func(tools string) string {
		return flow(`{"id": "a", "type": "agent", "model": {"provider": "p", "name": "n"}, "prompt": "x", "budget": {"max_turns": 1}, "tools": [` + tools + `]}`)
	}
	check(t, []wrong{
		{"two steps", flow(wait("a") + "," + wait("a")),
			[]string{`a: unique-ids: another step in the same list has the same id`}},
		{"two steps inside a container", flow(`{"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + wait("a") + "," + wait("a") + `]}`),
			[]string{`l/a: unique-ids: another step in the same list has the same id`}},
		{"two steps in on_failure", flow(wait("a"), `"on_failure": [`+wait("b")+","+wait("b")+`],`),
			[]string{`@on_failure/b: unique-ids: another step in the same list has the same id`}},
		{"two cases", flow(`{"id": "s", "type": "switch", "cases": [
			{"id": "c", "when": "${true}", "steps": [` + wait("a") + `]}, {"id": "c", "when": "${true}", "steps": [` + wait("a") + `]}]}`),
			[]string{`s/c: unique-ids: another case of the same switch has the same id`}},
		{"two triggers", flow(wait("a"), `"triggers": [{"id": "t", "type": "schedule", "cron": "0 2 * * *"},
			{"id": "t", "type": "webhook", "path": "/x", "auth": {"type": "none"}}],`),
			[]string{`trigger t: unique-ids: another trigger has the same id`}},
		{"two tools, one named by default", agent(`{"node": "test.one_of"}, {"node": "test.one_of", "name": "test_one_of"}`),
			[]string{`a: unique-ids: tools[1].name: another tool of this agent is also named "test_one_of"`}},
		{"one node as two tools", agent(`{"node": "test.one_of"}, {"node": "test.one_of", "name": "other"}`), nil},
		{"the same id in different scopes", flow(wait("a") + `, {"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + wait("a") + `]}`), nil},
	})
}

// Rule 2: every name in needs is a step in the same scope, and there is no cycle.
func TestRuleNeeds(t *testing.T) {
	const waits = "(a step without needs waits for the one before it)"
	check(t, []wrong{
		{"an unknown step", flow(wait("a") + "," + wait("b", `"needs": ["x"]`)),
			[]string{`b: needs: needs: there is no step "x" in the same list`}},
		{"a step in another scope", flow(`{"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + wait("a") + `]}, ` + wait("b", `"needs": ["a"]`)),
			[]string{`b: needs: needs: there is no step "a" in the same list`}},
		{"a step around the container", flow(wait("a") + `, {"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + wait("b", `"needs": ["a"]`) + `]}`),
			[]string{`l/b: needs: needs: there is no step "a" in the same list`}},
		{"itself", flow(wait("a", `"needs": ["a"]`)),
			[]string{`a: needs: needs: a step cannot need itself`}},
		{"a cycle of three", flow(wait("a", `"needs": ["c"]`) + "," + wait("b", `"needs": ["a"]`) + "," + wait("c", `"needs": ["b"]`)),
			[]string{`a: needs: needs: the steps wait for each other: a -> c -> b -> a ` + waits}},
		{"a cycle through the order of the list", flow(wait("a", `"needs": ["b"]`) + "," + wait("b")),
			[]string{`a: needs: needs: the steps wait for each other: a -> b -> a ` + waits}},
		{"a cycle that does not start at the first step", flow(wait("a") + "," + wait("b", `"needs": ["c"]`) + "," + wait("c")),
			[]string{`b: needs: needs: the steps wait for each other: b -> c -> b ` + waits}},
		{"a later step, without a cycle", flow(wait("a", `"needs": ["b"]`) + "," + wait("b", `"needs": []`)), nil},
		{"a diamond", flow(wait("a") + "," + wait("b", `"needs": ["a"]`) + "," + wait("c", `"needs": ["a"]`) + "," + wait("d", `"needs": ["b", "c"]`)), nil},
	})
}

// Rule 3: every node exists, and literal values match its parameters.
func TestRuleNode(t *testing.T) {
	step := func(node, with string) string {
		return flow(`{"id": "a", "type": "node", "node": "` + node + `", "with": ` + with + `}`)
	}
	exec := func(with string) string { return flow(`{"id": "a", ` + ssh + `, "with": ` + with + `}`) }
	check(t, []wrong{
		{"an unknown node", step("slack.send", `{}`), []string{`a: node: node: there is no node "slack.send"`}},
		{"a wrong type", exec(`{"host": "h", "user": "u", "command": "c", "port": "22"}`),
			[]string{`a: node: with.port: got string, want integer`}},
		{"a value out of range", exec(`{"host": "h", "user": "u", "command": "c", "port": 70000}`),
			[]string{`a: node: with.port: maximum: got 70,000, want 65,535`}},
		{"an unknown parameter", exec(`{"host": "h", "user": "u", "command": "c", "colour": "red"}`),
			[]string{`a: node: with: "colour" is not allowed here`}},
		{"an unknown parameter from an expression", exec(`{"host": "h", "user": "u", "command": "c", "colour": "${run.id}"}`),
			[]string{`a: node: with: ssh.exec has no parameter "colour"`}},
		{"a missing parameter", exec(`{"host": "h", "user": "u"}`),
			[]string{`a: node: with: ssh.exec needs the parameter "command"`}},
		{"no parameters at all", flow(`{"id": "a", ` + ssh + `}`), []string{
			`a: node: with: ssh.exec needs the parameter "host"`,
			`a: node: with: ssh.exec needs the parameter "user"`,
			`a: node: with: ssh.exec needs the parameter "command"`}},
		{"a wrong literal beside an expression", exec(`{"host": "${run.id}", "user": 7, "command": "c"}`),
			[]string{`a: node: with.user: got number, want string`}},
		{"and one that comes before it", exec(`{"command": 7, "host": "h", "user": "${run.id}"}`),
			[]string{`a: node: with.command: got number, want string`}},
		{"a value from an expression is checked later", exec(`{"host": "h", "user": "u", "command": "c", "port": "${input.port}"}`), nil},
		{"an expression deep in a value", step("test.get", `{"options": {"deep": ["${run.id}"]}}`), nil},
		{"$${ counts as what it stands for", step("test.get", `{"url": "$${4567890}"}`), nil}, // 10 characters, the most allowed
		{"and is too long with one more", step("test.get", `{"url": "$${45678901}"}`),
			[]string{`a: node: with.url: maxLength: got 11, want 10`}},
		{"a rule about several parameters", step("test.one_of", `{"a": "x", "b": "y"}`),
			[]string{`a: node: with: maxProperties: got 2, want 1`}},
	})
}

// Rule 4: every credential slot the node declares is bound, and no other.
func TestRuleCredentials(t *testing.T) {
	step := func(credentials string) string {
		return flow(`{"id": "a", "type": "node", "node": "ssh.exec", "credentials": ` + credentials + `, "with": {"host": "h", "user": "u", "command": "c"}}`)
	}
	check(t, []wrong{
		{"a slot left open", step(`{}`), []string{`a: credentials: credentials: ssh.exec needs a credential for "key"`}},
		{"a slot the node does not have", step(`{"key": "ops", "token": "x"}`),
			[]string{`a: credentials: credentials: ssh.exec has no credential slot "token"`}},
		{"a tool", flow(`{"id": "a", "type": "agent", "model": {"provider": "p", "name": "n"}, "prompt": "x", "budget": {"max_turns": 1},
			"tools": [{"node": "ssh.exec", "with": {"host": "h", "user": "u", "command": {"$from_agent": true}}}]}`),
			[]string{`a: credentials: tools[0].credentials: ssh.exec needs a credential for "key"`}},
	})
}

// Rule 5: $from_agent appears only in an agent tool's with, each required
// parameter of a tool is fixed or handed over, and the node is marked agent_tool.
func TestRuleFromAgent(t *testing.T) {
	tool := func(node, with string) string {
		return flow(`{"id": "a", "type": "agent", "model": {"provider": "p", "name": "n"}, "prompt": "x", "budget": {"max_turns": 1},
			"tools": [{"node": "` + node + `", "with": ` + with + `}]}`)
	}
	const whole = `"$from_agent" can only stand for a whole parameter of an agent's tool`
	check(t, []wrong{
		{"in a node step", flow(`{"id": "a", "type": "node", "node": "test.get", "with": {"url": {"$from_agent": true}}}`),
			[]string{`a: from-agent: with.url: only a tool of an agent can hand a parameter to the model`}},
		{"deep in a node step", flow(`{"id": "a", "type": "node", "node": "test.get", "with": {"options": {"x": [{"$from_agent": true}]}}}`),
			[]string{`a: from-agent: with.options.x[0]: ` + whole}},
		{"deep in a tool", tool("test.one_of", `{"a": "x", "c": {"d": {"$from_agent": true}}}`),
			[]string{`a: from-agent: tools[0].with.c.d: ` + whole, `a: node: tools[0].with: maxProperties: got 2, want 1`}},
		{"in an approval, a list, a trigger and the output", flow(
			`{"id": "a", "type": "approval", "message": "x", "details": {"x": {"$from_agent": true}}},
			 {"id": "b", "type": "foreach", "items": [{"$from_agent": true}], "steps": [`+wait("c")+`]}`,
			`"output": {"$from_agent": true}, "triggers": [{"id": "t", "type": "schedule", "cron": "0 2 * * *", "input": {"x": {"$from_agent": true}}}],`),
			[]string{
				`trigger t: from-agent: input.x: ` + whole,
				`a: from-agent: details.x: ` + whole,
				`b: from-agent: items[0]: ` + whole,
				`workflow: from-agent: output: ` + whole,
			}},
		{"a required parameter neither fixed nor handed over", flow(`{"id": "a", "type": "agent", "model": {"provider": "p", "name": "n"}, "prompt": "x", "budget": {"max_turns": 1},
			"tools": [{"node": "ssh.exec", "credentials": {"key": "ops"}, "with": {"host": "h", "command": {"$from_agent": true}}}]}`),
			[]string{`a: from-agent: tools[0].with: ssh.exec needs the parameter "user": fix it, or hand it to the model`}},
		{"a node agents may not call", tool("test.get", `{}`),
			[]string{`a: from-agent: tools[0].node: test.get is not marked agent_tool, so an agent cannot call it`}},
		{"a parameter the node does not have", tool("test.one_of", `{"c": {"$from_agent": true}}`),
			[]string{`a: node: tools[0].with: test.one_of has no parameter "c"`}},
		{"an unknown node", tool("slack.send", `{}`), []string{`a: node: tools[0].node: there is no node "slack.send"`}},
		{"a wrong fixed value", tool("test.one_of", `{"a": 1}`), []string{`a: node: tools[0].with.a: got number, want string`}},
		// Only one of the two may be given, but which one the model gives is not known yet.
		{"a rule about several parameters waits for the model", tool("test.one_of", `{"a": {"$from_agent": true}, "b": {"$from_agent": "The other."}}`), nil},
	})
}

// Rule 6: no retry on a step whose node is unsafe, and a default is not applied (D14).
func TestRuleRetry(t *testing.T) {
	const with = `, "with": {"host": "h", "user": "u", "command": "c"}`
	check(t, []wrong{
		{"on an unsafe node", flow(`{"id": "a", ` + ssh + with + `, "retry": {"max_attempts": 3}}`),
			[]string{`a: retry: retry: ssh.exec is marked unsafe, so the step runs once and cannot have a retry`}},
		{"even of one attempt", flow(`{"id": "a", ` + ssh + with + `, "retry": {"max_attempts": 1}}`),
			[]string{`a: retry: retry: ssh.exec is marked unsafe, so the step runs once and cannot have a retry`}},
		{"on a safe node", flow(`{"id": "a", "type": "node", "node": "test.get", "retry": {"max_attempts": 3}}`), nil},
		{"on a keyed node", flow(`{"id": "a", "type": "node", "node": "test.one_of", "retry": {"max_attempts": 3}}`), nil},
		{"a default retry does not make an unsafe step wrong", flow(`{"id": "a", `+ssh+with+`}`, `"defaults": {"retry": {"max_attempts": 3}},`), nil},
	})
	// Nor does it reach the step.
	w, err := Load([]byte(flow(`{"id": "a", `+ssh+with+`}`, `"defaults": {"retry": {"max_attempts": 3}},`)), nodes(t))
	if err != nil {
		t.Fatal(err)
	}
	if w.Steps[0].Retry != nil {
		t.Errorf("the step has a retry: %+v", w.Steps[0].Retry)
	}
}

func TestApprovers(t *testing.T) {
	check(t, []wrong{
		{"someone other than admin", flow(`{"id": "a", "type": "approval", "message": "x", "approvers": ["admin", "ops"]}`),
			[]string{`a: approvers: approvers: "ops" cannot approve; the first build has admin only`}},
	})
}

// Rule 7: every expression compiles and uses only names in reach.
func TestRuleExpression(t *testing.T) {
	// a, then a loop with b and c in it, then d beside e, both after the loop
	at := func(where, expression string) string {
		put := func(place string) string {
			if place == where {
				return `, "if": "` + expression + `"`
			}
			return ""
		}
		until := `, "until": "${steps.c.output == 1}"`
		if where == "until" {
			until = `, "until": "` + expression + `"`
		}
		end := `"output": 1,`
		if where == "output" {
			end = `"output": "` + expression + `",`
		}
		return flow(`{"id": "a", "type": "wait", "for": "1m"`+put("a")+`},
			{"id": "l", "type": "loop", "max_iterations": 3`+until+put("l")+`, "steps": [
				{"id": "b", "type": "wait", "for": "1m"`+put("b")+`},
				{"id": "c", "type": "foreach", "items": [1], "as": "host", "steps": [{"id": "x", "type": "wait", "for": "1m"`+put("x")+`}]}]},
			{"id": "d", "type": "wait", "for": "1m", "needs": ["l"]`+put("d")+`},
			{"id": "e", "type": "wait", "for": "1m", "needs": ["l"]`+put("e")+`}`,
			end, `"on_failure": [{"id": "f", "type": "wait", "for": "1m"`+put("f")+`}],`)
	}
	bad := func(path, expression, message string) []string {
		return []string{path + ": " + message + ", in " + expression}
	}
	late := func(id string) string {
		return `expression: if: step "` + id + `" is not sure to have finished at this point; add it to needs`
	}
	c := nodes(t)
	for _, tc := range []struct {
		where, expression string
		want              []string
	}{
		// In reach
		{"a", `${input.anything.at.all[0] == 1}`, nil},
		{"a", `${run.id != '' && run.started_at != nil}`, nil},
		{"a", `${trigger.type == 'schedule' && trigger.scheduled_for != nil}`, nil},
		{"l", `${steps.a.status == 'success'}`, nil},
		{"d", `${steps.a.output.x and steps.l.error == nil}`, nil},
		{"b", `${steps.a.output && loop.iteration > 1}`, nil},
		{"x", `${steps.a.output == steps.b.output}`, nil},
		{"x", `${host == 1 && index == 0 && loop.iteration == 1}`, nil},
		{"x", `${steps['a'].output == 1}`, nil},
		{"until", `${steps.b.output == steps.c.output || loop.iteration == 2}`, nil},
		{"output", `${steps.d.output ?? steps.e.output}`, nil},
		{"f", `${run.failed_step == 'd' && run.error.message != '' && steps.d.output == nil}`, nil},
		{"a", `${any(input.hosts, # == 'x')}`, nil},

		// Not in reach
		{"a", `${nope == 1}`, bad("a", "${nope == 1}", "expression: if: unknown name nope")},
		{"a", `${run.colour == 1}`, bad("a", "${run.colour == 1}", "expression: if: unknown field colour")},
		{"a", `${steps.a.output}`, bad("a", "${steps.a.output}", late("a"))},
		{"a", `${steps.d.output}`, bad("a", "${steps.d.output}", late("d"))},
		{"e", `${steps.d.output}`, bad("e", "${steps.d.output}", late("d"))},
		{"b", `${steps.l.output}`, bad("l/b", "${steps.l.output}", late("l"))},
		{"b", `${steps.c.output}`, bad("l/b", "${steps.c.output}", late("c"))},
		{"d", `${steps.nope.output}`, bad("d", "${steps.nope.output}", `expression: if: there is no step "nope"`)},
		{"d", `${steps.b.output}`, bad("d", "${steps.b.output}", `expression: if: step "b" is inside l and cannot be read from here; read steps.l.output`)},
		{"d", `${steps.a.colour}`, bad("d", "${steps.a.colour}", "expression: if: unknown field colour")},
		{"b", `${host == 1}`, bad("l/b", "${host == 1}", "expression: if: unknown name host")},
		{"b", `${index == 1}`, bad("l/b", "${index == 1}", "expression: if: unknown name index")},
		{"d", `${loop.iteration == 1}`, bad("d", "${loop.iteration == 1}", "expression: if: unknown name loop")},
		{"output", `${steps.b.output}`, bad("workflow", "${steps.b.output}", `expression: output: step "b" is inside l and cannot be read from here; read steps.l.output`)},

		// Ways around naming a step
		{"d", `${len(steps) == 2}`, bad("d", "${len(steps) == 2}", "expression: if: name one step, as in steps.<id>")},
		{"d", `${steps[input.x].output}`, bad("d", "${steps[input.x].output}", "expression: if: name one step, as in steps.<id>")},
		{"d", `${let s = steps; s.e.output}`, bad("d", "${let s = steps; s.e.output}", "expression: if: name one step, as in steps.<id>")},
		{"d", `${$env.steps.e.output}`, bad("d", "${$env.steps.e.output}", "expression: if: name one step, as in steps.<id>")},
		{"d", `${$env['nope']}`, bad("d", "${$env['nope']}", "expression: if: name one step, as in steps.<id>")},
		{"d", `${steps?.e?.output}`, bad("d", "${steps?.e?.output}", late("e"))},

		// Wrong in themselves
		{"a", `${1 +}`, bad("a", "${1 +}", "expression: if: unexpected token EOF")},
		{"a", `${1 + 1}`, bad("a", "${1 + 1}", "expression: if: must give true or false, not int")},
		{"a", `${input.x} and ${input.y}`, []string{"a: expression: if: must be one ${...} expression and nothing else"}},
		{"a", `${ {'x': '}'}.x == run.id}`, nil}, // a brace in a string

		// What can be null has no fixed type, so comparing it cannot fail in a run.
		{"a", `${trigger.id == 'nightly' || run.failed_step == 'a'}`, nil},
	} {
		t.Run(tc.where+" "+tc.expression, func(t *testing.T) {
			if got := problemsOf(t, c, at(tc.where, tc.expression)); !slices.Equal(got, tc.want) {
				t.Errorf("got  %q\nwant %q", got, tc.want)
			}
		})
	}
}

// The message says where a step is that cannot be read, in every place it can be in.
func TestStepInsideAnother(t *testing.T) {
	loop := `{"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + wait("b") + `]}`
	branch := func(id string) string {
		steps := map[string]string{"c": wait("x"), "default": wait("x")}
		steps[id] = wait("b")
		return `{"id": "l", "type": "switch", "cases": [{"id": "c", "when": "${true}", "steps": [` + steps["c"] + `]}], "default": [` + steps["default"] + `]}`
	}
	reader := wait("d", `"if": "${steps.b.output}"`)
	want := func(path string) []string {
		return []string{path + `: expression: if: step "b" is inside l and cannot be read from here; read steps.l.output, in ${steps.b.output}`}
	}
	check(t, []wrong{
		{"a loop", flow(loop + ", " + reader), want("d")},
		{"a case", flow(branch("c") + ", " + reader), want("d")},
		{"the default branch", flow(branch("default") + ", " + reader), want("d")},
		{"on_failure", flow(wait("w"), `"on_failure": [`+loop+", "+reader+`],`), want("@on_failure/d")},
	})
}

// Expressions are found in every field that may hold one.
func TestExpressionsAreCheckedEverywhere(t *testing.T) {
	const bad = "${nope}"
	in := ": unknown name nope, in " + bad
	check(t, []wrong{
		{"every place", flow(`
			{"id": "node", "type": "node", "node": "test.get", "with": {"url": "a ${nope} b", "options": {"x": ["${nope}"]}}},
			{"id": "switch", "type": "switch", "cases": [{"id": "c", "when": "${nope}", "steps": [`+wait("a", `"if": "${nope}"`)+`]}], "default": [`+wait("a", `"if": "${nope}"`)+`]},
			{"id": "foreach", "type": "foreach", "items": "${nope}", "steps": [`+wait("a")+`]},
			{"id": "literal", "type": "foreach", "items": ["${nope}"], "steps": [`+wait("a")+`]},
			{"id": "loop", "type": "loop", "max_iterations": 1, "until": "${nope}", "steps": [`+wait("a")+`]},
			{"id": "agent", "type": "agent", "model": {"provider": "p", "name": "n"}, "system": "${nope}", "prompt": "${nope}", "budget": {"max_turns": 1},
			 "tools": [{"node": "test.one_of", "with": {"a": "${nope}"}}]},
			{"id": "approval", "type": "approval", "message": "${nope}", "details": {"x": "${nope}"}},
			{"id": "wait", "type": "wait", "until": "${nope}"}`, `"output": {"x": "${nope}"},`),
			[]string{
				"node: expression: with.options.x[0]" + in, "node: expression: with.url" + in,
				"switch: expression: cases[0].when" + in, "switch/c/a: expression: if" + in, "switch/default/a: expression: if" + in,
				"foreach: expression: items" + in, "literal: expression: items[0]" + in,
				"loop: expression: until" + in,
				"agent: expression: system" + in, "agent: expression: prompt" + in, "agent: expression: tools[0].with.a" + in,
				"approval: expression: message" + in, "approval: expression: details.x" + in,
				"wait: expression: until" + in,
				"workflow: expression: output.x" + in,
			}},
		{"items that are not a list", flow(`{"id": "a", "type": "foreach", "items": "${1}", "steps": [` + wait("b") + `]}`),
			[]string{"a: expression: items: must give a list, not int, in ${1}"}},
		{"items that are a range", flow(`{"id": "a", "type": "foreach", "items": "${1..3}", "steps": [` + wait("b") + `]}`), nil},
		{"an item that hides a name", flow(`{"id": "a", "type": "foreach", "items": [], "as": "steps", "steps": [` + wait("b") + `]}`),
			[]string{`a: expression: as: "steps" already has a meaning in expressions; choose another name`}},
		{"an expression that never ends", flow(`{"id": "a", "type": "approval", "message": "${run.id"}`),
			[]string{`a: expression: message: "${" is never closed; write "$${" for a plain "${"`}},
		{"a sibling hides a step further out", flow(wait("a") + `, {"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + wait("b", `"if": "${steps.a.output}"`) + "," + wait("a") + `]}`),
			[]string{`l/b: expression: if: step "a" is not sure to have finished at this point; add it to needs, in ${steps.a.output}`}},
	})
}

// Expr accepts a function without its brackets and gives a function or a null for it.
func TestFunctionsNeedBrackets(t *testing.T) {
	message := func(expression string) string {
		return flow(`{"id": "a", "type": "approval", "message": "${` + expression + `}"}`)
	}
	bare := func(name, expression string) wrong {
		return wrong{"wrong: " + expression, message(expression),
			[]string{"a: expression: message: " + name + " is a function and not a value; add brackets to call it, in ${" + expression + "}"}}
	}
	cases := []wrong{
		bare("now", "now"), bare("len", "len"), bare("now", "[now]"), bare("now", "{'x': [now]}"), bare("now", "map(input.x, now)"),
		bare("now", "input.x ?? now"), bare("len", "let f = len; 1"), bare("len", "input.x ? len : now"), bare("now().Unix", "now().Unix"),
		{"in a condition", flow(wait("a", `"if": "${now}"`)), []string{"a: expression: if: now is a function and not a value; add brackets to call it, in ${now}"}},
		{"now of something that is no zone", message("now(1)"), []string{"a: expression: message: cannot use int as argument (type *time.Location) to call now , in ${now(1)}"}},
		{"an item with the name of a function", flow(`{"id": "f", "type": "foreach", "items": [], "as": "len", "steps": [{"id": "a", "type": "approval", "message": "${len}"}]}`), nil},
	}
	for _, fine := range []string{
		"now()", "now(timezone('Europe/Berlin'))", "timezone('Europe/Berlin') | now()", "now().Unix()", "(now() - run.started_at).Seconds()",
		"len(input.x)", "input.x | len()", "input.now", "input.x.len", "{'now': 1}", "map(input.x, upper(#))", "let x = now(); x.Year()",
	} {
		cases = append(cases, wrong{"fine: " + fine, message(fine), nil})
	}
	check(t, cases)
}

func TestTemplate(t *testing.T) {
	text := func(s string) Part { return Part{Text: s} }
	code := func(s string) Part { return Part{Text: s, Expr: true} }
	for in, want := range map[string][]Part{
		"":                             nil,
		"plain $ { }":                  {text("plain $ { }")},
		"${a}":                         {code("a")},
		"x ${a} y ${b}":                {text("x "), code("a"), text(" y "), code("b")},
		"${a}${b}":                     {code("a"), code("b")},
		"$${a} ${b}":                   {text("${a} "), code("b")},
		"$$${a}":                       {text("$${a}")},
		`${ {"k": {"n": 1}}.k }`:       {code(` {"k": {"n": 1}}.k `)},
		`${"}"}`:                       {code(`"}"`)},
		`${'it\'s }'}`:                 {code(`'it\'s }'`)},
		"${`\\`}":                      {code("`\\`")},
		"${a /* } */ + b}":             {code("a /* } */ + b")},
		"${a // }\n}":                  {code("a // }\n")},
		"${filter(x, {# > 1})} é ${é}": {code("filter(x, {# > 1})"), text(" é "), code("é")},
	} {
		if got, err := Template(in); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: got %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"${", "${a", "x ${'}", "${a // }", "${a /* }", "${{}"} {
		if got, err := Template(in); err == nil {
			t.Errorf("%q: got %+v, want an error", in, got)
		}
	}
}
