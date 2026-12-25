package credentials

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newKey makes the text of a key. No test has one written down.
func newKey() string {
	b := make([]byte, keySize)
	rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func keyFile(t testing.TB, mode os.FileMode, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil { // the umask does not apply here
		t.Fatal(err)
	}
	return path
}

func readKeys(t testing.TB, lines ...string) *Keys {
	t.Helper()
	k, err := ReadKeys(keyFile(t, 0o600, lines...))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKeyFile(t *testing.T) {
	a, b := newKey(), newKey()
	const noID = "the key id must have 1 to 63 letters, digits, dots, dashes and underscores, and start with a letter or digit"
	for _, tc := range []struct {
		name  string
		lines []string
		want  string // the end of the error; empty when the file is good
	}{
		{"one key", []string{"k1 " + a}, ""},
		{"two keys, tabs, blank lines and Windows line ends", []string{"", "2026-12.b\t" + b + "\r", "  ", " k1  " + a}, ""},
		{"empty", nil, ": there is no key in it"},
		{"a key without an id", []string{"k1 " + a, b}, ": line 2 must be a key id, a space and a key"},
		{"three words", []string{"k1 " + a + " " + b}, ": line 1 must be a key id, a space and a key"},
		{"the two swapped", []string{a + " k1"}, ": line 1: "},
		{"a malformed id", []string{"k/1 " + a}, ": line 1: " + noID},
		{"not base64", []string{"k1 " + a[:43] + "!"}, ": line 1: the key must be 32 bytes in base64"},
		{"too short", []string{"k1 " + base64.StdEncoding.EncodeToString(make([]byte, 16))}, ": line 1: the key must be 32 bytes in base64"},
		{"an id twice", []string{"k1 " + a, "", "k1 " + b}, ": line 3 has the same key id as a line above"},
		{"a key twice", []string{"k1 " + a, "k2 " + a}, ": line 2 has the same key as line 1"},
	} {
		k, err := ReadKeys(keyFile(t, 0o600, tc.lines...))
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			} else if first := strings.Fields(strings.Join(tc.lines, " "))[0]; k.first != first {
				t.Errorf("%s: %q encrypts, not %q", tc.name, k.first, first)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		for _, key := range []string{a, b, a[:43]} {
			if strings.Contains(err.Error(), key) {
				t.Errorf("%s: the error shows a key", tc.name)
			}
		}
	}
	if _, err := ReadKeys(filepath.Join(t.TempDir(), "none")); err == nil {
		t.Error("a file that does not exist was accepted")
	}
}

func TestKeyFileMode(t *testing.T) {
	for mode, ok := range map[os.FileMode]bool{
		0o600: true, 0o400: true,
		0o640: false, 0o604: false, 0o644: false, 0o620: false, 0o602: false, 0o610: false, 0o601: false,
	} {
		path := keyFile(t, mode, "k1 "+newKey())
		if _, err := ReadKeys(path); (err == nil) != ok {
			t.Errorf("mode %04o: %v", mode, err)
		}
		link := path + "-link"
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadKeys(link); (err == nil) != ok {
			t.Errorf("mode %04o behind a link: %v", mode, err)
		}
	}
}

func TestSealing(t *testing.T) {
	old := "k1 " + newKey()
	k := readKeys(t, old)
	value := []byte(rand.Text())
	one, id := k.seal("ops", "ssh.key", value)
	two, _ := k.seal("ops", "ssh.key", value)
	if id != "k1" || string(one) == string(two) {
		t.Error("the same value gives the same ciphertext twice")
	}
	if got, err := k.open("ops", "ssh.key", id, one); err != nil || string(got) != string(value) {
		t.Errorf("it does not come back: %v", err)
	}
	// A second line decrypts, and does not encrypt.
	k = readKeys(t, "k2 "+newKey(), old)
	if got, err := k.open("ops", "ssh.key", "k1", one); err != nil || string(got) != string(value) {
		t.Errorf("the old key no longer decrypts: %v", err)
	}
	if _, id := k.seal("ops", "ssh.key", value); id != "k2" {
		t.Errorf("%s encrypts, not the first key", id)
	}
	// Moving a byte from one field to the next must matter too.
	for _, row := range [][3]string{{"other", "ssh.key", "k1"}, {"ops", "ssh.keys", "k1"}, {"opss", "sh.key", "k1"}, {"ops", "ssh.key", "k2"}} {
		if _, err := k.open(row[0], row[1], row[2], one); err == nil {
			t.Errorf("it decrypts in the row %v", row)
		}
	}
	// The key id counts too, not only the key that it stands for.
	renamed := readKeys(t, strings.Replace(old, "k1", "k9", 1))
	if _, err := renamed.open("ops", "ssh.key", "k9", one); err == nil {
		t.Error("it decrypts under another key id")
	}
	for _, broken := range [][]byte{nil, one[:10], one[:len(one)-1], append([]byte{one[0] ^ 1}, one[1:]...)} {
		if _, err := k.open("ops", "ssh.key", "k1", broken); err == nil {
			t.Errorf("a broken ciphertext of %d bytes decrypts", len(broken))
		}
	}
}
