package migrate

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/PixlHead/patchbay/spec"
)

func TestReadFilesFindsTheSpecMigrations(t *testing.T) {
	roles, migrations, err := readFiles(spec.FS)
	if err != nil {
		t.Fatal(err)
	}
	if roles.name != "000_roles.sql" || len(migrations) == 0 || migrations[0].name != "001_init.sql" {
		t.Fatalf("roles %q, migrations %v", roles.name, migrations)
	}
	for _, f := range migrations {
		if f.name == "queries.sql" {
			t.Error("queries.sql is not a migration")
		}
		if _, err := f.body(); err != nil {
			t.Error(err)
		}
	}
}

func TestReadFilesRefusesABrokenSet(t *testing.T) {
	sql := &fstest.MapFile{Data: []byte("SELECT 1;")}
	for name, fsys := range map[string]fstest.MapFS{
		"no roles file":  {"db/001_a.sql": sql},
		"a number twice": {"db/000_roles.sql": sql, "db/001_a.sql": sql, "db/001_b.sql": sql},
	} {
		if _, _, err := readFiles(fsys); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestStatementsSplitsTheRolesFile(t *testing.T) {
	roles, _, err := readFiles(spec.FS)
	if err != nil {
		t.Fatal(err)
	}
	var starts []string
	for _, s := range statements(roles.sql) {
		starts = append(starts, strings.Join(strings.Fields(s)[:2], " "))
	}
	want := []string{"CREATE ROLE", "CREATE ROLE", "CREATE ROLE", "CREATE DATABASE", "REVOKE ALL", "GRANT CONNECT"}
	if !slices.Equal(starts, want) {
		t.Errorf("got %v, want %v", starts, want)
	}
}

func TestStatementsIgnoresSemicolonsInQuotesAndComments(t *testing.T) {
	got := statements("SELECT ';--'; -- a; b\nSELECT \";\" -- end")
	if want := []string{"SELECT ';--'", `SELECT ";"`}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestInterpolateRefusesAnUnknownVariable(t *testing.T) {
	if _, err := interpolate("SELECT :'nope'", nil); err == nil {
		t.Error("want an error")
	}
}

func TestBody(t *testing.T) {
	for sql, ok := range map[string]bool{
		"BEGIN;\nSELECT 1;\nCOMMIT;\n":                true,
		"SELECT 1;":                                   true,
		"BEGIN;\nSELECT 1;":                           false,
		"BEGIN;\nCOMMIT;\nSELECT 1;":                  false,
		"BEGIN;\nCOMMIT;\nBEGIN;\nSELECT 1;\nCOMMIT;": false,
	} {
		body, err := file{name: "001_a.sql", sql: sql}.body()
		if (err == nil) != ok {
			t.Errorf("%q: error %v, want ok %v", sql, err, ok)
		}
		if err == nil && strings.TrimSpace(body) != "SELECT 1;" {
			t.Errorf("%q: body %q", sql, body)
		}
	}
}

func TestPlan(t *testing.T) {
	roles := file{name: "000_roles.sql", sha256: "r"}
	files := []file{{name: "001_a.sql", sha256: "a"}, {name: "002_b.sql", sha256: "b"}, {name: "003_c.sql", sha256: "c"}}
	for name, tc := range map[string]struct {
		done    map[string]string
		pending int
		err     string
	}{
		"new database":              {nil, 3, ""},
		"some have run":             {map[string]string{"000_roles.sql": "r", "001_a.sql": "a"}, 2, ""},
		"all have run":              {map[string]string{"001_a.sql": "a", "002_b.sql": "b", "003_c.sql": "c"}, 0, ""},
		"an applied file changed":   {map[string]string{"001_a.sql": "x"}, 0, "001_a.sql has changed"},
		"the roles file changed":    {map[string]string{"000_roles.sql": "x"}, 0, "000_roles.sql has changed"},
		"the database is newer":     {map[string]string{"004_d.sql": "d"}, 0, "004_d.sql, which this build does not know"},
		"a file was added too late": {map[string]string{"001_a.sql": "a", "003_c.sql": "c"}, 0, "002_b.sql has not run"},
	} {
		pending, err := plan(tc.done, roles, files)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: error %v, want %q", name, err, tc.err)
			}
		} else if err != nil || len(pending) != tc.pending {
			t.Errorf("%s: %d pending, error %v; want %d", name, len(pending), err, tc.pending)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{
		"PATCHBAY_DB_HOST": "db.internal", "PATCHBAY_DB_PORT": "5432", "PATCHBAY_DB_NAME": "workflow",
		"PATCHBAY_DB_OWNER_PASSWORD": "o",
	}
	get := func(k string) string { return env[k] }
	if _, err := ConfigFromEnv(get); err != nil {
		t.Errorf("without an admin user: %v", err)
	}
	env["PATCHBAY_DB_ADMIN_USER"] = "postgres"
	if _, err := ConfigFromEnv(get); err == nil || !strings.Contains(err.Error(), "PATCHBAY_DB_ENGINE_PASSWORD") {
		t.Errorf("an admin user needs the engine password: %v", err)
	}
	env["PATCHBAY_DB_PORT"] = "70000"
	if _, err := ConfigFromEnv(get); err == nil || !strings.Contains(err.Error(), "PATCHBAY_DB_PORT") {
		t.Errorf("bad port: %v", err)
	}
}

// A password can hold any character.
func TestInterpolateQuoting(t *testing.T) {
	vars := map[string]string{"pw": `a'b\c;--":'db'`, "db": `we"ird`}
	got, err := interpolate(`ALTER ROLE x PASSWORD :'pw' :"db"`, vars)
	if err != nil {
		t.Fatal(err)
	}
	if want := `ALTER ROLE x PASSWORD 'a''b\c;--":''db''' "we""ird"`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
