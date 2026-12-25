package speccheck

import (
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/spec"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	workflowSchema = "schema/workflow.schema.json"
	manifestSchema = "schema/node-manifest.schema.json"

	minimal     = "examples/minimal.workflow.json"
	diskCleanup = "examples/disk-cleanup.workflow.json"
	sshManifest = "examples/ssh.manifest.json"
	discord     = "examples/discord.manifest.json"
)

type (
	object = map[string]any
	list   = []any
)

// load reads a spec file. Every call returns a new copy, which a test may change.
func load(t *testing.T, name string) object {
	t.Helper()
	f, err := spec.FS.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	doc, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return doc.(object)
}

// compile checks a schema against draft 2020-12 and gets it ready for use.
func compile(t *testing.T, doc object) *jsonschema.Schema {
	t.Helper()
	const url = "https://example.invalid/checked.json"
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource(url, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(url)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// variant is an example with one change made to it.
type variant struct {
	name   string
	change func(d object)
}

func accepts(t *testing.T, s *jsonschema.Schema, example string, variants []variant) {
	t.Helper()
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			doc := load(t, example)
			v.change(doc)
			if err := s.Validate(doc); err != nil {
				t.Errorf("should be valid: %v", err)
			}
		})
	}
}

func rejects(t *testing.T, s *jsonschema.Schema, example string, variants []variant) {
	t.Helper()
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			doc := load(t, example)
			v.change(doc)
			if err := s.Validate(doc); err == nil {
				t.Error("should be rejected")
			}
		})
	}
}

// Finding places in a document. A name that is not there panics, which is what
// should happen when an example changes and a variant no longer fits it.

func at(d object, key string, i int) object { return d[key].(list)[i].(object) }

func in(d object, key string) object { return d[key].(object) }

func step(d object, id string) object {
	for _, s := range d["steps"].(list) {
		if s := s.(object); s["id"] == id {
			return s
		}
	}
	panic("no step " + id)
}

func set(d object, key string, value any) {
	if d == nil {
		panic("nothing to change")
	}
	d[key] = value
}

func remove(d object, key string) {
	if _, ok := d[key]; !ok {
		panic("nothing to remove: " + key)
	}
	delete(d, key)
}

func TestExamplesAreValid(t *testing.T) {
	workflows, manifests := compile(t, load(t, workflowSchema)), compile(t, load(t, manifestSchema))
	same := func(object) {}
	accepts(t, workflows, minimal, []variant{{"minimal.workflow.json", same}})
	accepts(t, workflows, diskCleanup, []variant{{"disk-cleanup.workflow.json", same}})
	accepts(t, manifests, sshManifest, []variant{{"ssh.manifest.json", same}})
	accepts(t, manifests, discord, []variant{{"discord.manifest.json", same}})
}

