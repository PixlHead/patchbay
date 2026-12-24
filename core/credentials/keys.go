package credentials

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// Keys are the encryption keys of the key file. The first one encrypts. The others only
// decrypt what was stored before the key was changed.
type Keys struct {
	first string
	byID  map[string]cipher.AEAD
}

const keySize = 32 // AES-256

// A key id is stored with each credential and written to the event log.
var keyIDForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)

// ReadKeys reads a key file. Each line is a key id, a space and a key: 32 random bytes in
// base64. It refuses a file that other users of the machine can open. Its errors name a
// line by its number only, because what is written there may be a key.
func ReadKeys(path string) (*Keys, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the key file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat() // of the file that is open, not of what the path names by now
	if err != nil {
		return nil, fmt.Errorf("the key file: %w", err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		return nil, fmt.Errorf("the key file %s is open to other users of this machine: its mode is %04o, and must be 0600 or stricter", path, mode)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("the key file: %w", err)
	}
	keys, err := parseKeys(string(b))
	if err != nil {
		return nil, fmt.Errorf("the key file %s: %w", path, err)
	}
	return keys, nil
}

func parseKeys(text string) (*Keys, error) {
	k := &Keys{byID: map[string]cipher.AEAD{}}
	lineOf := map[string]int{} // each key, so that no key is there twice
	number := 0
	for line := range strings.Lines(text) {
		number++
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		if len(words) != 2 {
			return nil, fmt.Errorf("line %d must be a key id, a space and a key", number)
		}
		id := words[0]
		if !keyIDForm.MatchString(id) {
			return nil, fmt.Errorf("line %d: the key id must have 1 to 63 letters, digits, dots, dashes and underscores, and start with a letter or digit", number)
		}
		key, err := base64.StdEncoding.DecodeString(words[1])
		if err != nil || len(key) != keySize {
			return nil, fmt.Errorf("line %d: the key must be %d bytes in base64", number, keySize)
		}
		if _, taken := k.byID[id]; taken {
			return nil, fmt.Errorf("line %d has the same key id as a line above", number)
		}
		if other := lineOf[string(key)]; other != 0 {
			return nil, fmt.Errorf("line %d has the same key as line %d", number, other)
		}
		lineOf[string(key)] = number
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", number, err)
		}
		if k.byID[id], err = cipher.NewGCMWithRandomNonce(block); err != nil {
			return nil, fmt.Errorf("line %d: %w", number, err)
		}
		if k.first == "" {
			k.first = id
		}
	}
	if k.first == "" {
		return nil, errors.New("there is no key in it")
	}
	return k, nil
}

// bound is what a ciphertext belongs to. Copied to another row, it does not decrypt.
// Postgres stores no NUL in a text, so two different rows never give the same bytes.
func bound(name, kind, keyID string) []byte {
	return []byte(name + "\x00" + kind + "\x00" + keyID)
}

// seal encrypts a value with the first key.
func (k *Keys) seal(name, kind string, value []byte) (ciphertext []byte, keyID string) {
	return k.byID[k.first].Seal(nil, nil, value, bound(name, kind, k.first)), k.first
}

func (k *Keys) open(name, kind, keyID string, ciphertext []byte) ([]byte, error) {
	key, ok := k.byID[keyID]
	if !ok {
		return nil, fmt.Errorf("it is encrypted with the key %q, which is not in the key file", keyID)
	}
	value, err := key.Open(nil, nil, ciphertext, bound(name, kind, keyID))
	if err != nil {
		return nil, fmt.Errorf("it cannot be decrypted: the stored row was changed, or the key %q is another one now", keyID)
	}
	return value, nil
}
