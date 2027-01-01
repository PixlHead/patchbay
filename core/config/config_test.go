package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/core/policy"
	"github.com/PixlHead/patchbay/sdk/manifest"
	"github.com/PixlHead/patchbay/spec"
)

func read(t *testing.T, content string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Read(path)
	if err != nil {
		for line := range strings.Lines(err.Error()) {
			if !strings.HasPrefix(line, path+": ") {
				t.Errorf("the error does not name the file: %s", line)
			}
		}
		return nil, &wrongFile{strings.ReplaceAll(err.Error(), path+": ", "")}
	}
	return c, nil
}

type wrongFile struct{ text string }

func (w *wrongFile) Error() string { return w.text }

func TestReadExample(t *testing.T) {
	b, err := spec.FS.ReadFile("examples/engine-config.json")
	if err != nil {
		t.Fatal(err)
	}
	c, err := read(t, string(b))
	if err != nil {
		t.Fatal(err)
	}
	rules := map[manifest.Capability]policy.Rule{
		manifest.ExternalDelete: policy.Always, manifest.Spend: policy.Always, manifest.RemoteExec: policy.Agents,
		manifest.ProcessExec: policy.Agents, manifest.FSWrite: policy.Agents, manifest.ExternalWrite: policy.Agents,
	}
	if p := c.Policy; p == nil || !reflect.DeepEqual(p.RequireApproval, rules) || p.ApprovalTimeout != 24*time.Hour {
		t.Errorf("policy: %+v", p)
	}
	c.Policy = nil
	if want := (&Config{nil, &Notifier{"ops_pings", "https://patchbay.example.com"}, definition.CatchUp{Max: 10}, 3, "127.0.0.1:8080"}); !reflect.DeepEqual(c, want) {
		t.Errorf("got %+v, want %+v", c, want)
	}
}

func TestReadDefaults(t *testing.T) {
	for _, content := range []string{`{"config_version": "v1alpha1"}`, `{"config_version": "v1alpha1", "defaults": {}, "webhooks": {}}`} {
		if c, err := read(t, content); err != nil || !reflect.DeepEqual(c, Default()) || c.Policy != nil || c.CatchUp.Max != 10 || c.Restarts != 3 {
			t.Errorf("%s: %+v, %v", content, c, err)
		}
	}
	// An empty policy is one without rules, and not the same as none.
	if c, err := read(t, `{"config_version": "v1alpha1", "policy": {}}`); err != nil || c.Policy == nil || len(c.Policy.RequireApproval) != 0 {
		t.Errorf("an empty policy: %+v, %v", c, err)
	}
	// What the code uses is what the schema promises.
	defs := schemas.Config().Doc["properties"].(map[string]any)["defaults"].(map[string]any)["properties"].(map[string]any)
	for key, want := range map[string]string{"catch_up": "10", "restarts": "3"} {
		if got := defs[key].(map[string]any)["default"]; got.(interface{ String() string }).String() != want {
			t.Errorf("%s: the schema has the default %v", key, got)
		}
	}
}

func TestReadValues(t *testing.T) {
	for value, want := range map[string]definition.CatchUp{"1": {Max: 1}, "250": {Max: 250}, `"none"`: {}, `"unlimited"`: {Unlimited: true}} {
		if c, err := read(t, `{"config_version": "v1alpha1", "defaults": {"catch_up": `+value+`, "restarts": 0}}`); err != nil || c.CatchUp != want || c.Restarts != 0 {
			t.Errorf("catch_up %s: %+v, %v", value, c, err)
		}
	}
}

