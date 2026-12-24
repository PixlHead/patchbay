package credentials

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/sdk"
)

func TestFilterText(t *testing.T) {
	token := rand.Text()
	first, last := rand.Text(), rand.Text()
	pem := "-----BEGIN KEY-----\r\n  " + first + "\r\nAB==\r\n" + last + "\r\n"
	f := newFilter([]string{token, token + "-longer", pem, "1234567", "пароль-один", ""})
	for _, tc := range []struct{ name, in, want string }{
		{"nothing to hide", "exit code 0", "exit code 0"},
		{"empty", "", ""},
		{"alone", token, "[secret]"},
		{"inside, twice", "a" + token + "b" + token + "c", "a[secret]b[secret]c"},
		{"of two that begin alike, the longer", "x " + token + "-longer x", "x [secret] x"},
		{"a value of several lines, whole", "<" + pem + ">", "<[secret]>"},
		{"one line of it", "error near " + last + "!", "error near [secret]!"},
		{"its lines with other line ends", "-----BEGIN KEY-----\n" + first + "\nAB==\n", "[secret]\n[secret]\nAB==\n"},
		{"fewer than 8 characters", "1234567", "1234567"},
		{"letters of several bytes", "пароль-один.", "[secret]."},
		{"a part of a value", token[:len(token)-1], token[:len(token)-1]},
	} {
		if got := f.Text(tc.in); got != tc.want {
			t.Errorf("%s: got %q", tc.name, got)
		}
	}
	if none := newFilter(nil); none.Text("some text") != "some text" {
		t.Error("a filter without values changes the text")
	}
	// Whoever prints the filter by mistake must not print what it hides.
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if s := fmt.Sprintf(verb, *f) + fmt.Sprintf(verb, f); strings.Contains(s, token) {
			t.Errorf("%s of a filter shows a value", verb)
		}
	}
}

func TestFilterOutput(t *testing.T) {
	quoted := `C:\` + rand.Text() + `"<&` // JSON writes this in another way
	lines := rand.Text() + "\n" + rand.Text()
	f := newFilter([]string{quoted, lines, "8675309123"})
	js := func(s string) string {
		b := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
		return `"` + b + `"`
	}
	escaped := func(s string) string { // every character as \uXXXX
		var b strings.Builder
		for _, r := range s {
			fmt.Fprintf(&b, `\u%04x`, r)
		}
		return `"` + b.String() + `"`
	}
	for _, tc := range []struct{ name, in, want string }{
		{"nothing to hide", `{"a":[1,2.50,1e3,9007199254740993,true,null,{}],"b":"x<y"}`, `{"a":[1,2.50,1e3,9007199254740993,true,null,{}],"b":"x<y"}`},
		{"a text", `{"a":` + js(quoted) + `}`, `{"a":"[secret]"}`},
		{"written with escapes", `{"a":` + escaped(quoted) + `}`, `{"a":"[secret]"}`},
		{"deep down", `{"a":[{"b":` + js("x "+lines+" y") + `}]}`, `{"a":[{"b":"x [secret] y"}]}`},
		{"names, that then are the same", `{` + js(quoted) + `:1,` + js(lines) + `:2}`, `{"[secret]":1,"[secret]":2}`},
		{"a number", `{"a":8675309123,"b":[-8675309123.5]}`, `{"a":"[secret]","b":["-[secret].5"]}`},
	} {
		got, err := f.Output([]byte(tc.in))
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: got %s, %v", tc.name, got, err)
		}
	}
	if _, err := f.Output([]byte(`{"a": ` + quoted)); err == nil || err.Error() != "the output is not valid JSON" {
		t.Errorf("broken JSON: %v", err)
	}
}

func TestFilterError(t *testing.T) {
	secret := strings.ToLower(rand.Text()) // could pass for a code
	f := newFilter([]string{secret})
	cause := errors.New("dial " + secret)
	var in *sdk.Error
	errors.As(sdk.Retry("unreachable", "no luck: %w", cause), &in)
	got := f.Error(in)
	if got.Code != "unreachable" || got.Message != "no luck: dial [secret]" || !got.Retryable {
		t.Errorf("got %+v", got)
	}
	if errors.Unwrap(got) != nil {
		t.Error("the cause is still there, with the value in it")
	}
	if got := f.Error(&sdk.Error{Code: secret, Message: "m"}); got.Code != "node_error" || got.Retryable {
		t.Errorf("a value as the code: got %+v", got)
	}
}
