//go:build testkit

package main

import (
	"io"
	"strings"
	"testing"
)

func TestTestkitBuild(t *testing.T) {
	var out strings.Builder
	want := "discord.send_message  net.outbound, message.send\n" +
		"ssh.exec              net.outbound, remote.exec\n" +
		"testkit.crash         no capabilities\n" +
		"testkit.echo          no capabilities\n" +
		"testkit.fail          no capabilities\n" +
		"testkit.sleep         no capabilities\n"
	if err := run(t.Context(), modules(), []string{"nodes"}, noEnv, nil, &out, io.Discard); err != nil || out.String() != want {
		t.Errorf("printed %q, error %v", &out, err)
	}
}
