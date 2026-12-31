package main

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/testnodes"
)

func TestParseWorker(t *testing.T) {
	for _, tc := range []struct {
		args  string
		lanes []string
		slots int
		err   string // the beginning
	}{
		{"--lanes default", []string{"default"}, 10, ""},
		{"--lanes default,timed,default --slots 3", []string{"default", "timed"}, 3, ""},
		{"--slots 1000 --lanes timed", []string{"timed"}, 1000, ""},
		{"", nil, 0, "usage: engine"},
		{"--slots 3", nil, 0, "usage: engine"},
		{"--lanes default more", nil, 0, "usage: engine"},
		{"--lanes default --what", nil, 0, "usage: engine"},
		{"--lanes defualt", nil, 0, `--lanes: there is no lane "defualt": the lanes are default and timed`},
		{"--lanes default,", nil, 0, `--lanes: there is no lane ""`},
		{"--lanes default --slots 0", nil, 0, "--slots must be from 1 to 1000"},
		{"--lanes default --slots 1001", nil, 0, "--slots must be from 1 to 1000"},
	} {
		lanes, slots, err := parseWorker(strings.Fields(tc.args), "")
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.err)) || !reflect.DeepEqual(lanes, tc.lanes) || slots != tc.slots {
			t.Errorf("%q: %v, %d, %v", tc.args, lanes, slots, err)
		}
	}
}

// "engine serve" takes every lane unless it is told which.
func TestParseServe(t *testing.T) {
	for args, want := range map[string][]string{"": {"default", "timed"}, "--slots 10": {"default", "timed"}, "--lanes timed": {"timed"}} {
		if got, slots, err := parseWorker(strings.Fields(args), "default,timed"); err != nil || slots != 10 || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, %d, %v", args, got, slots, err)
		}
	}
	if _, _, err := parseWorker([]string{"--lanes", ""}, "default,timed"); err == nil {
		t.Error("an empty list was accepted")
	}
}

// A worker without a key would fail every step that has a credential.
func TestWorkerNeedsItsSettings(t *testing.T) {
	for _, args := range [][]string{{"worker", "--lanes", "default"}, {"serve"}} {
		t.Run(args[0], func(t *testing.T) { testNeedsItsSettings(t, args) })
	}
}

func testNeedsItsSettings(t *testing.T, args []string) {
	keys := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(keys, []byte(keyLine("k1")), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, want := range []string{
		"PATCHBAY_CREDENTIAL_KEY_FILE is not set",
		"PATCHBAY_DB_HOST is not set\nPATCHBAY_DB_NAME is not set\nPATCHBAY_DB_ENGINE_PASSWORD is not set",
	} {
		err := run(t.Context(), testnodes.Examples(), args, func(k string) string { return env[k] }, nil, &strings.Builder{}, io.Discard)
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("error %v, want %s", err, want)
		}
		env["PATCHBAY_CREDENTIAL_KEY_FILE"] = keys
	}
}