// Everything wrong is listed, with its key, and no value is quoted.
func TestReadMistakes(t *testing.T) {
	const secret = "Made-Up-Secret"
	with := func(rest string) string { return `{"config_version": "v1alpha1", ` + rest + `}` }
	const catchUp = `defaults.catch_up: must be a plain whole number above 0, "none" or "unlimited"`
	const restarts = "defaults.restarts: must be a plain whole number from 0 to 20"
	for _, tc := range []struct{ name, content, want string }{
		{"empty", ``, "line 1: unexpected EOF"},
		{"not JSON", "{\n\"config_version\": " + secret + "}", "line 2: config_version: invalid character 'M' at start of value"},
		{"a key twice", with(`"webhooks": {"listen": "a", "listen": "` + secret + `"}`), "line 1: webhooks.listen: duplicate object member name"},
		{"a list", `["` + secret + `"]`, "must be a JSON object"},
		{"no version", `{}`, "config_version: is missing"},
		{"another version", `{"config_version": "` + secret + `"}`, `config_version: must be "v1alpha1"`},
		{"an unknown key", with(`"notifer": {"credential": "ops"}`), `there is no key "notifer" here, only config_version, defaults, notifier, policy, webhooks`},
		{"an unknown key below", with(`"notifier": {"credental": "ops"}`),
			"notifier.credential: is missing\nnotifier: there is no key \"credental\" here, only credential, web_url"},
		{"a capability that does not exist", with(`"policy": {"require_approval": {"remote.exce": "always"}}`),
			`policy.require_approval: there is no key "remote.exce" here, only external.delete, external.read, external.write, fs.read, fs.write, message.send, net.outbound, process.exec, remote.exec, spend`},
		{"a rule that does not exist", with(`"policy": {"require_approval": {"remote.exec": "` + secret + `"}}`), `policy.require_approval.remote.exec: must be "always" or "agents"`},
		{"rules as a list", with(`"policy": {"require_approval": ["` + secret + `"]}`), `policy.require_approval: must be a JSON object`},
		{"no policy", with(`"policy": null`), `policy: must be a JSON object`},
		{"a bad duration", with(`"policy": {"approval_timeout": "` + secret + `"}`), "policy.approval_timeout: must be a duration, such as 30m, 24h or 3d"},
		{"an endless duration", with(`"policy": {"approval_timeout": "987654321987654321d"}`), "policy: approval_timeout is too long: the limit is about 292 years"},
		{"a webhook instead of its name", with(`"notifier": {"credential": "https://discord.example/api/webhooks/1/` + secret + `"}`),
			"notifier.credential: must be the name of a stored credential: lowercase letters, digits and underscores, a letter first, and at most 63 characters"},
		{"a password in the address", with(`"notifier": {"credential": "ops", "web_url": "https://ops:` + secret + `@example.com"}`),
			"notifier.web_url: must be an address that begins with http:// or https://, without a user, a password, a query or a fragment, and with at most 300 characters"},
		{"catch_up of 0", with(`"defaults": {"catch_up": 0}`), catchUp},
		{"catch_up as a word", with(`"defaults": {"catch_up": "` + secret + `"}`), catchUp},
		{"catch_up with a point", with(`"defaults": {"catch_up": 7654321.0}`), catchUp},
		{"catch_up that is too large", with(`"defaults": {"catch_up": 98765432109876543210}`), catchUp},
		{"restarts below 0", with(`"defaults": {"restarts": -7654321}`), restarts},
		{"restarts above 20", with(`"defaults": {"restarts": 7654321}`), restarts},
		{"restarts with a point", with(`"defaults": {"restarts": 3.0}`), restarts},
		{"no address", with(`"webhooks": {"listen": ""}`), "webhooks.listen: must be an address with a port, such as 127.0.0.1:8080"},
		{"an address that is a number", with(`"webhooks": {"listen": 7654321}`), "webhooks.listen: must be an address with a port, such as 127.0.0.1:8080"},
		{"several at once", with(`"webhooks": 7654321, "defaults": {"restarts": "` + secret + `"}`), restarts + "\nwebhooks: must be a JSON object"},
	} {
		c, err := read(t, tc.content)
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s: got %+v and\n%v\nwant\n%s", tc.name, c, err, tc.want)
		}
		if err != nil && (strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "7654321")) {
			t.Errorf("%s: the error quotes the value", tc.name)
		}
	}
	if _, err := Read(filepath.Join(t.TempDir(), "none.json")); err == nil || !strings.HasSuffix(err.Error(), "none.json: no such file or directory") {
		t.Errorf("no such file: %v", err)
	}
}

// Every value in the schema has its words in forms, so that a new key is not forgotten.
func TestFormsCoverTheSchema(t *testing.T) {
	doc := schemas.Config().Doc
	defs := doc["$defs"].(map[string]any)
	var found []string
	var walk func(at string, schema map[string]any)
	walk = func(at string, schema map[string]any) {
		if ref, ok := schema["$ref"].(string); ok {
			schema = defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		}
		properties, _ := schema["properties"].(map[string]any)
		if properties == nil {
			if strings.HasPrefix(at, "policy.require_approval.") {
				at = "policy.require_approval.*"
			}
			found = append(found, at)
		}
		for name, p := range properties {
			walk(strings.TrimPrefix(at+"."+name, "."), p.(map[string]any))
		}
	}
	walk("", doc)
	slices.Sort(found)
	var have []string
	for key := range forms {
		have = append(have, key)
	}
	slices.Sort(have)
	if found = slices.Compact(found); !slices.Equal(found, have) {
		t.Errorf("the schema has\n%v\nand forms has\n%v", found, have)
	}
}
