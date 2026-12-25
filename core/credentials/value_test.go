package credentials

import (
	"crypto/rand"
	"fmt"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/testnodes"
	"github.com/PixlHead/patchbay/sdk"
)

// module makes a module with one node, "use", that takes one credential in the slot
// "key". schema is the schema of the credential type "key".
func module(name, schema string, use sdk.Node) sdk.Module {
	return sdk.Module{
		Manifest: fmt.Appendf(nil, `{
			"manifest_version": "v1alpha1", "module": %q, "version": "1.0.0", "title": "T",
			"credential_types": {"key": {"title": "K", "schema": %s}},
			"nodes": [{"name": "use", "title": "U", "description": "D", "params": {"type": "object"},
				"credentials": {"key": "key"}, "capabilities": [], "idempotency": "safe"}]}`, name, schema),
		Nodes: map[string]sdk.Node{"use": use},
	}
}

func credentialType(t testing.TB, c *catalog.Catalog, ref string) catalog.CredentialType {
	t.Helper()
	kind, ok := c.CredentialType(ref)
	if !ok {
		t.Fatalf("there is no type %s", ref)
	}
	return kind
}

func TestCheck(t *testing.T) {
	type loose struct {
		Key struct {
			User  sdk.Secret `json:"user"`
			Token sdk.Secret `json:"token"`
		} `json:"key"`
	}
	// This type does not forbid other fields, and has rules whose message quotes the value.
	open := `{"type": "object", "properties": {"user": {"type": "string", "enum": ["a", "b"]}, "token": {"type": "string", "pattern": "^T"}}}`
	nodes := testnodes.Catalog(t, module("open", open, testnodes.Idle[loose]()))
	secret := rand.Text()
	const unlisted = "it has a field that the type ssh.key does not list. The type has: known_hosts, passphrase, private_key"
	for _, tc := range []struct{ name, kind, value, want string }{
		{"every field", "ssh.key", `{"private_key": "S", "passphrase": "S", "known_hosts": "S"}`, ""},
		{"without the optional one", "ssh.key", `{"private_key": "S", "known_hosts": "S"}`, ""},
		{"an unlisted field", "ssh.key", `{"private_key": "S", "known_hosts": "S", "port": "S"}`, unlisted},
		{"the secret as a name", "ssh.key", `{"S": "x"}`, unlisted},
		{"another case", "ssh.key", `{"Private_Key": "S", "known_hosts": "S"}`, unlisted},
		{"an unlisted field that the schema allows", "open.key", `{"token": "TS", "extra": "S"}`, "it has a field that the type open.key does not list. The type has: token, user"},
		{"an unlisted number that the schema allows", "open.key", `{"extra": 12345678}`, "it has a field that the type open.key does not list. The type has: token, user"},
		{"a number", "ssh.key", `{"private_key": 8675309123, "known_hosts": "S"}`, `the field "private_key" is not a string`},
		{"null", "ssh.key", `{"private_key": "S", "passphrase": null, "known_hosts": "S"}`, `the field "passphrase" is not a string`},
		{"true", "open.key", `{"token": true}`, `the field "token" is not a string`},
		{"a list", "open.key", `{"token": ["S"]}`, `the field "token" is not a string`},
		{"an object", "open.key", `{"token": {"S": "S"}}`, `the field "token" is not a string`},
		{"fields missing", "ssh.key", `{"passphrase": "S"}`, `the field "known_hosts" is missing; the field "private_key" is missing`},
		{"too short", "ssh.key", `{"private_key": "S", "known_hosts": ""}`, `the field "known_hosts" breaks the rule "minLength" of the type ssh.key`},
		{"two rules", "open.key", `{"token": "S-not-T", "user": "S"}`, `the field "token" breaks the rule "pattern" of the type open.key; the field "user" breaks the rule "enum" of the type open.key`},
		{"a list at the top", "ssh.key", `["S"]`, "it is not a JSON object"},
		{"null at the top", "ssh.key", `null`, "it is not a JSON object"},
		{"a bare secret", "ssh.key", `S`, "it is not valid JSON, or has a name twice, near byte "},
		{"nothing", "ssh.key", ``, "it is not valid JSON, or has a name twice, near byte "},
		{"a name twice", "ssh.key", `{"private_key": "S", "private_key": "S"}`, "it is not valid JSON, or has a name twice, near byte "},
		{"more after it", "ssh.key", `{"private_key": "S", "known_hosts": "S"} "S"`, "it is not valid JSON, or has a name twice, near byte "},
	} {
		// The pattern of open.key wants a T first, so a lone S must not begin with one.
		value := strings.ReplaceAll(tc.value, "S", "x"+secret)
		fields, err := check(credentialType(t, nodes, tc.kind), []byte(value))
		if tc.want == "" {
			if err != nil || !strings.Contains(fields["private_key"], secret) || !strings.Contains(fields["known_hosts"], secret) {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted", tc.name)
			continue
		}
		got := err.Error()
		if strings.HasSuffix(tc.want, "near byte ") { // the number depends on the secret
			got = strings.TrimRight(got, "0123456789")
		}
		if got != tc.want {
			t.Errorf("%s:\ngot  %s\nwant %s", tc.name, got, tc.want)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "8675309123") {
			t.Errorf("%s: the error shows the value", tc.name)
		}
	}
}
