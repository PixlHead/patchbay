package definition

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func hooked(more string) string {
	return flow(wait("a"), `"triggers": [{"id": "hook", "type": "webhook", "path": "/x", `+more+`}], `)
}

// A webhook that could never let anyone in, or anyone at all, is refused.
func TestWebhookOnSaving(t *testing.T) {
	const hmac, bearer = `"auth": {"type": "hmac_sha256", "credential": "c"`, `"auth": {"type": "bearer", "credential": "c"`
	header := func(name string) []string {
		return []string{`trigger hook: webhook: auth.header: "` + name + `" cannot be the name of a header`}
	}
	token := func(name string) []string {
		return []string{"trigger hook: webhook: dedupe_header: " + name + " holds the token, which would be stored as the delivery id"}
	}
	check(t, []wrong{
		{"a signature", hooked(hmac + `}`), nil},
		{"a signature of a PUT", hooked(`"method": "PUT", ` + hmac + `}`), nil},
		{"a signature of a GET", hooked(`"method": "GET", ` + hmac + `}`),
			[]string{"trigger hook: webhook: auth.type: hmac_sha256 cannot be used with GET: there is no body to sign, so anyone could change the query"}},
		{"the same, switched off", hooked(`"enabled": false, "method": "GET", ` + hmac + `}`),
			[]string{"trigger hook: webhook: auth.type: hmac_sha256 cannot be used with GET: there is no body to sign, so anyone could change the query"}},
		{"a token with a GET", hooked(`"method": "GET", ` + bearer + `}`), nil},
		{"no check with a GET", hooked(`"method": "GET", "auth": {"type": "none"}`), nil},
		{"a header of its own", hooked(bearer + `, "header": "X-Token_1"}, "dedupe_header": "X-Id"`), nil},
		{"a header with a space", hooked(hmac + `, "header": "X Token"}`), header("X Token")},
		{"a header with a colon", hooked(hmac + `, "header": "X-Token:"}`), header("X-Token:")},
		{"a delivery id with a space", hooked(hmac + `}, "dedupe_header": "X Id"`), []string{`trigger hook: webhook: dedupe_header: "X Id" cannot be the name of a header`}},
		{"the token as the delivery id", hooked(bearer + `, "header": "X-Token"}, "dedupe_header": "x-token"`), token("x-token")},
		{"the same in the usual header", hooked(bearer + `}, "dedupe_header": "authorization"`), token("authorization")},
		{"the signature as the delivery id", hooked(hmac + `}, "dedupe_header": "X-Hub-Signature-256"`), nil},
	})
}

func TestHeadersOfAuth(t *testing.T) {
	for auth, want := range map[string]string{
		`{"type": "hmac_sha256", "credential": "c"}`:                    "X-Hub-Signature-256",
		`{"type": "bearer", "credential": "c"}`:                         "Authorization",
		`{"type": "bearer", "credential": "c", "header": "X-Own"}`:      "X-Own",
		`{"type": "hmac_sha256", "credential": "c", "header": "X-Own"}`: "X-Own",
		`{"type": "none"}`: "",
	} {
		w, err := Load([]byte(hooked(`"auth": `+auth)), nodes(t))
		if err != nil {
			t.Fatal(err)
		}
		if got := w.Triggers[0].Auth.Header; got != want {
			t.Errorf("%s: %q, want %q", auth, got, want)
		}
	}
}

func problemsIn(err error) (list []string) {
	problems, _ := errors.AsType[Problems](err)
	for _, p := range problems {
		list = append(list, p.String())
	}
	return list
}

func TestWebhookInput(t *testing.T) {
	w := workflowWith(t, `{"type": "object", "required": ["host"], "properties": {"host": {"type": "string"}, "port": {"type": "integer", "default": 22}}}`)
	trigger := Trigger{Input: map[string]any{"port": 5, "by": "hook"}}
	for body, want := range map[string]string{
		`{"host": "a"}`: `{"by":"hook","host":"a","port":5}`,
		`{"host": "a", "port": 7, "by": "me", "x": 1}`: `{"by":"hook","host":"a","port":5,"x":1}`,
	} {
		if got, err := w.WebhookInput(trigger, []byte(body)); err != nil || string(got) != want {
			t.Errorf("%s: got %s, %v, want %s", body, got, err, want)
		}
	}
	if len(trigger.Input) != 2 {
		t.Errorf("the trigger has %v", trigger.Input)
	}
	for body, want := range map[string]string{
		``:                          "input: json: line 1: unexpected EOF",
		`[1]`:                       "input: schema: must be a JSON object",
		`{}`:                        `input: schema: "host" is missing`,
		`{"host": "a"} {}`:          "input: json: line 1: invalid character '{' after top-level value",
		`{"host": "a\u0000"}`:       "input: storable: host: contains \\u0000, which the database cannot store",
		`{"host": "a", "n": 1e999}`: "input: storable: n: 1e999 is too large: a number must fit in 64 bits",
	} {
		_, err := w.WebhookInput(trigger, []byte(body))
		if got := problemsIn(err); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: got %q, want %q", body, got, want)
		}
	}
}

func TestQueryInput(t *testing.T) {
	for query, want := range map[string]string{
		"":                         `{}`,
		"host=a&n=5&empty=&bare":   `{"bare":"","empty":"","host":"a","n":"5"}`,
		"a=x+y%26z&b%5B%5D=%C3%A9": `{"a":"x y\u0026z","b[]":"é"}`,
	} {
		if got, err := QueryInput(query); err != nil || string(got) != want {
			t.Errorf("%s: got %s, %v, want %s", query, got, err, want)
		}
	}
	for query, want := range map[string]string{
		"a=1&b=2&a=1": `input: schema: the query has "a" more than once`,
		"a=%ff":       `input: schema: the query has a text that is not UTF-8: "a"`,
		"%ff=a":       `input: schema: the query has a text that is not UTF-8: "\xff"`,
		"a=%zz":       `input: schema: the query cannot be read: `,
		"a=1;b=2":     `input: schema: the query cannot be read: `,
	} {
		_, err := QueryInput(query)
		if got := problemsIn(err); len(got) != 1 || !strings.HasPrefix(got[0], want) {
			t.Errorf("%s: got %q, want %q", query, got, want)
		}
	}
}
