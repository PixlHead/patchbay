// Package save stores a workflow definition, as docs/design/m1-saving.md describes.
package save

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// Result says what a save did.
type Result struct {
	Workflow  string
	Version   int  // the version that is current now
	Previous  int  // the version that was current before; 0 when there was none
	Created   bool // Version is new
	Activated bool // Version was not current before
	Layout    bool // the layout was stored, and differs from the one before
}

// Database is a connection or a pool, signed in as wf_engine.
type Database interface {
	db.DBTX
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// mostRetries is how often a save that lost a race is run again.
const mostRetries = 3

// Prepare makes sure that the event log has a partition for this month and the next
// three. Without it every event is refused in a database that had no engine running for
// some months.
func Prepare(ctx context.Context, conn Database) error {
	_, err := db.New(conn).EnsureEventPartitions(ctx, 3)
	return err
}

// Definition checks a definition and stores it, all of it or nothing. A definition that
// is wrong, or that wants a webhook route another workflow has, gives an error of type
// definition.Problems. The events name operator, a database role, as the one who did it.
func Definition(ctx context.Context, conn Database, b []byte, nodes *catalog.Catalog, operator string) (Result, error) {
	w, err := definition.Load(b, nodes)
	if err != nil {
		return Result{}, err
	}
	stored, err := definition.Store(b)
	if err != nil {
		return Result{}, err
	}
	versions := map[string]string{}
	for _, module := range w.Modules() {
		versions[module] = nodes.Modules()[module]
	}
	nodeVersions, err := json.Marshal(versions)
	if err != nil {
		return Result{}, err
	}
	for retries := 0; ; retries++ {
		s := &saving{workflow: w, stored: stored, nodeVersions: nodeVersions}
		err := pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
			s.q = db.New(tx)
			if err := s.run(ctx); err != nil {
				return err
			}
			return s.writeEvents(ctx, operator)
		})
		if err == nil {
			return s.result, nil
		}
		if !lostRace(err) || retries == mostRetries {
			return Result{}, err
		}
	}
}

// errRouteFreed is for a webhook route that was taken when the save tried to insert it
// and free when it asked by whom.
var errRouteFreed = errors.New("a webhook route changed hands during the save")

// lostRace says whether running the whole transaction again may help. The clock locks a
// trigger row and then the workflow, and a save the other way around, so Postgres may
// have to stop one of them.
func lostRace(err error) bool {
	pg, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pg.Code == "40P01" || errors.Is(err, errRouteFreed)
}

// saving is one try at the transaction.
type saving struct {
	q            *db.Queries
	workflow     *definition.Workflow
	stored       definition.Stored
	nodeVersions []byte
	result       Result
	events       []event
}

type event struct {
	kind string
	data map[string]any
}

func (s *saving) note(kind string, data map[string]any) {
	data["workflow_id"] = s.workflow.ID
	s.events = append(s.events, event{kind, data})
}

func (s *saving) run(ctx context.Context) error {
	id := s.workflow.ID
	s.result.Workflow = id
	if err := s.q.LockWorkflow(ctx, id); err != nil {
		return err
	}
	current, err := s.q.GetWorkflow(ctx, id)
	isNew := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !isNew {
		return err
	}
	s.result.Previous = int(current.Version.Int32)
	version, err := s.q.FindVersion(ctx, db.FindVersionParams{WorkflowID: id, Sha256: s.stored.SHA256})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	s.result.Created = err != nil

	if isNew {
		if err := s.q.UpsertWorkflow(ctx, id); err != nil {
			return err
		}
		s.note("workflow.created", map[string]any{})
	}
	if s.result.Created {
		made, err := s.q.InsertWorkflowVersion(ctx, db.InsertWorkflowVersionParams{
			WorkflowID: id, Column2: s.stored.Definition, Sha256: s.stored.SHA256, Column4: s.nodeVersions,
		})
		if err != nil {
			return err
		}
		version.ID, version.Version = made.ID, made.Version
		s.note("workflow.version_created", map[string]any{"version": made.Version, "sha256": s.stored.SHA256})
	}
	s.result.Version = int(version.Version)
	if !current.CurrentVersionID.Valid || current.CurrentVersionID.Int64 != version.ID {
		s.result.Activated = true
		if err := s.q.SetCurrentVersion(ctx, db.SetCurrentVersionParams{
			ID: id, CurrentVersionID: pgtype.Int8{Int64: version.ID, Valid: true},
		}); err != nil {
			return err
		}
		data := map[string]any{"version": version.Version, "previous_version": nil}
		if current.Version.Valid {
			data["previous_version"] = current.Version.Int32
		}
		s.note("workflow.version_activated", data)
		if err := s.saveTriggers(ctx, current.Definition); err != nil {
			return err
		}
	}
	if s.stored.Layout != nil {
		_, err := s.q.SaveLayout(ctx, db.SaveLayoutParams{VersionID: version.ID, Column2: s.stored.Layout})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		s.result.Layout = err == nil
	}
	return nil
}

func (s *saving) writeEvents(ctx context.Context, operator string) error {
	for _, e := range s.events {
		data, err := json.Marshal(e.data)
		if err != nil {
			return err
		}
		if err := s.q.AppendEvent(ctx, db.AppendEventParams{
			Type: e.kind, ActorType: "operator", ActorID: pgtype.Text{String: operator, Valid: true}, Data: data,
		}); err != nil {
			return fmt.Errorf("event %s: %w", e.kind, err)
		}
	}
	return nil
}
