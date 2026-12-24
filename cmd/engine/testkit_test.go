//go:build testkit

package main

import (
	"strings"
	"testing"
)

func TestTestkitBuild(t *testing.T) {
	var out strings.Builder
	want := "testkit.crash  no capabilities\ntestkit.echo   no capabilities\ntestkit.fail   no capabilities\ntestkit.sleep  no capabilities\n"
	if err := run(t.Context(), modules(), []string{"nodes"}, noEnv, nil, &out); err != nil || out.String() != want {
		t.Errorf("printed %q, error %v", &out, err)
	}
}
