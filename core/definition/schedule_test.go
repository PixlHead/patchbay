package definition

import (
	"strings"
	"testing"
)

// The input of a schedule and the defaults are all there is, so a save checks them.
func TestInputOfASchedule(t *testing.T) {
	with := func(schema, input string) string {
		return flow(wait("a"), `"input": `+schema+`, "triggers": [{"id": "nightly", "type": "schedule", "cron": "0 2 * * *"`+input+`}], `)
	}
	const host = `{"type": "object", "required": ["host"], "properties": {"host": {"type": "string"}, "port": {"type": "integer", "default": 22}}}`
	check(t, []wrong{
		{"nothing given", with(host, ``), []string{`trigger nightly: schema: input: "host" is missing`}},
		{"a wrong type", with(host, `, "input": {"host": 5}`), []string{`trigger nightly: schema: input.host: got number, want string`}},
		{"it fits, with a default", with(host, `, "input": {"host": "a"}`), nil},
		{"the default does not", with(`{"type": "object", "properties": {"port": {"type": "integer", "default": "x"}}}`, ``),
			[]string{`trigger nightly: schema: input.port: got string, want integer`}},
		{"switched off, which is checked too", with(host, `, "enabled": false`), []string{`trigger nightly: schema: input: "host" is missing`}},
		{"a number that no run could have", with(host, `, "input": {"host": "a", "n": 1e-999}`), []string{`trigger nightly: storable: input.n: 1e-999 is too close to zero: a number must fit in 64 bits`}},
		{"one that nothing can store is reported once", with(host, `, "input": {"host": "a", "n": 1e999}`), []string{`trigger nightly: storable: input.n: 1e999 is too large: a number must fit in 64 bits`}},
		{"too much work", with(`{"type": "object", "properties": {"x": {"pattern": "((a?){30}){30}b"}}}`, `, "input": {"x": "`+strings.Repeat("a", 200_000)+`"}`),
			[]string{`trigger nightly: schema: input: checking it takes too much work`}},
		{"a webhook, whose caller gives the rest", flow(wait("a"), `"input": `+host+`, "triggers": [{"id": "hook", "type": "webhook", "path": "/x", "auth": {"type": "none"}}], `), nil},
	})
	// What is wrong with the schema is said once, and not again for each schedule.
	got := problemsOf(t, nodes(t), with(`{"type": "object", "properties": {"x": {"type": "nonsense"}}}`, ``))
	if len(got) != 1 || !strings.HasPrefix(got[0], "workflow: json-schema: ") {
		t.Errorf("a schema that is none: %q", got)
	}
}

// The input is that of the trigger. A default does not find its way into the definition.
func TestTriggerInput(t *testing.T) {
	w := workflowWith(t, `{"properties": {"port": {"default": 22}}}`)
	trigger := Trigger{Input: map[string]any{"host": "a"}}
	for range 2 {
		if got, err := w.TriggerInput(trigger); err != nil || string(got) != `{"host":"a","port":22}` {
			t.Errorf("got %s, %v", got, err)
		}
	}
	if len(trigger.Input) != 1 {
		t.Errorf("the trigger has %v", trigger.Input)
	}
	if got, err := w.TriggerInput(Trigger{}); err != nil || string(got) != `{"port":22}` {
		t.Errorf("without an input: %s, %v", got, err)
	}
}

func TestParseCatchUp(t *testing.T) {
	for text, want := range map[string]CatchUp{"none": {}, "unlimited": {Unlimited: true}, "1": {Max: 1}, "250": {Max: 250}} {
		if got, err := ParseCatchUp(text); err != nil || got != want {
			t.Errorf("%s: %v, %v", text, got, err)
		}
	}
	for _, text := range []string{"0", "-1", "ten", "1.5", "None", " 5", "", "99999999999999999999"} {
		if got, err := ParseCatchUp(text); err == nil {
			t.Errorf("%q was read as %v", text, got)
		}
	}
}