func TestBrokenWorkflowsAreRejected(t *testing.T) {
	schedule := func(d object) object { return at(d, "triggers", 0) }
	webhook := func(d object) object { return at(d, "triggers", 1) }
	tool := func(d object) object { return at(step(d, "triage"), "tools", 0) }
	firstCase := func(d object) object { return at(step(d, "escalate"), "cases", 0) }
	retry := object{"max_attempts": 2}

	rejects(t, compile(t, load(t, workflowSchema)), diskCleanup, []variant{
		{"workflow: unknown top-level key", func(d object) { set(d, "stepz", list{}) }},
		{"workflow: catch_up of zero (say none instead)", func(d object) { set(schedule(d), "catch_up", 0) }},
		{"workflow: catch_up negative", func(d object) { set(schedule(d), "catch_up", -1) }},
		{"workflow: catch_up as a fraction", func(d object) { set(schedule(d), "catch_up", 2.5) }},
		{"workflow: catch_up with an unknown word", func(d object) { set(schedule(d), "catch_up", "all") }},
		{"workflow: catch_up as a number in quotes", func(d object) { set(schedule(d), "catch_up", "10") }},
		{"workflow: the old on_missed key", func(d object) { set(schedule(d), "on_missed", "last") }},
		{"workflow: catch_up on a webhook trigger", func(d object) { set(webhook(d), "catch_up", 5) }},
		{"workflow: missing schema_version", func(d object) { remove(d, "schema_version") }},
		{"workflow: wrong schema_version", func(d object) { set(d, "schema_version", "v2") }},
		{"workflow: empty steps", func(d object) { set(d, "steps", list{}) }},
		{"workflow: unknown step type", func(d object) { set(step(d, "settle"), "type", "parallel") }},
		{"workflow: misspelled step field", func(d object) { set(step(d, "check_hosts"), "concurency", 3) }},
		{"workflow: step id with capitals and dash", func(d object) { set(step(d, "settle"), "id", "Bad-Id") }},
		{"workflow: node step without node", func(d object) { remove(step(d, "report"), "node") }},
		{"workflow: node ref without module", func(d object) { set(step(d, "report"), "node", "send_message") }},
		{"workflow: loop without max_iterations", func(d object) { remove(step(d, "verify"), "max_iterations") }},
		{"workflow: loop until not an expression", func(d object) { set(step(d, "verify"), "until", "exit_code == 0") }},
		{"workflow: foreach without steps", func(d object) { remove(step(d, "check_hosts"), "steps") }},
		{"workflow: nested step broken", func(d object) { set(at(step(d, "check_hosts"), "steps", 0), "typo", true) }},
		{"workflow: agent without budget", func(d object) { remove(step(d, "triage"), "budget") }},
		{"workflow: agent budget without max_turns", func(d object) { remove(in(step(d, "triage"), "budget"), "max_turns") }},
		{"workflow: agent tool with unknown field", func(d object) { set(tool(d), "sudo", true) }},
		{"workflow: retry on an approval", func(d object) { set(step(d, "confirm_report"), "retry", retry) }},
		{"workflow: retry on an agent", func(d object) { set(step(d, "triage"), "retry", retry) }},
		{"workflow: require_approval on a wait", func(d object) { set(step(d, "settle"), "require_approval", true) }},
		{"workflow: approval without message", func(d object) { remove(step(d, "confirm_report"), "message") }},
		{"workflow: approval with empty approvers", func(d object) { set(step(d, "confirm_report"), "approvers", list{}) }},
		{"workflow: wait with both for and until", func(d object) { set(step(d, "settle"), "until", "2027-01-01T00:00:00Z") }},
		{"workflow: wait with neither", func(d object) { remove(step(d, "settle"), "for") }},
		{"workflow: wait with a timeout", func(d object) { set(step(d, "settle"), "timeout", "1h") }},
		{"workflow: bad duration", func(d object) { set(step(d, "confirm_report"), "timeout", "12 hours") }},
		{"workflow: on_error unknown value", func(d object) { set(step(d, "report"), "on_error", "ignore") }},
		{"workflow: webhook trigger without auth", func(d object) { remove(webhook(d), "auth") }},
		{"workflow: webhook hmac without credential", func(d object) { remove(in(webhook(d), "auth"), "credential") }},
		{"workflow: webhook credential name with a space", func(d object) { set(in(webhook(d), "auth"), "credential", "alert hook") }},
		{"workflow: credential name with capitals", func(d object) { set(in(step(d, "report"), "credentials"), "webhook", "Ops") }},
		{"workflow: credential name of 64 characters", func(d object) { set(in(step(d, "report"), "credentials"), "webhook", strings.Repeat("a", 64)) }},
		{"workflow: schedule with 4 cron fields", func(d object) { set(schedule(d), "cron", "0 2 * *") }},
		{"workflow: schedule with webhook field", func(d object) { set(schedule(d), "path", "/x") }},
		{"workflow: input schema not an object schema", func(d object) { set(d, "input", object{"type": "string"}) }},
		{"workflow: priority out of range", func(d object) { set(d, "priority", 500) }},
		{"workflow: concurrency without limit", func(d object) { set(d, "concurrency", object{"on_limit": "skip"}) }},
		{"workflow: switch without cases", func(d object) { remove(step(d, "escalate"), "cases") }},
		{"workflow: switch with empty cases", func(d object) { set(step(d, "escalate"), "cases", list{}) }},
		{"workflow: switch case without when", func(d object) { remove(firstCase(d), "when") }},
		{"workflow: switch case without id", func(d object) { remove(firstCase(d), "id") }},
		{"workflow: switch case named default", func(d object) { set(firstCase(d), "id", "default") }},
		{"workflow: switch case when not an expression", func(d object) { set(firstCase(d), "when", "true") }},
		{"workflow: switch case with unknown field", func(d object) { set(firstCase(d), "otherwise", list{}) }},
		{"workflow: switch with retry", func(d object) { set(step(d, "escalate"), "retry", retry) }},
		{"workflow: switch default empty", func(d object) { set(step(d, "escalate"), "default", list{}) }},
		{"workflow: cases on a node step", func(d object) { set(step(d, "report"), "cases", list{}) }},
		{"workflow: tool marker with extra key", func(d object) { set(in(in(tool(d), "with"), "host"), "default", "x") }},
		{"workflow: tool marker false", func(d object) { set(in(tool(d), "with"), "command", object{"$from_agent": false}) }},
		{"workflow: tool marker empty text", func(d object) { set(in(tool(d), "with"), "command", object{"$from_agent": ""}) }},
		{"workflow: tool marker a number", func(d object) { set(in(tool(d), "with"), "command", object{"$from_agent": 1}) }},
		{"workflow: $from_agent in a node step", func(d object) { set(in(step(d, "report"), "with"), "content", object{"$from_agent": true}) }},
	})
}

