// Package definition reads workflow definitions and checks them in two stages:
// the JSON Schema first, then the rules a schema cannot express.
package definition

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"

	"github.com/PixlHead/patchbay/sdk/manifest"
)

// Duration is a length of time as definitions write it, such as "30s" or "3d".
type Duration = manifest.Duration

// The types below follow spec/schema/workflow.schema.json. A field that is left
// out of a definition has the schema's default after Load; a field with no default
// is zero. The ui blocks are not here, because the engine never reads them (D2).

// Workflow is a whole definition.
type Workflow struct {
	SchemaVersion string         `json:"schema_version"`
	ID            string         `json:"id"`
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	Input         map[string]any `json:"input"` // a JSON Schema; nil when not given
	Priority      *int           `json:"priority"`
	Concurrency   *Concurrency   `json:"concurrency"` // nil: no limit
	Defaults      Defaults       `json:"defaults"`
	Triggers      []Trigger      `json:"triggers"`
	Steps         []Step         `json:"steps"`
	OnFailure     []Step         `json:"on_failure"`
	Output        any            `json:"output"`
}

// Concurrency caps how many runs of a workflow are active at once.
type Concurrency struct {
	Limit   int    `json:"limit"`
	OnLimit string `json:"on_limit"` // queue, skip or fail
}

// Defaults apply to every node step that does not set its own value.
type Defaults struct {
	Timeout Duration `json:"timeout"`
	// Retry is not applied to a step whose node is unsafe (D14).
	Retry *Retry `json:"retry"`
}

// Retry says how often and how fast a failed step is tried again.
type Retry struct {
	MaxAttempts  int      `json:"max_attempts"`
	Backoff      string   `json:"backoff"` // constant or exponential
	InitialDelay Duration `json:"initial_delay"`
	MaxDelay     Duration `json:"max_delay"`
	Factor       float64  `json:"factor"`
	Jitter       *bool    `json:"jitter"`
}

// Trigger types.
const (
	Schedule = "schedule"
	Webhook  = "webhook"
)

// Trigger is an automatic way to start a run.
type Trigger struct {
	ID      string         `json:"id"`
	Type    string         `json:"type"`
	Enabled *bool          `json:"enabled"`
	Input   map[string]any `json:"input"`

	// Schedule
	Cron     string   `json:"cron"`
	Timezone string   `json:"timezone"`
	CatchUp  *CatchUp `json:"catch_up"` // nil: the engine's own setting

	// Webhook
	Path         string `json:"path"`
	Method       string `json:"method"`
	Auth         *Auth  `json:"auth"`
	Respond      string `json:"respond"` // ack or wait
	DedupeHeader string `json:"dedupe_header"`
}

// Auth says how a webhook proves who sent it.
type Auth struct {
	Type       string `json:"type"`
	Credential string `json:"credential"`
	Header     string `json:"header"`
}

// Types of Auth.
const (
	HMAC   = "hmac_sha256"
	Bearer = "bearer"
	NoAuth = "none"
)

// The headers that Auth reads when it names none.
const (
	signatureHeader = "X-Hub-Signature-256"
	BearerHeader    = "Authorization" // with the word Bearer before the token, however it is written here
)

// CatchUp says how many missed slots of a schedule are run (D16).
type CatchUp struct {
	Unlimited bool
	Max       int // the newest slots to run; 0 for "none"
}

// DefaultCatchUp is what the engine uses for a trigger without one, unless it is told otherwise.
var DefaultCatchUp = CatchUp{Max: 10}

// ParseCatchUp reads the engine's own setting: a number, none or unlimited.
func ParseCatchUp(s string) (CatchUp, error) {
	switch s {
	case "none":
		return CatchUp{}, nil
	case "unlimited":
		return CatchUp{Unlimited: true}, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return CatchUp{}, fmt.Errorf("%q must be a whole number above 0, none or unlimited", s)
	}
	return CatchUp{Max: n}, nil
}

