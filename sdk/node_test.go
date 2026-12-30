package sdk_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/sdk"
)

func run[P, C, O any](t *testing.T, f func(context.Context, sdk.Call[P, C]) (O, error), r sdk.Request) (string, *sdk.Error) {
	t.Helper()
	out, err := sdk.New(f).Run(t.Context(), r)
	if err == nil {
		return string(out), nil
	}
	e, ok := err.(*sdk.Error)
	if !ok {
		t.Fatalf("the error is a %T: %v", err, err)
	}
	if out != nil {
		t.Errorf("an output came with the error: %s", out)
	}
	return "", e
}

// fails runs a node that returns err, or panics when err is nil.
func fails(t *testing.T, err error, log *sdk.Log) *sdk.Error {
	t.Helper()
	_, e := run(t, func(context.Context, sdk.Call[sdk.None, sdk.None]) (sdk.None, error) {
		if err == nil {
			panic("oh no")
		}
		return sdk.None{}, err
	}, sdk.Request{Log: log})
	if e == nil {
		t.Fatal("no error")
	}
	return e
}

func TestRunPassesEverythingOn(t *testing.T) {
	type params struct {
		Host  string   `json:"host"`
		Port  int      `json:"port"`
		Count *int     `json:"count"`
		Tags  []string `json:"tags"`
	}
	type credentials struct {
		Login struct {
			User     sdk.Secret `json:"user"`
			Password sdk.Secret `json:"password"`
		} `json:"login"`
		Token struct {
			Value sdk.Secret `json:"value"`
		} `json:"token"`
	}
	type output struct {
		Host   string   `json:"host"`
		Text   string   `json:"text"`
		Tags   []string `json:"tags"`
		Zero   int      `json:"zero"`
		Hidden string   `json:"-"`
	}
	user, token := rand(), rand()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var stdout, stderr, notes bytes.Buffer
	node := sdk.New(func(got context.Context, call sdk.Call[params, credentials]) (output, error) {
		if got != ctx {
			t.Error("another context")
		}
		if call.Params.Host != "app-1" || call.Params.Port != 22 || call.Params.Count != nil || len(call.Params.Tags) != 1 {
			t.Errorf("params: %+v", call.Params)
		}
		c := call.Credentials
		if c.Login.User.Reveal() != user || c.Login.Password.Reveal() != "" || c.Token.Value.Reveal() != token {
			t.Error("the credentials are not the ones given")
		}
		if call.Key != "run/check_hosts[2]/df" {
			t.Errorf("key: %s", call.Key)
		}
		io.WriteString(call.Log.Stdout, "out")
		io.WriteString(call.Log.Stderr, "err")
		call.Log.Printf("%d lines", 3)
		call.Log.Printf("ends once\n")
		return output{Host: call.Params.Host, Text: "a<b \xff", Hidden: "x"}, nil
	})
	out, err := node.Run(ctx, sdk.Request{
		Params: []byte(`{"host": "app-1", "HOST": "another name", "port": 22, "tags": ["a"]}`),
		Credentials: map[string][]byte{
			"login": []byte(`{"user": "` + user + `"}`),
			"token": []byte(`{"value": "` + token + `"}`),
		},
		Key: "run/check_hosts[2]/df",
		Log: &sdk.Log{Stdout: &stdout, Stderr: &stderr, Notes: &notes},
	})
	// Bytes that are not UTF-8 must not lose the result of a command that has run.
	if want := `{"host":"app-1","text":"a<b ` + "\ufffd" + `","tags":[],"zero":0}`; err != nil || string(out) != want && string(out) != strings.Replace(want, "\ufffd", `\ufffd`, 1) {
		t.Errorf("output %s, error %v", out, err)
	}
	if stdout.String() != "out" || stderr.String() != "err" || notes.String() != "3 lines\nends once\n" {
		t.Errorf("log: %q, %q, %q", &stdout, &stderr, &notes)
	}
}

func TestRunWithMapsAndWithNothing(t *testing.T) {
	echo := func(_ context.Context, call sdk.Call[map[string]json.RawMessage, sdk.None]) (map[string]json.RawMessage, error) {
		return call.Params, nil
	}
	if out, err := run(t, echo, sdk.Request{Params: []byte(`{"n": 12345678901234567890.5}`)}); err != nil || out != `{"n":12345678901234567890.5}` {
		t.Errorf("a map: %s, %v", out, err)
	}
	if out, err := run(t, echo, sdk.Request{}); err != nil || out != `{}` {
		t.Errorf("an empty map: %s, %v", out, err)
	}
	// No log was given, and writing to it must still work.
	out, err := run(t, func(_ context.Context, call sdk.Call[sdk.None, sdk.None]) (sdk.None, error) {
		call.Log.Printf("hello")
		_, err := io.WriteString(call.Log.Stdout, "hello")
		return sdk.None{}, err
	}, sdk.Request{Params: []byte(`{}`)})
	if err != nil || out != `{}` {
		t.Errorf("nothing: %s, %v", out, err)
	}
}