func TestWorkflowVariantsStayLegal(t *testing.T) {
	schedule := func(d object) object { return at(d, "triggers", 0) }
	tool := func(d object) object { return at(step(d, "triage"), "tools", 0) }

	accepts(t, compile(t, load(t, workflowSchema)), diskCleanup, []variant{
		{"workflow variant: credential name of 63 characters", func(d object) { set(in(step(d, "report"), "credentials"), "webhook", strings.Repeat("a", 63)) }},
		{"workflow variant: webhook with auth none", func(d object) { set(at(d, "triggers", 1), "auth", object{"type": "none"}) }},
		{"workflow variant: wait until timestamp", func(d object) {
			remove(step(d, "settle"), "for")
			set(step(d, "settle"), "until", "2027-01-01T00:00:00Z")
		}},
		{"workflow variant: foreach over literal array", func(d object) { set(step(d, "check_hosts"), "items", list{"a", "b"}) }},
		{"workflow variant: needs empty list", func(d object) { set(step(d, "settle"), "needs", list{}) }},
		{"workflow variant: per-step ui block", func(d object) { set(step(d, "report"), "ui", object{"x": 1, "note": "anything"}) }},
		{"workflow variant: agent with no tools", func(d object) { remove(step(d, "triage"), "tools") }},
		{"workflow variant: loop without until", func(d object) { remove(step(d, "verify"), "until") }},
		{"workflow variant: switch without default", func(d object) { remove(step(d, "escalate"), "default") }},
		{"workflow variant: tool with every param fixed", func(d object) {
			set(tool(d), "with", object{"user": "ops", "host": "app-1.internal", "command": "uptime"})
		}},
		{"workflow variant: tool param fixed to an object", func(d object) {
			set(in(tool(d), "with"), "port", object{"note": "plain object"})
		}},
		{"workflow variant: schedule without catch_up", func(d object) { remove(schedule(d), "catch_up") }},
		{"workflow variant: catch_up as a larger number", func(d object) { set(schedule(d), "catch_up", 250) }},
		{"workflow variant: catch_up none", func(d object) { set(schedule(d), "catch_up", "none") }},
		{"workflow variant: catch_up unlimited", func(d object) { set(schedule(d), "catch_up", "unlimited") }},
	})
}

// The schema and the credentials table each have the pattern for a credential's name.
func TestCredentialNamesMatchTheTable(t *testing.T) {
	sql, err := spec.FS.ReadFile("db/001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	pattern := in(in(load(t, workflowSchema), "$defs"), "credential_name")["pattern"].(string)
	if !strings.Contains(string(sql), "CHECK (name ~ '"+pattern+"')") {
		t.Errorf("the credentials table does not have the pattern %s", pattern)
	}
}

func TestBrokenManifestsAreRejected(t *testing.T) {
	s := compile(t, load(t, manifestSchema))
	node := func(d object) object { return at(d, "nodes", 0) }
	rejects(t, s, sshManifest, []variant{
		{"manifest: unknown capability", func(d object) { set(node(d), "capabilities", list{"net.outbound", "root.everything"}) }},
		{"manifest: missing idempotency", func(d object) { remove(node(d), "idempotency") }},
		{"manifest: missing capabilities", func(d object) { remove(node(d), "capabilities") }},
		{"manifest: params not an object schema", func(d object) { set(node(d), "params", object{"type": "string"}) }},
		{"manifest: bad version", func(d object) { set(d, "version", "1.0") }},
		{"manifest: module with dot", func(d object) { set(d, "module", "aws.s3") }},
		{"manifest: no nodes", func(d object) { set(d, "nodes", list{}) }},
		{"manifest: unknown node field", func(d object) { set(node(d), "sandbox", false) }},
		{"manifest: credential type without schema", func(d object) { remove(in(in(d, "credential_types"), "key"), "schema") }},
	})
	accepts(t, s, sshManifest, []variant{
		{"manifest variant: no capabilities", func(d object) {
			set(node(d), "capabilities", list{})
			set(node(d), "idempotency", "safe")
		}},
	})
}
