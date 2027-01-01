package worker

import (
	"context"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/spec"
)

// Number 22 of the test plan of docs/design/m6-approvals.patch: 002 is applied to a database with runs
// in it while workers go on. No step fails or runs twice. The workers are those of this build, and
// docs/status/m6-config.md has the same with the engine of M5.
func TestApprovalsMigrationWhileWorkersRun(t *testing.T) {
	t.Parallel()
	old := fstest.MapFS{}
	for _, name := range []string{"db/000_roles.sql", "db/001_init.sql"} {
		b, err := fs.ReadFile(spec.FS, name)
		if err != nil {
			t.Fatal(err)
		}
		old[name] = &fstest.MapFile{Data: b}
	}
	cfg := testdb.Name(t)
	if _, err := migrate.Run(t.Context(), cfg, old); err != nil {
		t.Fatal(err)
	}
	e := newEnvOn(t, cfg)
	const runs, each = 20, 20
	var list []string
	for i := range each {
		path := "s" + string(rune('a'+i))
		list = append(list, node(path, ""))
		e.does[path] = func(ctx context.Context, _ safeCall) (object, error) {
			time.Sleep(5 * time.Millisecond)
			return object{}, nil
		}
	}
	for range 2 {
		e.worker(4, nil)
	}
	for range runs {
		e.start(steps(list...))
	}
	e.until("true", `SELECT (count(*) > 20)::text FROM steps WHERE status = 'success'`)
	applied, err := migrate.Run(t.Context(), cfg, spec.FS)
	if err != nil || !slices.Equal(applied, []string{"002_approvals.sql"}) {
		t.Fatalf("applied %s, error %v", strings.Join(applied, ", "), err)
	}
	if left := e.one(`SELECT count(*)::text FROM steps WHERE status <> 'success'`); left == "0" {
		t.Error("everything was done before the migration, so this shows nothing")
	}
	e.until("20 success", `SELECT count(*) || ' ' || string_agg(DISTINCT status, ' ') FROM runs`)
	if got := e.one(`SELECT count(*) || ' ' || string_agg(DISTINCT status || ' ' || attempt, ', ') FROM steps`); got != "400 success 1" {
		t.Errorf("steps, with their status and attempts: %s, want 400 success 1", got)
	}
}
