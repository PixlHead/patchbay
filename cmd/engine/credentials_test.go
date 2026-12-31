package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/core/testnodes"
)

func keyLine(id string) string {
	b := make([]byte, 32)
	rand.Read(b)
	return id + " " + base64.StdEncoding.EncodeToString(b) + "\n"
}

func sshKey(passphrase string) (value string, secrets []string) {
	secrets = []string{rand.Text(), rand.Text()}
	b, _ := json.Marshal(map[string]string{"private_key": secrets[0] + "\n" + secrets[1] + "\n", "known_hosts": rand.Text(), "passphrase": passphrase})
	return string(b), secrets
}

func TestCredentialsCommand(t *testing.T) {
	cfg := testdb.New(t)
	keys := filepath.Join(t.TempDir(), "keys")
	line1, line2 := keyLine("k1"), keyLine("k2")
	writeKeys := func(content string) {
		t.Helper()
		if err := os.WriteFile(keys, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{
		"PATCHBAY_DB_HOST":             cfg.Host,
		"PATCHBAY_DB_PORT":             strconv.Itoa(int(cfg.Port)),
		"PATCHBAY_DB_NAME":             cfg.Database,
		"PATCHBAY_DB_ENGINE_PASSWORD":  cfg.EnginePassword,
		"PATCHBAY_CREDENTIAL_KEY_FILE": keys,
	}
	first, secrets := sshKey("")
	second, more := sshKey("1234567")
	secrets = append(secrets, more...)
	short, _ := json.Marshal(map[string]string{"url": "1234567"})
	const warning = "warning: fewer than 8 characters in passphrase: the engine cannot remove such a value from outputs, errors and logs\n"

	for _, tc := range []struct{ name, keys, args, in, out, err string }{
		{"rotate --key, with none stored", line1, "rotate --key", "", "there are no credentials\n", ""},
		{"add", line1, "add ops_ssh --type ssh.key", first, "ops_ssh: added (type ssh.key, key k1)\n", ""},
		{"add, with the type first", line1, "add --type=discord.webhook alerts", string(short), "alerts: added (type discord.webhook, key k1)\n" + strings.Replace(warning, "passphrase", "url", 1), ""},
		{"add again", line1, "add ops_ssh --type ssh.key", second, "", `there is a credential "ops_ssh" already: rotate replaces its value`},
		{"an unlisted field", line1, "add other --type discord.webhook", first, "", "the value was not accepted: it has a field that the type discord.webhook does not list. The type has: url"},
		// The x is needed: a random text can start with a digit, which is the start of valid JSON.
		{"no JSON", line1, "add other --type ssh.key", "x" + secrets[0], "", "the value was not accepted: it is not valid JSON, or has a name twice, near byte 0"},
		{"too much", line1, "add other --type ssh.key", strings.Repeat(" ", longestValue+1), "", "the value has more than 1048576 bytes"},
		{"rotate", line1, "rotate ops_ssh", second, "ops_ssh: value replaced (type ssh.key, key k1)\n" + warning, ""},
		{"rotate --key, without the old key", line2, "rotate --key", "", "", "no credential was changed: " +
			`credential "alerts": it is encrypted with the key "k1", which is not in the key file` + "\n" +
			`credential "ops_ssh": it is encrypted with the key "k1", which is not in the key file`},
		{"rotate --key", line2 + line1, "rotate --key", "", "alerts: encrypted again with the key k2\nops_ssh: encrypted again with the key k2\n", ""},
		{"delete", "", "delete alerts", "", "alerts: deleted (type discord.webhook, key k2)\n", ""},
		{"delete again", "", "delete alerts", "", "", `there is no credential "alerts"`},
	} {
		writeKeys(tc.keys)
		var out strings.Builder
		err := run(t.Context(), testnodes.Examples(), append([]string{"credentials"}, strings.Fields(tc.args)...), func(k string) string { return env[k] }, strings.NewReader(tc.in), &out, io.Discard)
		message := ""
		if err != nil {
			message = err.Error()
		}
		if out.String() != tc.out || message != tc.err {
			t.Errorf("%s:\nprinted %q\nwant    %q\nerror %s\nwant  %s", tc.name, &out, tc.out, message, tc.err)
		}
		for _, s := range append(secrets, strings.Fields(line1)[1], strings.Fields(line2)[1]) {
			if strings.Contains(out.String()+message, s) {
				t.Errorf("%s: a secret was printed", tc.name)
			}
		}
	}
	var events string
	if err := testdb.Engine(t, cfg).QueryRow(t.Context(), `SELECT string_agg(concat_ws(' ', type, actor_id, data->>'name'), ', ' ORDER BY id) FROM events`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if want := "credential.added wf_engine ops_ssh, credential.added wf_engine alerts, credential.rotated wf_engine ops_ssh, " +
		"credential.reencrypted wf_engine alerts, credential.reencrypted wf_engine ops_ssh, credential.deleted wf_engine alerts"; events != want {
		t.Errorf("events\ngot  %s\nwant %s", events, want)
	}
}

// failingReader is a standard input that nobody may read.
type failingReader struct{ t *testing.T }

func (r failingReader) Read([]byte) (int, error) {
	r.t.Error("standard input was read")
	return 0, io.EOF
}

// A wrong command line gets the usage text and nothing from the command line itself,
// where someone may have put the secret.
func TestCredentialsUsage(t *testing.T) {
	secret := rand.Text()
	for _, args := range []string{
		"", "list", "add", "add x", "add x --type", "add --type ssh.key", "add x " + secret + " --type ssh.key", "add x --type ssh.key " + secret,
		"add x --type ssh.key --value " + secret, "add x --type ssh.key --value=" + secret, "add x --type ssh.key --key",
		"rotate", "rotate x " + secret, "rotate x --key", "rotate --key x", "rotate --key=" + secret, "rotate --key=false", "rotate x --type ssh.key",
		"delete", "delete x y", "delete --key", secret,
	} {
		err := run(t.Context(), testnodes.Examples(), append([]string{"credentials"}, strings.Fields(args)...), noEnv, failingReader{t}, io.Discard, io.Discard)
		if err == nil || err.Error() != usage {
			t.Errorf("%s: %v", strings.ReplaceAll(args, secret, "SECRET"), err)
		}
	}
}

// What is wrong with the settings is said before the value is read.
func TestCredentialsSettings(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(keys, []byte(keyLine("k1")), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	expect := func(want string) {
		t.Helper()
		for _, args := range [][]string{{"add", "x", "--type", "ssh.key"}, {"rotate", "x"}, {"rotate", "--key"}} {
			err := run(t.Context(), testnodes.Examples(), append([]string{"credentials"}, args...), func(k string) string { return env[k] }, failingReader{t}, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%v: %v", args, err)
			}
		}
	}
	expect("PATCHBAY_CREDENTIAL_KEY_FILE is not set")
	env["PATCHBAY_CREDENTIAL_KEY_FILE"] = keys
	expect("PATCHBAY_DB_ENGINE_PASSWORD is not set")
	if err := os.Chmod(keys, 0o644); err != nil {
		t.Fatal(err)
	}
	expect("is open to other users of this machine: its mode is 0644, and must be 0600 or stricter")
}