// UnmarshalJSON reads a number, "none" or "unlimited".
func (c *CatchUp) UnmarshalJSON(b []byte) error {
	switch string(b) {
	case `"none"`:
		*c = CatchUp{}
	case `"unlimited"`:
		*c = CatchUp{Unlimited: true}
	default:
		*c = CatchUp{}
		if err := json.Unmarshal(b, &c.Max); err != nil {
			return errors.New("must be written as a plain whole number")
		}
	}
	return nil
}

// Step types.
const (
	NodeStep     = "node"
	SwitchStep   = "switch"
	ForeachStep  = "foreach"
	LoopStep     = "loop"
	AgentStep    = "agent"
	ApprovalStep = "approval"
	WaitStep     = "wait"
)

// Step is one step of any type. Fields that belong to another type are zero.
type Step struct {
	ID      string   `json:"id"`
	Type    string   `json:"type"`
	Name    string   `json:"name"`
	Needs   []string `json:"needs"` // nil: the step before it; empty: nothing
	If      string   `json:"if"`
	Timeout Duration `json:"timeout"`
	OnError string   `json:"on_error"` // fail or continue

	// Node. An agent's tools carry their own.
	Node            string            `json:"node"`
	With            map[string]any    `json:"with"`
	Credentials     map[string]string `json:"credentials"`
	Retry           *Retry            `json:"retry"`
	RequireApproval bool              `json:"require_approval"`

	// Switch
	Cases   []Case `json:"cases"`
	Default []Step `json:"default"`

	// Foreach and loop
	Steps []Step `json:"steps"`

	// Foreach
	Items       any    `json:"items"` // an expression, or a literal list
	As          string `json:"as"`
	Concurrency int    `json:"concurrency"`
	MaxItems    int    `json:"max_items"`
	OnItemError string `json:"on_item_error"` // fail or continue

	// Loop. Until also belongs to a wait step, as a timestamp.
	Until         string   `json:"until"`
	MaxIterations int      `json:"max_iterations"`
	Delay         Duration `json:"delay"`

	// Loop and agent
	OnExhausted string `json:"on_exhausted"` // fail or continue

	// Agent
	Model        *Model         `json:"model"`
	System       string         `json:"system"`
	Prompt       string         `json:"prompt"`
	Tools        []Tool         `json:"tools"`
	Budget       *Budget        `json:"budget"`
	OutputSchema map[string]any `json:"output_schema"`

	// Approval
	Message   string         `json:"message"`
	Details   map[string]any `json:"details"`
	Approvers []string       `json:"approvers"`

	// Wait
	For Duration `json:"for"`
}

// Case is one branch of a switch.
type Case struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	When  string `json:"when"`
	Steps []Step `json:"steps"`
}

// Model names the model an agent uses.
type Model struct {
	Provider        string   `json:"provider"`
	Name            string   `json:"name"`
	MaxOutputTokens int      `json:"max_output_tokens"`
	Temperature     *float64 `json:"temperature"`
}

// Budget holds an agent's hard limits. Nil means no limit of that kind.
type Budget struct {
	MaxTurns     int      `json:"max_turns"`
	MaxToolCalls *int     `json:"max_tool_calls"`
	MaxTokens    *int64   `json:"max_tokens"`
	MaxCostUSD   *float64 `json:"max_cost_usd"`
}

// Tool lets an agent call one node.
type Tool struct {
	Node            string            `json:"node"`
	Name            string            `json:"name"`
	Description     string            `json:"description"`
	With            map[string]any    `json:"with"`
	Credentials     map[string]string `json:"credentials"`
	RequireApproval bool              `json:"require_approval"`
}

// fromAgentKey marks a tool parameter that the model sets (D15).
const fromAgentKey = "$from_agent"

// FromAgent reports whether a tool parameter's value hands it to the model, and the
// guidance written for the model, if any.
func FromAgent(v any) (guidance string, ok bool) {
	m, _ := v.(map[string]any)
	marker, ok := m[fromAgentKey]
	guidance, _ = marker.(string)
	return guidance, ok
}
