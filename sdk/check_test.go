package sdk_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/sdk/manifest"
)

const checked = `{
  "name": "exec",
  "params": {"type": "object", "properties": {"host": {"type": "string"}, "port": {"type": "integer"}}},
  "output": {"type": "object", "properties": {"code": {"type": "integer"}}},
  "credentials": {"key": "ssh_key"}
}`

const checkedTypes = `{"ssh_key": {"title": "Key", "schema": {"type": "object", "properties": {"private": {"type": "string"}, "phrase": {"type": "string"}}}}}`

type (
	goodParams struct {
		Host string `json:"host"`
		Port int    `json:"port,omitempty"`
	}
	goodKey struct {
		Private sdk.Secret `json:"private"`
		Phrase  sdk.Secret `json:"phrase"`
	}
	goodCredentials struct {
		Key goodKey `json:"key"`
	}
	goodOutput struct {
		Code     int `json:"code"`
		internal int
		Ignored  int `json:"-"`
	}
)

func node[P, C, O any]() sdk.Node {
	return sdk.New(func(context.Context, sdk.Call[P, C]) (o O, err error) { return o, nil })
}

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		node sdk.Node
		want []string
	}{
		{"all as it should be", node[goodParams, goodCredentials, goodOutput](), nil},
		{"maps take anything", node[map[string]any, goodCredentials, map[string]json.RawMessage](), nil},
		{"no function", sdk.Node{}, []string{"it has no function: make the node with sdk.New"}},
		{"a nil function", sdk.New[sdk.None, sdk.None, sdk.None](nil), []string{"it has no function: make the node with sdk.New"}},
		{"names on one side only", node[struct {
			Host string `json:"host"`
			Prot int    `json:"prot"`
		}, struct {
			Kye goodKey `json:"kye"`
		}, struct{ Code int }](), []string{
			`the manifest has the parameter "port", but the Go type does not`,
			`the Go type has the parameter "prot", but the manifest does not`,
			`the manifest has the credential slot "key", but the Go type does not`,
			`the Go type has the credential slot "kye", but the manifest does not`,
			`the manifest has the output field "code", but the Go type does not`,
			`the Go type has the output field "Code", but the manifest does not`,
		}},
		{"the fields of a credential", node[goodParams, struct {
			Key struct {
				Private string     `json:"private"`
				Other   sdk.Secret `json:"other"`
			} `json:"key"`
		}, goodOutput](), []string{
			`the manifest has the field "phrase" in the credential type "ssh_key", but the Go type does not`,
			`the Go type has the field "other" in the credential type "ssh_key", but the manifest does not`,
			`the field "private" of the credential slot "key" is a string in Go: it must be an sdk.Secret`,
		}},
		{"a secret for a whole slot", node[goodParams, struct {
			Key sdk.Secret `json:"key"`
		}, goodOutput](), []string{`the Go type of the credential slot "key" is sdk.Secret: it must be a struct with an sdk.Secret for each field`}},
		{"types that are no struct", node[string, map[string]sdk.Secret, []int](), []string{
			`the Go type of the parameters is string: it must be a struct or a map with string keys`,
			`the Go type of the credentials is map[string]sdk.Secret: it must be a struct with a field for each slot`,
			`the Go type of the output fields is []int: it must be a struct or a map with string keys`,
		}},
		{"an embedded struct", node[struct{ goodParams }, goodCredentials, goodOutput](), []string{
			`the Go type of the parameters: goodParams is embedded in struct { sdk_test.goodParams }: write its fields out, or give it a name`,
		}},
	} {
		var n manifest.Node
		var types map[string]manifest.CredentialType
		if err := json.Unmarshal([]byte(checked), &n); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(checkedTypes), &types); err != nil {
			t.Fatal(err)
		}
		var got []string
		if err := tc.node.Check(n, types); err != nil {
			got = strings.Split(err.Error(), "\n")
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n%s\nwant\n%s", tc.name, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
		}
	}
	// A node without parameters, credentials and output.
	if err := node[sdk.None, sdk.None, sdk.None]().Check(manifest.Node{Params: map[string]any{"type": "object"}}, nil); err != nil {
		t.Errorf("nothing at all: %v", err)
	}
}
