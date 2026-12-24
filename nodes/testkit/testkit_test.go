package testkit_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/nodes/testkit"
	"github.com/PixlHead/patchbay/sdk/sdktest"
)

func run(ctx context.Context, t *testing.T, node string, params any) sdktest.Result {
	t.Helper()
	return sdktest.Run(ctx, t, testkit.Module(), node, sdktest.Call{Params: params})
}

func TestEcho(t *testing.T) {
	r := run(t.Context(), t, "echo", map[string]any{"list": []any{1, "two", nil}, "n": uint64(1<<64 - 1)})
	if r.Err != nil || string(r.Output) != `{"list":[1,"two",null],"n":18446744073709551615}` {
		t.Errorf("%s, %v", r.Output, r.Err)
	}
	if r := run(t.Context(), t, "echo", nil); r.Err != nil || string(r.Output) != `{}` {
		t.Errorf("nothing: %s, %v", r.Output, r.Err)
	}
}

func TestFail(t *testing.T) {
	r := run(t.Context(), t, "fail", nil)
	if r.Err == nil || r.Err.Code != "failed" || r.Err.Message != "failed as asked" || r.Err.Retryable {
		t.Errorf("by default: %+v", r.Err)
	}
	r = run(t.Context(), t, "fail", map[string]any{"code": "busy", "message": "100% busy", "retryable": true})
	if r.Err == nil || r.Err.Code != "busy" || r.Err.Message != "100% busy" || !r.Err.Retryable {
		t.Errorf("as asked: %+v", r.Err)
	}
}

func TestSleep(t *testing.T) {
	start := time.Now()
	if r := run(t.Context(), t, "sleep", map[string]any{"for": "50ms"}); r.Err != nil || time.Since(start) < 50*time.Millisecond {
		t.Errorf("%v after %v", r.Err, time.Since(start))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	start = time.Now()
	r := run(ctx, t, "sleep", map[string]any{"for": "1h"})
	if r.Err == nil || !errors.Is(r.Err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("at its time limit: %v after %v", r.Err, time.Since(start))
	}
}

// Crash ends the process, so the test runs itself again and lets that copy crash.
func TestCrash(t *testing.T) {
	const child = "TESTKIT_CRASH"
	if os.Getenv(child) != "" {
		defer os.Exit(0) // must not run
		run(t.Context(), t, "crash", nil)
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrash$")
	cmd.Env = append(os.Environ(), child+"=1")
	out, err := cmd.CombinedOutput()
	if e, ok := errors.AsType[*exec.ExitError](err); !ok || e.ExitCode() != testkit.CrashCode {
		t.Errorf("the process ended with %v: %s", err, out)
	}
}
