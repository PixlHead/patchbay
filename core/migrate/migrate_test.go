package migrate_test

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/testdb"
	"github.com/PixlHead/patchbay/spec"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// These tests need the development Postgres: make db-up.

const (
	rolesName = "000_roles.sql"
	initName  = "001_init.sql"
	asksName  = "002_approvals.sql"
)

func query[T any](t *testing.T, conn *pgx.Conn, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := conn.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func exec(t *testing.T, conn *pgx.Conn, sql string) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func sqlState(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code
	}
	return ""
}

// specPlus is the real spec with more numbered files. They begin at 003.
func specPlus(t *testing.T, more map[string]string) fstest.MapFS {
	t.Helper()
	out := fstest.MapFS{}
	for _, name := range []string{rolesName, initName, asksName} {
		b, err := fs.ReadFile(spec.FS, "db/"+name)
		if err != nil {
			t.Fatal(err)
		}
		out["db/"+name] = &fstest.MapFile{Data: b}
	}
	for name, sql := range more {
		out["db/"+name] = &fstest.MapFile{Data: []byte(sql)}
	}
	return out
}

func adminConn(t *testing.T, cfg migrate.Config) *pgx.Conn {
	t.Helper()
	cfg.Database = "postgres"
	return testdb.Connect(t, cfg, cfg.AdminUser, cfg.AdminPassword)
}

func TestRunAppliesEachFileOnce(t *testing.T) {
	t.Parallel()
	cfg := testdb.Name(t)
	applied, err := migrate.Run(t.Context(), cfg, spec.FS)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{rolesName, initName, asksName}; !slices.Equal(applied, want) {
		t.Errorf("first run applied %v, want %v", applied, want)
	}
	again, err := migrate.Run(t.Context(), cfg, spec.FS)
	if err != nil || len(again) != 0 {
		t.Errorf("second run applied %v, error %v", again, err)
	}

	owner := testdb.Owner(t, cfg)
	names := query[[]string](t, owner, `SELECT array_agg(name ORDER BY name) FROM schema_migrations`)
	if want := []string{rolesName, initName, asksName}; !slices.Equal(names, want) {
		t.Errorf("recorded %v, want %v", names, want)
	}
	if n := query[int](t, owner, `SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tableowner <> 'wf_owner'`); n != 0 {
		t.Errorf("%d tables do not belong to wf_owner", n)
	}
	if v := query[int](t, owner, `SELECT current_setting('server_version_num')::int / 10000`); v != 16 {
		t.Errorf("the server is Postgres %d, want 16", v)
	}
}

func TestEngineRoleIsNotTheOwner(t *testing.T) {
	t.Parallel()
	cfg := testdb.New(t)
	engine := testdb.Engine(t, cfg)
	if query[bool](t, engine, `SELECT rolsuper OR rolcreaterole OR rolcreatedb OR pg_has_role('wf_engine', 'wf_owner', 'MEMBER')
		FROM pg_roles WHERE rolname = 'wf_engine'`) {
		t.Error("wf_engine has more rights than 000_roles.sql gives it")
	}
	exec(t, engine, `INSERT INTO events (type, actor_type) VALUES ('test.event', 'engine')`)
	for _, sql := range []string{
		`UPDATE events SET type = 'x'`,
		`SELECT * FROM schema_migrations`,
		`DELETE FROM schema_migrations`,
		`CREATE TABLE sneaky (x int)`,
	} {
		if _, err := engine.Exec(t.Context(), sql); sqlState(err) != "42501" {
			t.Errorf("%s: got %v, want insufficient_privilege", sql, err)
		}
	}
}

func TestFailedMigrationLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	cfg := testdb.Name(t)
	for name, sql := range map[string]string{
		"fails half way":              "BEGIN;\nCREATE TABLE half (x int);\nSELECT 1/0;\nCOMMIT;\n",
		"is not one transaction":      "BEGIN;\nCREATE TABLE half (x int);\n",
		"rolls back and says nothing": "CREATE TABLE half (x int); ROLLBACK;",
	} {
		_, err := migrate.Run(t.Context(), cfg, specPlus(t, map[string]string{"003_half.sql": sql}))
		if err == nil || !strings.Contains(err.Error(), "003_half.sql") {
			t.Errorf("%s: error %v, want one that names the file", name, err)
		}
	}
	owner := testdb.Owner(t, cfg)
	if !query[bool](t, owner, `SELECT to_regclass('half') IS NULL AND to_regclass('events') IS NOT NULL`) {
		t.Error("want 001 applied and nothing left of 003")
	}

	fixed := specPlus(t, map[string]string{"003_half.sql": "BEGIN;\nCREATE TABLE half (x int);\nCOMMIT;\n"})
	applied, err := migrate.Run(t.Context(), cfg, fixed)
	if err != nil || !slices.Equal(applied, []string{"003_half.sql"}) {
		t.Errorf("after the fix: applied %v, error %v", applied, err)
	}
	if o := query[string](t, owner, `SELECT tableowner FROM pg_tables WHERE tablename = 'half'`); o != "wf_owner" {
		t.Errorf("the new table belongs to %s", o)
	}
}

func TestChangedFileIsRefused(t *testing.T) {
	t.Parallel()
	cfg := testdb.New(t)
	changed := specPlus(t, nil)
	changed["db/"+initName].Data = append(changed["db/"+initName].Data, "-- edited\n"...)
	if _, err := migrate.Run(t.Context(), cfg, changed); err == nil || !strings.Contains(err.Error(), "has changed") {
		t.Errorf("error %v, want a refusal", err)
	}
}

func TestConcurrentRunsTakeTurns(t *testing.T) {
	t.Parallel()
	cfg := testdb.Name(t)
	var mu sync.Mutex
	var all []string
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			applied, err := migrate.Run(t.Context(), cfg, spec.FS)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			defer mu.Unlock()
			all = append(all, applied...)
		})
	}
	wg.Wait()
	slices.Sort(all)
	if want := []string{rolesName, initName, asksName}; !slices.Equal(all, want) {
		t.Errorf("four runs applied %v between them, want %v", all, want)
	}
}

func TestSomeoneElsesDatabaseIsLeftAlone(t *testing.T) {
	t.Parallel()
	cfg := testdb.Name(t)
	admin := adminConn(t, cfg)
	exec(t, admin, "CREATE DATABASE "+cfg.Database)
	if _, err := migrate.Run(t.Context(), cfg, spec.FS); err == nil || !strings.Contains(err.Error(), "leaving it alone") {
		t.Errorf("error %v, want a refusal", err)
	}
	if !query[bool](t, admin, `SELECT datacl IS NULL FROM pg_database WHERE datname = $1`, cfg.Database) {
		t.Error("its privileges were changed")
	}
}

func TestInterruptedRolesFileIsFinished(t *testing.T) {
	t.Parallel()
	testdb.New(t) // makes sure the server has the roles
	cfg := testdb.Name(t)
	admin := adminConn(t, cfg)
	exec(t, admin, "CREATE DATABASE "+cfg.Database+" OWNER wf_owner")
	applied, err := migrate.Run(t.Context(), cfg, spec.FS)
	if err != nil || !slices.Equal(applied, []string{rolesName, initName, asksName}) {
		t.Fatalf("applied %v, error %v", applied, err)
	}
	if query[bool](t, admin, `SELECT EXISTS (SELECT 1 FROM pg_database, aclexplode(datacl) WHERE datname = $1 AND grantee = 0)`, cfg.Database) {
		t.Error("PUBLIC still has rights on the database")
	}
	testdb.Engine(t, cfg) // engine_app was granted CONNECT
}

func TestRolesFileAppliedByHand(t *testing.T) {
	t.Parallel()
	testdb.New(t) // makes sure the server has the roles
	cfg := testdb.Name(t)
	exec(t, adminConn(t, cfg), "CREATE DATABASE "+cfg.Database+" OWNER wf_owner")
	byOwner := cfg
	byOwner.AdminUser, byOwner.AdminPassword, byOwner.EnginePassword = "", "", ""
	applied, err := migrate.Run(t.Context(), byOwner, spec.FS)
	if err != nil || !slices.Equal(applied, []string{initName, asksName}) {
		t.Errorf("applied %v, error %v", applied, err)
	}
}
