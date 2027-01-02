// Package policy reads the engine's policy, which says what needs a person's approval, and stores
// it in the database, as docs/design/engine-config.md describes. The policy in force is the newest
// one in the database.
package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/PixlHead/patchbay/core/internal/schemas"
	"github.com/PixlHead/patchbay/sdk/manifest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Rule says when a capability needs approval. A capability without a rule never does.
type Rule string

const (
	Always Rule = "always" // node steps and the tools of agents
	Agents Rule = "agents" // only the tools of agents
)

// DefaultTimeout is how long a request waits for an answer when the policy does not say so.
const DefaultTimeout = 24 * time.Hour

// Policy is one policy. The one with the document {} has no rule.
type Policy struct {
	Document        []byte // the JSON that it was read from
	RequireApproval map[manifest.Capability]Rule
	ApprovalTimeout time.Duration

	unknown bool // this build cannot read it
}

// Read reads a policy. Its errors do not quote a value.
func Read(document []byte) (*Policy, error) {
	var doc any
	if err := schemas.Decode(document, &doc); err != nil {
		return nil, errors.New("the policy is not valid JSON")
	}
	if schemas.Policy().Schema.Validate(doc) != nil {
		return nil, errors.New("the policy has a key or a value that this build of the engine does not know")
	}
	var p struct {
		RequireApproval map[manifest.Capability]Rule `json:"require_approval"`
		ApprovalTimeout manifest.Duration            `json:"approval_timeout"`
	}
	if err := schemas.Decode(document, &p); err != nil {
		// Everything else is a word from a list.
		return nil, errors.New("approval_timeout is too long: the limit is about 292 years")
	}
	if p.ApprovalTimeout == 0 {
		p.ApprovalTimeout = manifest.Duration(DefaultTimeout)
	}
	return &Policy{Document: document, RequireApproval: p.RequireApproval, ApprovalTimeout: time.Duration(p.ApprovalTimeout)}, nil
}

// FromStored reads the policy of a run. One that this build cannot read, maybe because a newer engine has
// stored it, needs approval for every capability.
func FromStored(document []byte) *Policy {
	p, err := Read(document)
	if err != nil {
		return &Policy{Document: document, ApprovalTimeout: DefaultTimeout, unknown: true}
	}
	return p
}

// ForStep returns those of a node's capabilities because of which a step with this node needs
// approval.
func (p *Policy) ForStep(able []manifest.Capability) []manifest.Capability {
	var found []manifest.Capability
	for _, c := range able {
		if p.unknown || p.RequireApproval[c] == Always {
			found = append(found, c)
		}
	}
	return found
}

// Same says whether two policies mean the same, however they are written.
func (p *Policy) Same(other *Policy) bool {
	return maps.Equal(p.RequireApproval, other.RequireApproval) && p.ApprovalTimeout == other.ApprovalTimeout
}

// Database is a connection or a pool, signed in as wf_engine.
type Database interface {
	db.DBTX
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// Stored is the policy in force. Version is 0 while the database has none. Then nothing has a rule,
// and the first run stores that as version 1.
type Stored struct {
	Version  int
	Document []byte
}

// Current returns the policy in force.
func Current(ctx context.Context, conn Database) (Stored, error) { return current(ctx, db.New(conn)) }

func current(ctx context.Context, q *db.Queries) (Stored, error) {
	row, err := q.CurrentPolicy(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return Stored{Document: []byte(`{}`)}, nil
	}
	return Stored{int(row.Version), row.Document}, err
}

// Name says which policy it is.
func (s Stored) Name() string {
	if s.Version == 0 {
		return "none"
	}
	return fmt.Sprintf("version %d", s.Version)
}

// Is says whether the policy in force means the same as this one. One that this build cannot read
// is another one.
func (s Stored) Is(p *Policy) bool {
	stored, err := Read(s.Document)
	return err == nil && stored.Same(p)
}

// errOvertaken is for a version that someone else has stored in the meantime.
var errOvertaken = errors.New("another policy was stored at the same moment")

// Apply puts a policy in force and returns its version, and the one before, which is 0 if there was
// none. If the policy in force is the same, nothing happens and both are its version. The event names
// operator, a database role, as the one who did it.
func Apply(ctx context.Context, conn Database, p *Policy, operator string) (version, previous int, err error) {
	for {
		err = pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			q := db.New(tx)
			before, err := current(ctx, q)
			if err != nil {
				return err
			}
			version, previous = before.Version, before.Version
			if before.Version > 0 && before.Is(p) {
				return nil
			}
			version++
			return insert(ctx, q, p, version, previous, operator)
		})
		if err == nil {
			return version, previous, nil
		}
		if !errors.Is(err, errOvertaken) {
			return 0, 0, err
		}
	}
}

func insert(ctx context.Context, q *db.Queries, p *Policy, version, previous int, operator string) error {
	_, err := q.InsertPolicyVersion(ctx, db.InsertPolicyVersionParams{Version: int32(version), Document: p.Document})
	if errors.Is(err, pgx.ErrNoRows) {
		return errOvertaken
	}
	if err != nil {
		return err
	}
	data := map[string]any{"version": version, "previous_version": nil}
	if previous > 0 {
		data["previous_version"] = previous
	}
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if err := q.AppendEvent(ctx, db.AppendEventParams{
		Type: "policy.changed", ActorType: "operator", ActorID: pgtype.Text{String: operator, Valid: true}, Data: b,
	}); err != nil {
		return fmt.Errorf("event policy.changed: %w", err)
	}
	return nil
}
