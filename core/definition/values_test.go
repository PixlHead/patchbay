package definition

import (
	"archive/zip"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A schedule must have a next slot.
func TestSchedule(t *testing.T) {
	trigger := func(cron, more string) string {
		return flow(wait("a"), `"triggers": [{"id": "t", "type": "schedule", "cron": "`+cron+`"`+more+`}],`)
	}
	cron := func(message string) string { return "trigger t: schedule: cron: " + message }
	zone := func(name string) []string {
		return []string{`trigger t: schedule: timezone: "` + name + `" is not a time zone: write an IANA name with its exact spelling, such as Europe/Berlin`}
	}
	cases := []wrong{
		{"values out of range", trigger("99 99 * * *", ""), []string{
			cron(`"99" cannot be the minute: use 0 to 59`), cron(`"99" cannot be the hour: use 0 to 23`)}},
		{"a day 0", trigger("0 0 0 * *", ""), []string{cron(`"0" cannot be the day of the month: use 1 to 31`)}},
		{"a month 13", trigger("0 0 1 13 *", ""), []string{cron(`"13" cannot be the month: use 1 to 12, or jan to dec`)}},
		{"a day of the week 8", trigger("0 0 * * 8", ""), []string{cron(`"8" cannot be the day of the week: use 0 to 7, or sun to sat`)}},
		{"a word", trigger("0 noon * * *", ""), []string{cron(`"noon" cannot be the hour: use 0 to 23`)}},
		{"a sign", trigger("+5 0 * * *", ""), []string{cron(`"+5" cannot be the minute: use 0 to 59`)}},
		{"a list with a gap", trigger("0,,5 0 * * *", ""), []string{cron(`"" cannot be the minute: use 0 to 59`)}},
		{"a range out of range", trigger("0 20-24 * * *", ""), []string{cron(`"24" cannot be the hour: use 0 to 23`)}},
		{"a range that runs backwards", trigger("0 0 * * fri-mon", ""), []string{cron(`the day of the week range "fri-mon" runs backwards`)}},
		{"a step of 0", trigger("*/0 0 * * *", ""), []string{cron(`the minute step "*/0" must end in a whole number above 0`)}},
		{"a step that is no number", trigger("*/x 0 * * *", ""), []string{cron(`the minute step "*/x" must end in a whole number above 0`)}},
		{"a step without a range", trigger("5/15 0 * * *", ""), []string{cron(`the minute step "5/15" needs a range, such as 5-59/15`)}},
		{"a word for a whole line", trigger("@daily 0 0 0 0", ""), []string{
			cron(`"@daily" cannot be the minute: use 0 to 59`), cron(`"0" cannot be the day of the month: use 1 to 31`),
			cron(`"0" cannot be the month: use 1 to 12, or jan to dec`)}},
		// The schema counts a no-break space as part of a field, other readers do not.
		{"a space that is not one", trigger("0\u00a02 * * * *", ""), []string{cron("\"0\\u00a02 * * * *\" must have five fields, such as 0 2 * * *")}},
		{"30 February", trigger("0 0 30 2 *", ""), []string{cron(`"0 0 30 2 *" never comes: no month it names has a day 30`)}},
		{"30 February and a step from *", trigger("0 0 30 2 */2", ""), []string{cron(`"0 0 30 2 */2" never comes: no month it names has a day 30`)}},
		{"the 31st of short months", trigger("0 0 31 2,4,6,9,11 *", ""), []string{cron(`"0 0 31 2,4,6,9,11 *" never comes: no month it names has a day 31`)}},

		{"an unknown time zone", trigger("0 2 * * *", `, "timezone": "Europe/Berlim"`), zone("Europe/Berlim")},
		{"an offset", trigger("0 2 * * *", `, "timezone": "+02:00"`), zone("+02:00")},
		{"a path", trigger("0 2 * * *", `, "timezone": "../UTC"`), zone("../UTC")},
		{"the zone of the machine", trigger("0 2 * * *", `, "timezone": "Local"`), zone("Local")},
		{"lower case", trigger("0 2 * * *", `, "timezone": "europe/berlin"`), zone("europe/berlin")},
		{"upper case", trigger("0 2 * * *", `, "timezone": "EUROPE/BERLIN"`), zone("EUROPE/BERLIN")},
		{"utc in lower case", trigger("0 2 * * *", `, "timezone": "utc"`), zone("utc")},
		// These are files next to the zones on some machines.
		{"a file of macOS", trigger("0 2 * * *", `, "timezone": "posixrules"`), zone("posixrules")},
		{"a folder of Linux", trigger("0 2 * * *", `, "timezone": "posix/Europe/Berlin"`), zone("posix/Europe/Berlin")},
		{"UTC", trigger("0 2 * * *", `, "timezone": "UTC"`), nil},
		{"a known time zone", trigger("0 2 * * *", `, "timezone": "America/Argentina/Buenos_Aires"`), nil},

		// It is stored with a next slot all the same.
		{"a trigger that is not enabled", trigger("0 0 30 2 *", `, "enabled": false`), []string{cron(`"0 0 30 2 *" never comes: no month it names has a day 30`)}},
		{"the second of two", flow(wait("a"), `"triggers": [{"id": "good", "type": "schedule", "cron": "0 2 * * *"}, {"id": "t", "type": "schedule", "cron": "60 2 * * *"}],`),
			[]string{cron(`"60" cannot be the minute: use 0 to 59`)}},
		{"a webhook has no schedule", flow(wait("a"), `"triggers": [{"id": "t", "type": "webhook", "path": "/x", "auth": {"type": "none"}}],`), nil},
	}
	for _, line := range []string{
		"* * * * *", "0 2 * * *", "59 23 31 12 7", "0 0 * * 0", "*/15 9-17 * * mon-fri", "0,30 0-23/2 1,15 JAN,jul Sun",
		"0 0 29 2 *", "0 0 30,31 1-2 *", "0 0 31 4,5 *", "*/90 0 * * *", "0 0 30 2 mon", "0 0 30 2 0-6/2", "0 0 */30 2 mon", "05 02 * * *", `0\t2  * * *`,
	} {
		cases = append(cases, wrong{"fine: " + line, trigger(line, ""), nil})
	}
	check(t, cases)
}

// The list of zones is the one that this version of Go carries, and each one loads.
// After an update of Go that changes the zones, write zones.txt again from the zip.
func TestZoneList(t *testing.T) {
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.OpenReader(filepath.Join(strings.TrimSpace(string(root)), "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer z.Close()
	var want []string
	for _, f := range z.File {
		if !strings.HasSuffix(f.Name, "/") {
			want = append(want, f.Name)
		}
	}
	slices.Sort(want)
	if !slices.Equal(zones, want) {
		t.Errorf("zones.txt has %d zones and Go has %d, or they differ", len(zones), len(want))
	}
	for _, name := range zones {
		if _, err := time.LoadLocation(name); err != nil {
			t.Error(err)
		}
	}
}

// The schema calls a trigger's input static, so an expression in it is plain text.
func TestTriggerInputIsPlainText(t *testing.T) {
	const text = "${nope} ${ $${"
	w, err := Load([]byte(flow(wait("a"), `"triggers": [{"id": "t", "type": "schedule", "cron": "0 2 * * *", "input": {"x": ["`+text+`"]}}],`)), nodes(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := w.Triggers[0].Input["x"].([]any)[0]; got != text {
		t.Errorf("got %q, want %q", got, text)
	}
}

// A wait ends at a timestamp, or at what one expression gives.
func TestWaitUntil(t *testing.T) {
	until := func(text string) string { return flow(`{"id": "a", "type": "wait", "until": "` + text + `"}`) }
	neither := func(text string) []string {
		return []string{`a: wait: until: "` + text + `" is neither a timestamp, such as 2027-01-31T09:00:00Z, nor an expression`}
	}
	var cases []wrong
	for _, text := range []string{
		"tomorrow", "", "2027-01-31", "2027-01-31T09:00:00", "2027-01-31 09:00:00Z", "2027-02-30T09:00:00Z", "2027-01-31T24:00:00Z",
		"2027-01-31T9:00:00Z", "2027-01-31T09:00:00,5Z", "2027-01-31T09:00:00+24:00", "$${run.started_at}",
	} {
		cases = append(cases, wrong{"wrong: " + text, until(text), neither(text)})
	}
	for _, text := range []string{
		"2027-01-31T09:00:00Z", "2027-01-31T09:00:00.25+05:30", "2020-01-01T00:00:00Z", "${run.started_at}", "${input.day + 'T09:00:00Z'}",
	} {
		cases = append(cases, wrong{"fine: " + text, until(text), nil})
	}
	cases = append(cases,
		wrong{"text around an expression", until("${input.day}T09:00:00Z"),
			[]string{"a: expression: until: must be one ${...} expression and nothing else"}},
		wrong{"an expression that never ends", until("${run.started_at"),
			[]string{`a: expression: until: "${" is never closed; write "$${" for a plain "${"`}},
		wrong{"inside a container", flow(`{"id": "l", "type": "loop", "max_iterations": 1, "steps": [{"id": "a", "type": "wait", "until": "soon"}]}`),
			[]string{`l/a: wait: until: "soon" is neither a timestamp, such as 2027-01-31T09:00:00Z, nor an expression`}},
	)
	check(t, cases)
}

// input and output_schema must be sound JSON Schemas.
func TestJSONSchemas(t *testing.T) {
	input := func(more string) string { return flow(wait("a"), `"input": {"type": "object", `+more+`},`) }
	agent := func(more string) string {
		return `{"id": "a", "type": "agent", "model": {"provider": "p", "name": "n"}, "prompt": "x", "budget": {"max_turns": 1}, "output_schema": {"type": "object", ` + more + `}}`
	}
	const types = `value must be one of 'array', 'boolean', 'integer', 'null', 'number', 'object', 'string'; or got string, want array`
	check(t, []wrong{
		{"an unknown type", input(`"properties": {"x": {"type": "strnig"}}`),
			[]string{`workflow: json-schema: input.properties.x.type: ` + types}},
		{"several mistakes, in order", input(`"required": "x", "properties": {"x": 7, "b": {"minimum": "5"}}`), []string{
			`workflow: json-schema: input.properties.b.minimum: got string, want number`,
			`workflow: json-schema: input.properties.x: got number, want boolean or object`,
			`workflow: json-schema: input.required: got string, want array`}},
		{"a pattern that is not one", input(`"properties": {"x": {"pattern": "("}}`),
			[]string{"workflow: json-schema: input.properties.x.pattern: '(' is not valid regex: error parsing regexp: missing closing ): `(`"}},
		{"a name that is not a pattern", input(`"properties": {"x": {"type": "object", "patternProperties": {"(": {}}}}`),
			[]string{`workflow: json-schema: input.properties.x.patternProperties: "(" is not an allowed name`}},
		{"a reference to nothing", input(`"properties": {"x": {"$ref": "#/$defs/nope"}}`),
			[]string{`workflow: json-schema: input: json-pointer in "#/$defs/nope" not found`}},
		{"a reference to a file", input(`"properties": {"x": {"$ref": "other.json"}}`),
			[]string{`workflow: json-schema: input: failing loading "other.json": a schema may not refer to other.json`}},
		{"another draft", input(`"$schema": "http://json-schema.org/draft-07/schema#"`),
			[]string{`workflow: json-schema: input.$schema: "http://json-schema.org/draft-07/schema#" is not the draft in use, https://json-schema.org/draft/2020-12/schema`}},
		{"an agent's output_schema", flow(agent(`"properties": {"x": {"type": "strnig"}}`)),
			[]string{`a: json-schema: output_schema.properties.x.type: ` + types}},
		{"an agent inside a container", flow(`{"id": "l", "type": "loop", "max_iterations": 1, "steps": [` + agent(`"required": "x"`) + `]}`),
			[]string{`l/a: json-schema: output_schema.required: got string, want array`}},
		{"sound ones", flow(agent(`"properties": {"x": {"type": ["string", "null"], "pattern": "^a"}}`),
			`"input": {"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object", "properties": {"x": {"$ref": "#/$defs/y"}, "deep": {"$ref": "#"}}, "$defs": {"y": {"type": "integer"}}},`), nil},
	})
}
