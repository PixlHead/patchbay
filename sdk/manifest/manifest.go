// Package manifest has the Go types for a node module's manifest, as described
// by spec/schema/node-manifest.schema.json.
package manifest

// Manifest describes one node module and the nodes it provides.
type Manifest struct {
	ManifestVersion string                    `json:"manifest_version"`
	Module          string                    `json:"module"`
	Version         string                    `json:"version"`
	Title           string                    `json:"title"`
	Description     string                    `json:"description"`
	CredentialTypes map[string]CredentialType `json:"credential_types"`
	Nodes           []Node                    `json:"nodes"`
}

// CredentialType is a kind of secret the module knows how to use.
type CredentialType struct {
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Schema      map[string]any `json:"schema"`
}

// Node describes one node.
type Node struct {
	Name           string            `json:"name"`
	Title          string            `json:"title"`
	Description    string            `json:"description"`
	Params         map[string]any    `json:"params"`      // a JSON Schema for the step's "with"
	Output         map[string]any    `json:"output"`      // a JSON Schema for the result; may be nil
	Credentials    map[string]string `json:"credentials"` // slot -> one of the module's credential types
	Capabilities   []Capability      `json:"capabilities"`
	Idempotency    Idempotency       `json:"idempotency"`
	DefaultTimeout Duration          `json:"default_timeout"` // 0 when not set
	AgentTool      bool              `json:"agent_tool"`
	Deprecated     bool              `json:"deprecated"`
}

// Capability is one of the ten labels that policy acts on (D6).
type Capability string

const (
	NetOutbound    Capability = "net.outbound"
	FSRead         Capability = "fs.read"
	FSWrite        Capability = "fs.write"
	ProcessExec    Capability = "process.exec"
	RemoteExec     Capability = "remote.exec"
	ExternalRead   Capability = "external.read"
	ExternalWrite  Capability = "external.write"
	ExternalDelete Capability = "external.delete"
	MessageSend    Capability = "message.send"
	Spend          Capability = "spend"
)

// Idempotency says what a second run of the same step does.
type Idempotency string

const (
	Safe   Idempotency = "safe"   // nothing harmful
	Keyed  Idempotency = "keyed"  // the outside system ignores a repeat with the same key
	Unsafe Idempotency = "unsafe" // the effect may happen twice, so the step runs once (D14)
)
