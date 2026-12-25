package definition

import (
	"encoding/json/jsontext"
	"slices"
	"strings"
	"testing"
)

func store(t *testing.T, doc string) Stored {
	t.Helper()
	s, err := Store([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// options is a definition with one value of any kind in it.
func options(value string) string {
	return flow(`{"id": "a", "type": "node", "node": "test.get", "with": {"options": {"v": ` + value + `}}}`)
}

// The definition refuses what cannot be stored, and names its place.
func TestStorable(t *testing.T) {
	large := func(n string) []string {
		return []string{"a: storable: with.options.v: " + n + " is too large: a number must fit in 64 bits"}
	}
	const nul = `contains \u0000, which the database cannot store`
	digits := "1" + strings.Repeat("0", 400)
	check(t, []wrong{
		{"a zero character in a parameter", options(`"a\u0000b"`), []string{"a: storable: with.options.v: " + nul}},
		{"in a list", options(`["a", ["\u0000"]]`), []string{"a: storable: with.options.v[1][0]: " + nul}},
		{"in a name", options(`{"a\u0000b": 1}`), []string{`a: storable: with.options.v: the name "a\x00b" ` + nul}},
		{"in the workflow's own text", flow(wait("a"), `"name": "\u0000",`), []string{"workflow: storable: name: " + nul}},
		{"in a ui block, which is stored too", flow(wait("a", `"ui": {"note": "\u0000"}`)), []string{"a: storable: ui.note: " + nul}},
		{"in a trigger", flow(wait("a"), `"triggers": [{"id": "t", "type": "schedule", "cron": "0 2 * * *", "input": {"x": "\u0000"}}],`),
			[]string{"trigger t: storable: input.x: " + nul}},
		{"in a nested step", flow(`{"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + wait("b", `"name": "\u0000"`) + `]}`),
			[]string{"l/b: storable: name: " + nul}},
		{"an exponent that is too large", options("1e400"), large("1e400")},
		{"below zero", options("-1e400"), large("-1e400")},
		{"an exponent of nine digits", options("1e999999999"), large("1e999999999")},
		{"a fraction that is too large", options("2.5e308"), large("2.5e308")},
		{"too large, with every digit", options(digits), large(digits[:40] + "...")},
		{"too large in a field of the engine", flow(`{"id": "a", "type": "agent", "model": {"provider": "p", "name": "n"}, "prompt": "x", "budget": {"max_turns": 1, "max_cost_usd": 1e400}}`),
			[]string{"a: storable: budget.max_cost_usd: 1e400 is too large: a number must fit in 64 bits"}},
		{"together with a broken rule", flow(`{"id": "a", "type": "node", "node": "test.nope", "name": "\u0000"}`),
			[]string{"a: storable: name: " + nul, `a: node: node: there is no node "test.nope"`}},
		{"the largest number", options("1.7976931348623157e308"), nil},
		{"next to nothing", options("1e-999999999"), nil},
		{"the text \\u0000", options(`"\\u0000"`), nil},
	})
}

// Two webhooks of one workflow cannot have one route.
func TestSharedRoute(t *testing.T) {
	hooks := func(first, second string) string {
		hook := func(id, more string) string {
			return `{"id": "` + id + `", "type": "webhook", "auth": {"type": "none"}, ` + more + `}`
		}
		return flow(wait("a"), `"triggers": [`+hook("one", first)+", "+hook("two", second)+`],`)
	}
	taken := func(route string) []string {
		return []string{"trigger two: route: path: " + route + " is used by trigger one"}
	}
	check(t, []wrong{
		{"the same", hooks(`"path": "/x", "method": "PUT"`, `"path": "/x", "method": "PUT"`), taken("PUT /x")},
		{"one by default", hooks(`"path": "/x", "method": "POST"`, `"path": "/x"`), taken("POST /x")},
		{"one is not enabled", hooks(`"path": "/x", "enabled": false`, `"path": "/x"`), taken("POST /x")},
		{"another method", hooks(`"path": "/x"`, `"path": "/x", "method": "GET"`), nil},
		{"another path", hooks(`"path": "/x"`, `"path": "/x/y"`), nil},
	})
}

func TestCanonicalNumber(t *testing.T) {
	for in, want := range map[string]string{
		"0": "0", "-0": "0", "-0.0": "0", "0e999999999": "0", "0.000": "0",
		"1": "1", "1.0": "1", "1e0": "1", "10": "10", "1e1": "10", "0.1e2": "10", "-1.50e1": "-15", "0.05e2": "5",
		"9007199254740992": "9007199254740992", "9007199254740993": "9007199254740993", "9007199254740993.0": "9007199254740993",
		"9007199254740993.5": "9007199254740994", "1e21": "1000000000000000000000", "1.5E+22": "15000000000000000000000",
		"0.5": "0.5", "0.10": "0.1", "1.25e-1": "0.125", "0.1000000000000000000001": "0.1", "1e-7": "1e-7", "0.0000001": "1e-7", "-2.5e-9": "-2.5e-9",
		"5e-324": "5e-324", "1e-400": "0", "1e-99999999999999999999": "0", "0.0001e-9223372036854775808": "0",
		"1e308": "1" + strings.Repeat("0", 308),
	} {
		got := canonicalNumber(in)
		if got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
		if again := canonicalNumber(got); again != got {
			t.Errorf("%s: %s becomes %s", in, got, again)
		}
	}
}

// How the file is written makes no difference to the hash, and what it says does.
func TestFixedForm(t *testing.T) {
	same := [][2]string{
		{`{"id": "x", "steps": [], "n": 1}`, "{\"n\":1,\n\t\"steps\":[ ],\"id\":\"x\"}"},
		{options("1"), options("1.0")},
		{options("100"), options("1e2")},
		{options(`"é/\u000a<"`), options(`"\u00e9\/\n\u003c"`)},
	}
	for _, pair := range same {
		if a, b := store(t, pair[0]), store(t, pair[1]); a.SHA256 != b.SHA256 {
			t.Errorf("not the same:\n%s\n%s", a.Definition, b.Definition)
		}
	}
	different := [][2]string{
		{options("9007199254740993"), options("9007199254740992")},
		{options("1"), options(`"1"`)},
		{options("null"), options("false")},
		{options("[1, 2]"), options("[2, 1]")},
		// Defaults are not filled in.
		{flow(wait("a")), flow(wait("a"), `"priority": 50,`)},
	}
	for _, pair := range different {
		if a, b := store(t, pair[0]), store(t, pair[1]); a.SHA256 == b.SHA256 {
			t.Errorf("the same: %s", a.Definition)
		}
	}
	// Without numbers the form is RFC 8785, also in the order of the keys.
	const doc = `{"\ufb33": "\u0001\u001f\"\\", "\ud83d\ude00": [true, null], "\u20ac": {}, "a": "\b\t\n\f\r</\u2028"}`
	want := jsontext.Value(doc)
	if err := want.Canonicalize(); err != nil {
		t.Fatal(err)
	}
	if got := store(t, doc).Definition; string(got) != string(want) {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Only the ui blocks of the workflow and of its steps are taken out.
func TestLayoutIsTakenOut(t *testing.T) {
	s := store(t, `{"id": "x", "ui": {"zoom": 2}, "output": {"ui": 1}, "input": {"properties": {"ui": {}}},
		"steps": [
			{"id": "a", "type": "node", "with": {"ui": "mine", "steps": [{"id": "z", "ui": 1}]}, "ui": {"x": 1}},
			{"id": "each", "type": "foreach", "steps": [{"id": "b", "type": "approval", "details": {"ui": 2}, "ui": {"x": 2}}]},
			{"id": "pick", "type": "switch", "ui": {}, "cases": [{"id": "c1", "steps": [{"id": "c", "type": "wait", "ui": {"x": 3}}]}],
			 "default": [{"id": "l", "type": "loop", "steps": [{"id": "d", "type": "wait", "ui": {"x": 4}}]}]}],
		"on_failure": [{"id": "a", "type": "wait", "ui": {"x": 5}}]}`)
	const definition = `{"id":"x","input":{"properties":{"ui":{}}},"on_failure":[{"id":"a","type":"wait"}],"output":{"ui":1},"steps":[` +
		`{"id":"a","type":"node","with":{"steps":[{"id":"z","ui":1}],"ui":"mine"}},` +
		`{"id":"each","steps":[{"details":{"ui":2},"id":"b","type":"approval"}],"type":"foreach"},` +
		`{"cases":[{"id":"c1","steps":[{"id":"c","type":"wait"}]}],"default":[{"id":"l","steps":[{"id":"d","type":"wait"}],"type":"loop"}],"id":"pick","type":"switch"}]}`
	const layout = `{"steps":{"@on_failure/a":{"x":5},"a":{"x":1},"each/b":{"x":2},"pick":{},"pick/c1/c":{"x":3},"pick/default/l/d":{"x":4}},"workflow":{"zoom":2}}`
	if string(s.Definition) != definition {
		t.Errorf("definition\ngot  %s\nwant %s", s.Definition, definition)
	}
	if string(s.Layout) != layout {
		t.Errorf("layout\ngot  %s\nwant %s", s.Layout, layout)
	}
	if s := store(t, flow(wait("a"))); s.Layout != nil {
		t.Errorf("a layout from nothing: %s", s.Layout)
	}
}

// A change to the fixed form would give every saved definition a new version. If this
// fails, the form has changed.
func TestExampleHashes(t *testing.T) {
	for name, want := range map[string]string{
		"minimal":      "5678557e4f5560dcbc84a07624e11e94a17d0a6b9bf90e9a8fdb2c7299a36faa",
		"disk-cleanup": "f7d52db829da3eaaa5d27188b082f2dbec59680d81c398934d54eba25c6a78d3",
	} {
		if got := store(t, string(example(t, name))).SHA256; got != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
}

func TestTriggersOf(t *testing.T) {
	// The time zone and the node no longer exist.
	triggers, err := TriggersOf([]byte(flow(`{"id": "a", "type": "node", "node": "gone.gone"}`,
		`"triggers": [{"id": "s", "type": "schedule", "cron": "0 2 * * *", "timezone": "Europe/Gone"}, {"id": "u", "type": "schedule", "cron": "0 2 * * *"}, {"id": "w", "type": "webhook", "path": "/x", "enabled": false}],`)))
	if err != nil || len(triggers) != 3 {
		t.Fatal(triggers, err)
	}
	if s, u, w := triggers[0], triggers[1], triggers[2]; s.Timezone != "Europe/Gone" || !*s.Enabled || u.Timezone != "UTC" || w.Method != "POST" || *w.Enabled {
		t.Errorf("%+v", triggers)
	}
}

func TestModules(t *testing.T) {
	c := nodes(t)
	for name, want := range map[string][]string{"minimal": {"discord"}, "disk-cleanup": {"discord", "ssh"}} {
		w, err := Load(example(t, name), c)
		if err != nil {
			t.Fatal(err)
		}
		if got := w.Modules(); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	for name, doc := range nested(`{"id": "a", "type": "node", "node": "test.get"}`) {
		w, err := Load([]byte(doc), c)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := w.Modules(); !slices.Equal(got, []string{"test"}) {
			t.Errorf("only in %s: got %v", name, got)
		}
	}
}
