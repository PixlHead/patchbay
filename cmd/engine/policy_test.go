package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
)

// Every old variable that is still set is named, with its new place, and never its value.
func TestServeRefusesTheOldVariables(t *testing.T) {
	line := func(name, key string) string {
		return name + " is not read any more. Write its value as " + key + " in the file that PATCHBAY_CONFIG_FILE names, and unset it"
	}
	catchUp := line("PATCHBAY_CATCH_UP", "defaults.catch_up")
	listen := line("PATCHBAY_LISTEN", "webhooks.listen")
	ping := line("PATCHBAY_PING_CREDENTIAL", "notifier.credential")
	file := writeFile(t, t.TempDir(), "config.json", []byte(`{"config_version": "v1alpha1"}`))
	for _, tc := range []struct {
		set  []string
		want string
	}{
		{[]string{"PATCHBAY_CATCH_UP"}, catchUp},
		{[]string{"PATCHBAY_LISTEN"}, listen},
		{[]string{"PATCHBAY_PING_CREDENTIAL"}, ping},
		{[]string{"PATCHBAY_PING_CREDENTIAL", "PATCHBAY_LISTEN", "PATCHBAY_CATCH_UP"}, catchUp + "\n" + listen + "\n" + ping},
	} {
		for _, config := range []string{"", file} { // also when there is a file
			env := map[string]string{"PATCHBAY_CONFIG_FILE": config}
			for _, name := range tc.set {
				env[name] = "made-up-value"
			}
			if err := run(t.Context(), nil, []string{"serve"}, func(name string) string { return env[name] }, nil, &strings.Builder{}, io.Discard); err == nil || err.Error() != tc.want {
				t.Errorf("%v: error %v, want %s", tc.set, err, tc.want)
			}
		}
	}
}

// A wrong file stops both commands that read it, before they need anything else.
func TestWrongConfigFile(t *testing.T) {
	file := writeFile(t, t.TempDir(), "config.json", []byte(`{"config_version": "v1alpha1", "polcy": {}, "defaults": {"restarts": -1}}`))
	env := map[string]string{"PATCHBAY_CONFIG_FILE": file}
	for _, args := range [][]string{{"serve"}, {"policy", "apply"}} {
		err := run(t.Context(), nil, args, func(name string) string { return env[name] }, nil, &strings.Builder{}, io.Discard)
		if want := "PATCHBAY_CONFIG_FILE: " + file + ": defaults.restarts: must be a plain whole number from 0 to 20\n" +
			file + `: there is no key "polcy" here, only config_version, defaults, notifier, policy, webhooks`; err == nil || err.Error() != want {
			t.Errorf("%v: error %v, want %s", args, err, want)
		}
	}
	env["PATCHBAY_CONFIG_FILE"] = file + "x"
	for _, args := range [][]string{{"serve"}, {"policy", "apply"}} {
		err := run(t.Context(), nil, args, func(name string) string { return env[name] }, nil, &strings.Builder{}, io.Discard)
		if want := "PATCHBAY_CONFIG_FILE: open " + file + "x: no such file or directory"; err == nil || err.Error() != want {
			t.Errorf("%v: error %v, want %s", args, err, want)
		}
	}
}

// The command signs in as wf_engine with that role's password and nothing else.
func TestPolicyCommand(t *testing.T) {
	cfg := testdb.New(t)
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	if err := os.WriteFile(keys, []byte(keyLine("k1")), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"PATCHBAY_DB_HOST":             cfg.Host,
		"PATCHBAY_DB_PORT":             strconv.Itoa(int(cfg.Port)),
		"PATCHBAY_DB_NAME":             cfg.Database,
		"PATCHBAY_DB_ENGINE_PASSWORD":  cfg.EnginePassword,
		"PATCHBAY_CREDENTIAL_KEY_FILE": keys,
	}
	var notes strings.Builder
	engine := func(args ...string) (string, error) {
		t.Helper()
		var out strings.Builder
		notes.Reset()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second) // a serve that is not refused goes on
		defer cancel()
		err := run(ctx, testnodes.Examples(), args, func(name string) string { return env[name] }, nil, &out, &notes)
		return out.String(), err
	}
	want := func(wantOut, wantNotes string, args ...string) {
		t.Helper()
		if out, err := engine(args...); err != nil || out != wantOut || notes.String() != wantNotes {
			t.Errorf("%v printed %q and %q, error %v, want %q and %q", args, out, &notes, err, wantOut, wantNotes)
		}
	}
	refused := func(want string, args ...string) {
		t.Helper()
		if _, err := engine(args...); err == nil || err.Error() != want {
			t.Errorf("%v: error %v, want %s", args, err, want)
		}
	}
	file := func(policy string) {
		t.Helper()
		env["PATCHBAY_CONFIG_FILE"] = writeFile(t, dir, "config.json", []byte(`{"config_version": "v1alpha1"`+policy+`}`))
	}
	other := func(inForce string) string {
		return `the config file has another policy than the database, where ` + inForce + ` is in force. "engine policy" shows that one, and "engine policy apply" puts the one of the file in force`
	}

	want("no policy is stored yet, so nothing needs approval\n", "", "policy")
	refused("PATCHBAY_CONFIG_FILE is not set: it names the file with the policy", "policy", "apply")
	file("")
	refused(`PATCHBAY_CONFIG_FILE: the file has no policy. One without rules is written as "policy": {}`, "policy", "apply")
	file(`, "policy": {"require_approval": {"spend": "always"}}`)
	refused(other("none"), "serve")
	want("policy: version 1 is in force\n", notYetAsked+"\n", "policy", "apply")
	want("policy: version 1 is unchanged\n", notYetAsked+"\n", "policy", "apply")
	want("version 1\n{\n  \"require_approval\": {\n    \"spend\": \"always\"\n  }\n}\n", "", "policy")
	file(`, "policy": {}`)
	refused(other("version 1"), "serve")
	want("policy: version 2 is in force (was version 1)\n", "", "policy", "apply")
	want("version 2\n{}\n", "", "policy")
	for _, args := range [][]string{{"policy", "show"}, {"policy", "apply", "x"}} {
		refused(usage, args...)
	}
}