func TestErrorsOfANode(t *testing.T) {
	cause := fs.ErrNotExist
	for _, tc := range []struct {
		name string
		err  error
		want sdk.Error
	}{
		{"Fail", sdk.Fail("no_file", "open %s: %w", "x", cause), sdk.Error{Code: "no_file", Message: "open x: file does not exist"}},
		{"Retry", sdk.Retry("busy", "try %d: %w", 2, cause), sdk.Error{Code: "busy", Message: "try 2: file does not exist", Retryable: true}},
		{"wrapped by the node", errors.Join(sdk.Retry("busy", "wait: %w", cause)), sdk.Error{Code: "busy", Message: "wait: file does not exist", Retryable: true}},
		{"without a code", cause, sdk.Error{Code: "node_error", Message: "file does not exist"}},
		{"a code of the engine", sdk.Retry("timeout", "slow: %w", cause),
			sdk.Error{Code: "node_error", Message: `slow: file does not exist (the node used the code "timeout", which is the engine's)`}},
		{"a malformed code", sdk.Retry("Not Found", "gone: %w", cause),
			sdk.Error{Code: "node_error", Message: `gone: file does not exist (the node used the code "Not Found", which is malformed)`}},
	} {
		got := fails(t, tc.err, nil)
		if got.Code != tc.want.Code || got.Message != tc.want.Message || got.Retryable != tc.want.Retryable {
			t.Errorf("%s: got %+v", tc.name, got)
		}
		if !errors.Is(got, cause) {
			t.Errorf("%s: the cause is lost", tc.name)
		}
	}
	// A common mistake: Go sees an error, because the nil has a type.
	if got := fails(t, (*sdk.Error)(nil), nil); got.Code != "node_error" || !strings.Contains(got.Message, "a nil *sdk.Error") {
		t.Errorf("a nil *sdk.Error: %+v", got)
	}
	// Every code of the design's tables belongs to the engine.
	for _, code := range []string{"timeout", "node_error", "panic", "bad_params", "bad_output", "bad_credential", "worker_lost", "denied", "timed_out", "bad_expression", "unknown_node", "too_many_items", "exhausted"} {
		if got := fails(t, sdk.Fail(code, "x"), nil); got.Code != "node_error" {
			t.Errorf("a node used the code %s", code)
		}
	}
	if b, err := json.Marshal(sdk.Retry("busy", "wait: %w", cause)); err != nil || string(b) != `{"code":"busy","message":"wait: file does not exist","retryable":true}` {
		t.Errorf("as JSON: %s, %v", b, err)
	}
}

func TestPanic(t *testing.T) {
	var notes bytes.Buffer
	got := fails(t, nil, &sdk.Log{Notes: &notes})
	if got.Code != "panic" || got.Message != "the node panicked: oh no" || got.Retryable {
		t.Errorf("got %+v", got)
	}
	if !strings.HasPrefix(notes.String(), "panic: oh no\n") || !strings.Contains(notes.String(), "node_test.go") {
		t.Errorf("the stack is not in the log: %s", &notes)
	}
}

func TestRequestsThatDoNotFit(t *testing.T) {
	type params struct {
		Port int `json:"port"`
	}
	type credentials struct {
		Key struct {
			Value sdk.Secret `json:"value"`
		} `json:"key"`
	}
	started := false
	node := func(context.Context, sdk.Call[params, credentials]) (sdk.None, error) {
		started = true
		return sdk.None{}, nil
	}
	secret := rand()
	key := map[string][]byte{"key": []byte(`{"value": "` + secret + `"}`)}
	for _, tc := range []struct {
		name, params string
		credentials  map[string][]byte
		code, want   string
	}{
		{"a parameter of another type", `{"port": "ssh"}`, key, "bad_params", "the parameters do not fit the node: "},
		{"no credential", `{}`, nil, "bad_credential", "the node takes 1 credentials and was given 0"},
		{"one for another slot", `{}`, map[string][]byte{"token": key["key"]}, "bad_credential", `there is no credential for the slot "key"`},
		{"a number for a secret", `{}`, map[string][]byte{"key": []byte(`{"value": 8675309123}`)}, "bad_credential", `the credential for the slot "key" does not fit the node`},
		{"broken JSON", `{}`, map[string][]byte{"key": []byte(secret)}, "bad_credential", `the credential for the slot "key" does not fit the node`},
	} {
		_, err := run(t, node, sdk.Request{Params: []byte(tc.params), Credentials: tc.credentials})
		if err == nil || err.Code != tc.code || !strings.HasPrefix(err.Message, tc.want) || err.Retryable {
			t.Errorf("%s: %+v", tc.name, err)
			continue
		}
		if tc.code == "bad_credential" && (err.Message != tc.want || errors.Unwrap(err) != nil) {
			t.Errorf("%s: the error may quote the credential: %+v", tc.name, err)
		}
	}
	if started {
		t.Error("the node was started")
	}
}

func TestOutputsThatDoNotFit(t *testing.T) {
	type text struct {
		Text string `json:"text"`
	}
	size := func(n int) (string, *sdk.Error) {
		return run(t, func(context.Context, sdk.Call[sdk.None, sdk.None]) (text, error) {
			return text{strings.Repeat("x", n-len(`{"text":""}`))}, nil
		}, sdk.Request{})
	}
	if out, err := size(4 << 20); err != nil || len(out) != 4<<20 {
		t.Errorf("4 MiB: %d bytes, %v", len(out), err)
	}
	if _, err := size(4<<20 + 1); err == nil || err.Code != "bad_output" || err.Message != "the output has 4194305 bytes, and the limit is 4194304" {
		t.Errorf("one byte more: %+v", err)
	}
	if _, err := run(t, func(context.Context, sdk.Call[sdk.None, sdk.None]) ([]int, error) { return nil, nil }, sdk.Request{}); err == nil || err.Code != "bad_output" {
		t.Errorf("a list: %+v", err)
	}
	if _, err := run(t, func(context.Context, sdk.Call[sdk.None, sdk.None]) (map[string]float64, error) {
		return map[string]float64{"n": math.NaN()}, nil
	}, sdk.Request{}); err == nil || err.Code != "bad_output" {
		t.Errorf("not a number: %+v", err)
	}
}
