package speccheck

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// The examples against the manifests: a first look at the second-stage rules that
// M1 builds into the engine. A JSON Schema cannot see from a workflow into a manifest.

// use is one place in a workflow that names a node: a step, or a tool of an agent.
type use struct {
	name     string
	problems []string
	// retryOnUnsafe is set on a step that has a retry although its node is unsafe.
	retryOnUnsafe bool
}

type catalog map[string]object // module.node -> the node's part of its manifest

func loadCatalog(t *testing.T) catalog {
	t.Helper()
	nodes := catalog{}
	for _, name := range []string{sshManifest, discord} {
		m := load(t, name)
		for i := range m["nodes"].(list) {
			n := at(m, "nodes", i)
			nodes[fmt.Sprintf("%s.%s", m["module"], n["name"])] = n
		}
	}
	return nodes
}

func child(d object, key string) object {
	c, _ := d[key].(object)
	return c
}

func keys(d object) []string { return slices.Sorted(maps.Keys(d)) }

// check compares what a step or tool passes to a node with the node's manifest.
func (c catalog) check(t *testing.T, where string, s object, isTool bool) use {
	t.Helper()
	ref := s["node"].(string)
	node, known := c[ref]
	if !known {
		return use{name: where + " -> " + ref, problems: []string{"unknown node"}}
	}
	params := maps.Clone(in(node, "params"))
	var u use
	problem := func(format string, args ...any) { u.problems = append(u.problems, fmt.Sprintf(format, args...)) }

	// Values from an expression or from the model are checked again once they are
	// known. Here it only counts that they are given.
	given, literal, handed := child(s, "with"), object{}, []string{}
	for _, k := range keys(given) {
		marker, _ := given[k].(object)
		_, fromAgent := marker["$from_agent"]
		text, isText := given[k].(string)
		switch {
		case fromAgent:
			handed = append(handed, k)
		case isText && strings.Contains(text, "${"):
		default:
			literal[k] = given[k]
		}
		if _, declared := child(params, "properties")[k]; !declared {
			problem("%s is not a parameter of the node", k)
		}
	}
	var required list
	all, _ := params["required"].(list)
	for _, r := range all {
		if _, ok := given[r.(string)]; !ok {
			problem("required parameter %s is neither fixed nor handed over", r)
		}
		if _, ok := literal[r.(string)]; ok {
			required = append(required, r)
		}
	}
	params["required"] = append(list{}, required...)
	if err := compile(t, params).Validate(literal); err != nil {
		problem("%v", err)
	}
	if bound, slots := keys(child(s, "credentials")), keys(child(node, "credentials")); !slices.Equal(bound, slots) {
		problem("credentials bound: %v, declared: %v", bound, slots)
	}

	if isTool {
		where += fmt.Sprintf(" tool (model sets: ['%s'])", strings.Join(handed, "', '"))
		if node["agent_tool"] != true {
			problem("the node is not marked agent_tool")
		}
	} else if len(handed) > 0 {
		problem("$from_agent used outside a tool grant")
	}
	_, hasRetry := s["retry"]
	u.name = where + " -> " + ref
	u.retryOnUnsafe = !isTool && hasRetry && node["idempotency"] == "unsafe"
	return u
}

// walk finds every use of a node in a list of steps, at any depth.
func (c catalog) walk(t *testing.T, steps any, path string) []use {
	t.Helper()
	var uses []use
	nested, _ := steps.(list)
	for _, s := range nested {
		s := s.(object)
		p := path + "/" + s["id"].(string)
		switch s["type"] {
		case "node":
			uses = append(uses, c.check(t, p, s, false))
		case "agent":
			tools, _ := s["tools"].(list)
			for _, tool := range tools {
				uses = append(uses, c.check(t, p, tool.(object), true))
			}
		case "switch":
			for i := range s["cases"].(list) {
				branch := at(s, "cases", i)
				uses = append(uses, c.walk(t, branch["steps"], p+"/"+branch["id"].(string))...)
			}
			uses = append(uses, c.walk(t, s["default"], p+"/default")...)
		}
		uses = append(uses, c.walk(t, s["steps"], p)...)
	}
	return uses
}

// report makes a subtest of each use and returns how many break the retry rule.
func report(t *testing.T, uses []use) (retriesOnUnsafe int) {
	t.Helper()
	for _, u := range uses {
		t.Run(u.name, func(t *testing.T) {
			for _, p := range u.problems {
				t.Error(p)
			}
		})
		if u.retryOnUnsafe {
			retriesOnUnsafe++
		}
	}
	return retriesOnUnsafe
}

func TestExamplesMatchTheManifests(t *testing.T) {
	nodes := loadCatalog(t)
	small, full := load(t, minimal), load(t, diskCleanup)
	uses := nodes.walk(t, small["steps"], "minimal:")
	uses = append(uses, nodes.walk(t, small["on_failure"], "minimal:on_failure")...)
	uses = append(uses, nodes.walk(t, full["steps"], "disk-cleanup:")...)
	uses = append(uses, nodes.walk(t, full["on_failure"], "disk-cleanup:on_failure")...)
	if n := report(t, uses); n != 0 {
		t.Errorf("%d steps retry an unsafe node", n)
	}
}

// A step whose node is unsafe runs once (D14), so it may not have a retry.
func TestRetryOnAnUnsafeNode(t *testing.T) {
	nodes := loadCatalog(t)
	probe := func(d object) {
		set(at(step(d, "check_hosts"), "steps", 0), "retry", object{"max_attempts": 3})
	}
	accepts(t, compile(t, load(t, workflowSchema)), diskCleanup, []variant{
		{"retry on an unsafe node still passes the JSON Schema (the schema cannot see manifests)", probe},
	})
	doc := load(t, diskCleanup)
	probe(doc)

	unsafe := report(t, nodes.walk(t, doc["steps"], "probe:"))
	t.Run("second stage rejects retry on an unsafe node", func(t *testing.T) {
		if unsafe != 1 {
			t.Errorf("found %d, want 1", unsafe)
		}
	})
	nodes["ssh.exec"]["idempotency"] = "keyed"
	keyed := report(t, nodes.walk(t, doc["steps"], "probe-keyed:"))
	t.Run("second stage accepts retry once the node is marked keyed", func(t *testing.T) {
		if keyed != 0 {
			t.Errorf("found %d, want 0", keyed)
		}
	})
}
