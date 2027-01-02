package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/credentials"
	runs "github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/testdb"
)

func TestPingText(t *testing.T) {
	for _, tc := range []struct {
		ping runs.Ping
		want string
	}{
		{runs.Ping{Kind: "run_failed", Workflow: "flow", Run: "1-2", Step: "a", Code: "busy", Message: "no\n@everyone **now**"},
			"**A run of `flow` failed**\nRun: `1-2`\nStep: `a`\nError: `busy`\n```\nno\n@everyone **now**\n```"},
		{runs.Ping{Kind: "run_failed", Workflow: "flow", Run: "1-2", Code: "bad_expression"}, // the output of the run
			"**A run of `flow` failed**\nRun: `1-2`\nError: `bad_expression`"},
		{runs.Ping{Kind: "worker_lost", Workflow: "flow", Run: "1-2", Step: "a", Attempt: 2, Requeued: true, Code: "worker_lost", Message: "gone"},
			"**A step of `flow` lost its worker** and is in the queue again\nRun: `1-2`\nStep: `a`, attempt 2\nError: `worker_lost`\n```\ngone\n```"},
		{runs.Ping{Kind: "worker_lost", Workflow: "flow", Run: "1-2", Step: "a", Attempt: 1, Code: "worker_lost", Message: "a ``` b"},
			"**A step of `flow` lost its worker** and has failed\nRun: `1-2`\nStep: `a`, attempt 1\nError: `worker_lost`\n```\na ''' b\n```"},
		{runs.Ping{Kind: "approval_requested", Workflow: "flow", Run: "1-2", Step: "a", Approval: "3-4", Until: time.Date(2027, 1, 2, 15, 3, 59, 0, time.FixedZone("somewhere", 3600))},
			"**`flow` needs your approval**\nRun: `1-2`\nStep: `a`\nUntil: 2027-01-02 14:03 UTC\n`engine approvals show 3-4`"},
	} {
		if got := pingText(tc.ping); got != tc.want {
			t.Errorf("got\n%s\nwant\n%s", got, tc.want)
		}
	}
	// Discord refuses more than 2,000 characters.
	long := strings.Repeat("x", 5000)
	got := pingText(runs.Ping{Kind: "run_failed", Workflow: long[:63], Run: long[:36], Step: long[:76], Code: long, Message: long[:300]})
	if n := len([]rune(got)); n > 2000 {
		t.Errorf("%d characters", n)
	}
}

func TestListenOn(t *testing.T) {
	if l, err := listenOn(t.Context(), ""); err != nil || l != nil {
		t.Errorf("without an address: %v, %v", l, err)
	}
	l, err := listenOn(t.Context(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// A wrong address, or one that is taken, stops the engine before it does anything. The error does
	// not quote it.
	for address, want := range map[string]string{
		"8080":              "missing port in address",
		l.Addr().String():   "bind: address already in use",
		"127.0.0.1:nowhere": "unknown port",
		"127.0.0.1:70000":   "invalid port",
	} {
		file := writeFile(t, t.TempDir(), "config.json", []byte(`{"config_version": "v1alpha1", "webhooks": {"listen": "`+address+`"}}`))
		env := map[string]string{"PATCHBAY_CONFIG_FILE": file}
		err := run(t.Context(), nil, []string{"serve"}, func(name string) string { return env[name] }, nil, &strings.Builder{}, io.Discard)
		if want = "webhooks.listen in the config file: cannot listen there: " + want; err == nil || err.Error() != want {
			t.Errorf("%s: error %v, want %s", address, err, want)
		}
	}
}

// The credential is read again each time. What is wrong with it is said, and never its value.
func TestPingSender(t *testing.T) {
	cfg := testdb.New(t)
	nodes, err := loadNodes(modules())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(file, []byte(keyLine("k1")), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := credentials.ReadKeys(file)
	if err != nil {
		t.Fatal(err)
	}
	store := &credentials.Store{Conn: testdb.Engine(t, cfg), Nodes: nodes, Keys: keys, Operator: "tester"}
	sender := pingSender(store, nodes, "ops")
	wantError := func(want string) {
		t.Helper()
		if _, err := sender(t.Context()); err == nil || err.Error() != want {
			t.Errorf("error %v, want %s", err, want)
		}
	}
	wantError(`notifier.credential in the config file: the credential "ops" for the slot "webhook": it does not exist`)
	add := func(kind, value string) {
		t.Helper()
		_, _ = store.Delete(t.Context(), "ops")
		if _, err := store.Add(t.Context(), "ops", kind, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	add("ssh.key", `{"private_key": "made-up", "known_hosts": "made-up"}`)
	wantError(`notifier.credential in the config file: the credential "ops" for the slot "webhook": it has the type ssh.key, and the slot takes discord.webhook`)

	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/made-up-3" { // it answers with the webhook's URL as its status
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(conn, "HTTP/1.1 503 http://%s/made-up-3\r\nContent-Length: 0\r\n\r\n", r.Host)
			conn.Close()
			return
		}
		got = append(got, r.URL.Path)
		w.Write([]byte(`{"id": "1"}`))
	}))
	send := func() error {
		t.Helper()
		send, err := sender(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		return send(ctx, runs.Ping{Kind: "run_failed", Workflow: "flow", Run: "1-2", Code: "busy"})
	}
	for _, token := range []string{"/made-up-1", "/made-up-2"} {
		add("discord.webhook", `{"url": "`+server.URL+token+`"}`)
		if err := send(); err != nil {
			t.Error(err)
		}
	}
	if strings.Join(got, " ") != "/made-up-1 /made-up-2" {
		t.Errorf("the server got %v", got)
	}
	add("discord.webhook", `{"url": "`+server.URL+`/made-up-3"}`)
	if err := send(); err == nil || err.Error() != "Discord answered 503 [secret]" {
		t.Errorf("error %v", err)
	}
	server.Close()
	if err := send(); err == nil || !strings.HasPrefix(err.Error(), "could not reach Discord: ") || strings.Contains(err.Error(), "made-up") {
		t.Errorf("error %v", err)
	}
}
