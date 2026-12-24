package sdktest

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/sdk"
)

// recorder stands in for the test of a node author, so that these tests can see it fail.
type recorder struct {
	testing.TB
	failures []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
}

func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	runtime.Goexit()
}

func (r *recorder) Fatal(args ...any) { r.Fatalf("%s", fmt.Sprint(args...)) }

// try runs the node in a test of its own and returns how that test failed.
func try(ctx context.Context, t *testing.T, m sdk.Module, call Call) (result Result, failures []string) {
	t.Helper()
	r := &recorder{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		result = Run(ctx, r, m, "x", call)
	}()
	<-done
	return result, r.failures
}

const testManifest = `{
  "manifest_version": "v1alpha1", "module": "test", "version": "0.1.0", "title": "Test",
  "credential_types": {"login": {"title": "Login", "schema": {"type": "object", "properties": {"password": {"type": "string"}, "hint": {"type": "string"}}}}},
  "nodes": [{
    "name": "x", "title": "X", "description": "X.", "capabilities": [], "idempotency": "safe", "default_timeout": "1h",
    "params": {"type": "object", "required": ["host"], "additionalProperties": false, "properties": {
      "host": {"type": "string"}, "port": {"type": "integer", "default": 22}}},
    "output": {"type": "object", "properties": {"text": {"type": "string"}}},
    "credentials": {"login": "login"}
  }]
}`

type (
	params struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	}
	credentials struct {
		Login struct {
			Password sdk.Secret `json:"password"`
			Hint     sdk.Secret `json:"hint"`
		} `json:"login"`
	}
	output struct {
		Text string `json:"text"`
	}
	call = sdk.Call[params, credentials]
)

func module(f func(context.Context, call) (output, error)) sdk.Module {
	return sdk.Module{Manifest: []byte(testManifest), Nodes: map[string]sdk.Node{"x": sdk.New(f)}}
}

func with(password string) Call {
	return Call{Params: map[string]any{"host": "app-1"}, Credentials: map[string]map[string]string{"login": {"password": password}}}
}

func TestResult(t *testing.T) {
	good := with(rand.Text())
	r := Run(t.Context(), t, module(func(ctx context.Context, c call) (output, error) {
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left > time.Hour || left < 59*time.Minute {
			t.Errorf("the time limit is not that of the manifest: %v", left)
		}
		io.WriteString(c.Log.Stdout, "out")
		io.WriteString(c.Log.Stderr, "err")
		c.Log.Printf("note")
		return output{fmt.Sprintf("%s:%d %s", c.Params.Host, c.Params.Port, c.Key)}, nil
	}), "x", good)
	if string(r.Output) != `{"text":"app-1:22 test-run/step"}` || r.Err != nil || r.Stdout != "out" || r.Stderr != "err" || r.Notes != "note\n" {
		t.Errorf("got %+v", r)
	}

	good.Key = "run/a"
	good.Params = params{"app-2", 2222}
	r = Run(t.Context(), t, module(func(_ context.Context, c call) (output, error) {
		return output{}, sdk.Retry("busy", "%s %d %s", c.Params.Host, c.Params.Port, c.Key)
	}), "x", good)
	if r.Output != nil || r.Err == nil || r.Err.Code != "busy" || r.Err.Message != "app-2 2222 run/a" || !r.Err.Retryable {
		t.Errorf("got %+v", r)
	}
}

func TestLeaksAreFound(t *testing.T) {
	password := rand.Text() + "\n" + rand.Text() + "\n"
	line := strings.Split(password, "\n")[1]
	for _, tc := range []struct {
		name string
		f    func(context.Context, call) (output, error)
		want []string
	}{
		{"kept", func(_ context.Context, c call) (output, error) {
			c.Log.Printf("%v", c.Credentials)
			return output{c.Credentials.Login.Password.String()}, nil
		}, nil},
		{"output", func(_ context.Context, c call) (output, error) {
			return output{"it is " + c.Credentials.Login.Password.Reveal()}, nil
		}, []string{"x: login.password is in the output", "x: a line of login.password is in the output", "x: a line of login.password is in the output"}},
		{"error", func(_ context.Context, c call) (output, error) {
			return output{}, sdk.Fail("bad", "wrong: %s", line)
		}, []string{"x: a line of login.password is in the error"}},
		{"log", func(_ context.Context, c call) (output, error) {
			io.WriteString(c.Log.Stdout, line[:5])
			io.WriteString(c.Log.Stdout, line[5:])
			io.WriteString(c.Log.Stderr, line)
			c.Log.Printf("%s", line)
			return output{}, nil
		}, []string{"x: a line of login.password is in the stdout", "x: a line of login.password is in the stderr", "x: a line of login.password is in the notes"}},
		{"panic", func(_ context.Context, c call) (output, error) { panic(line) },
			[]string{"x: a line of login.password is in the notes", "x: a line of login.password is in the error"}},
	} {
		_, got := try(t.Context(), t, module(tc.f), with(password))
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: the test failed with %q", tc.name, got)
		}
	}
}

func TestCancelledContext(t *testing.T) {
	grace = 50 * time.Millisecond
	t.Cleanup(func() { grace = 10 * time.Second })
	release := make(chan struct{})
	defer close(release)
	for _, tc := range []struct {
		name string
		f    func(context.Context, context.CancelFunc) error
		want []string
	}{
		{"returns", func(ctx context.Context, cancel context.CancelFunc) error { cancel(); <-ctx.Done(); return ctx.Err() }, nil},
		{"ignores it", func(_ context.Context, cancel context.CancelFunc) error { cancel(); <-release; return nil },
			[]string{"x is still running 50ms after its context ended"}},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r, got := try(ctx, t, module(func(ctx context.Context, c call) (output, error) { return output{}, tc.f(ctx, cancel) }), with(rand.Text()))
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: the test failed with %q", tc.name, got)
		}
		if tc.want == nil && (r.Err == nil || r.Err.Message != "context canceled") {
			t.Errorf("%s: %+v", tc.name, r)
		}
	}
}

func TestMistakesInACall(t *testing.T) {
	m := module(func(context.Context, call) (output, error) { return output{}, nil })
	good := with(rand.Text())
	for want, change := range map[string]func(*sdk.Module, *Call){
		`x needs the parameter "host"`:                              func(_ *sdk.Module, c *Call) { c.Params = nil },
		`x has no parameter "hots"`:                                 func(_ *sdk.Module, c *Call) { c.Params = map[string]any{"host": "a", "hots": "a"} },
		"the parameters are not a JSON object":                      func(_ *sdk.Module, c *Call) { c.Params = 7 },
		"the test value of login.password is too short to look for": func(_ *sdk.Module, c *Call) { c.Credentials = with("x").Credentials },
		"x does not agree with its manifest:\nit has no function":   func(m *sdk.Module, _ *Call) { m.Nodes = map[string]sdk.Node{"x": {}} },
		`there is no node "x"`:                                      func(m *sdk.Module, _ *Call) { m.Nodes = nil },
		"the manifest: ":                                            func(m *sdk.Module, _ *Call) { m.Manifest = nil },
	} {
		m, c := m, good
		change(&m, &c)
		if _, got := try(t.Context(), t, m, c); len(got) != 1 || !strings.HasPrefix(got[0], want) {
			t.Errorf("want %q, the test failed with %q", want, got)
		}
	}
}
