// Package migrate applies the SQL files under spec/db to a database.
//
// 000_roles.sql runs once, as a superuser. The numbered files after it run once
// each, in order, as wf_owner (D11). The table schema_migrations in the target
// database records which have run.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"

	"github.com/jackc/pgx/v5"
)

const (
	ownerRole = "wf_owner"
	adminDB   = "postgres"

	lockSQL = `SELECT pg_advisory_lock(hashtextextended('engine.migrate', 0))`

	// The runner's own bookkeeping, and the only table that is not in spec/db.
	// The engine's role is given no rights on it.
	recordTableSQL = `CREATE TABLE IF NOT EXISTS schema_migrations (
  name       text PRIMARY KEY,
  sha256     text NOT NULL,
  applied_at timestamptz NOT NULL DEFAULT now()
)`
	recordSQL = `INSERT INTO schema_migrations (name, sha256) VALUES ($1, $2)`
)

var (
	createRole     = regexp.MustCompile(`(?i)^CREATE\s+ROLE\s+([a-z_]+)`)
	createDatabase = regexp.MustCompile(`(?i)^CREATE\s+DATABASE\b`)
)

// Run brings the database up to date with the files in fsys (spec.FS) and
// returns the names of those it applied, also when a later one failed. Runs
// against the same database at the same time take turns.
func Run(ctx context.Context, cfg Config, fsys fs.FS) (applied []string, err error) {
	roles, migrations, err := readFiles(fsys)
	if err != nil {
		return nil, err
	}
	rolesApplied := false
	if cfg.AdminUser != "" {
		if rolesApplied, err = applyRoles(ctx, cfg, roles); err != nil {
			return nil, fmt.Errorf("%s: %w", rolesFile, err)
		}
	}

	conn, err := connectOwner(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, lockSQL); err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, recordTableSQL); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}
	if rolesApplied {
		tag, err := conn.Exec(ctx, recordSQL+` ON CONFLICT (name) DO NOTHING`, roles.name, roles.sha256)
		if err != nil {
			return nil, fmt.Errorf("record %s: %w", roles.name, err)
		}
		if tag.RowsAffected() == 1 {
			applied = append(applied, roles.name)
		}
	}
	done, err := readRecords(ctx, conn)
	if err != nil {
		return applied, err
	}
	pending, err := plan(done, roles, migrations)
	if err != nil {
		return applied, err
	}
	for _, f := range pending {
		if err := apply(ctx, conn, f); err != nil {
			return applied, fmt.Errorf("%s: %w", f.name, err)
		}
		applied = append(applied, f.name)
	}
	return applied, nil
}

func connectOwner(ctx context.Context, cfg Config) (*pgx.Conn, error) {
	conn, err := pgx.Connect(ctx, cfg.URL(ownerRole, cfg.OwnerPassword, cfg.Database))
	if err != nil {
		return nil, fmt.Errorf("connect as %s: %w", ownerRole, err)
	}
	return conn, nil
}

// applyRoles runs the roles file unless the target database records that it has
// run. Roles belong to the whole server and a database only to itself, so for a
// second database on one server the roles are already there and are left as they
// are. The same goes for whatever an interrupted run had already created.
func applyRoles(ctx context.Context, cfg Config, roles file) (bool, error) {
	conf, err := pgx.ParseConfig(cfg.URL(cfg.AdminUser, cfg.AdminPassword, adminDB))
	if err != nil {
		return false, err
	}
	conf.RuntimeParams["standard_conforming_strings"] = "on"
	// Keep the passwords in CREATE ROLE out of the server's log.
	conf.RuntimeParams["log_statement"] = "none"
	conf.RuntimeParams["log_min_error_statement"] = "panic"
	conf.RuntimeParams["log_min_duration_statement"] = "-1"
	admin, err := pgx.ConnectConfig(ctx, conf)
	if err != nil {
		return false, fmt.Errorf("connect as %s: %w", cfg.AdminUser, err)
	}
	defer admin.Close(context.WithoutCancel(ctx))
	if _, err := admin.Exec(ctx, lockSQL); err != nil {
		return false, err
	}

	var owner string
	err = admin.QueryRow(ctx, `SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = $1`,
		cfg.Database).Scan(&owner)
	databaseExists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if databaseExists {
		if owner != ownerRole {
			return false, fmt.Errorf("the database %q exists and belongs to %s, not %s; leaving it alone",
				cfg.Database, owner, ownerRole)
		}
		recorded, err := rolesRecorded(ctx, cfg, roles)
		if err != nil || recorded {
			return false, err
		}
	}

	vars := map[string]string{
		"db":              cfg.Database,
		"owner_password":  cfg.OwnerPassword,
		"engine_password": cfg.EnginePassword,
	}
	for _, stmt := range statements(roles.sql) {
		if m := createRole.FindStringSubmatch(stmt); m != nil {
			var exists bool
			err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, m[1]).Scan(&exists)
			if err != nil {
				return false, err
			}
			if exists {
				continue
			}
		}
		if databaseExists && createDatabase.MatchString(stmt) {
			continue
		}
		sql, err := interpolate(stmt, vars)
		if err != nil {
			return false, err
		}
		if _, err := admin.Exec(ctx, sql); err != nil {
			return false, err
		}
	}
	return true, nil
}

func rolesRecorded(ctx context.Context, cfg Config, roles file) (bool, error) {
	conn, err := connectOwner(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	var exists bool
	err = conn.QueryRow(ctx, `SELECT to_regclass('schema_migrations') IS NOT NULL`).Scan(&exists)
	if err != nil || !exists {
		return false, err
	}
	done, err := readRecords(ctx, conn)
	_, recorded := done[roles.name]
	return recorded, err
}

// readRecords returns the checksum of each file that has run, by name.
func readRecords(ctx context.Context, conn *pgx.Conn) (map[string]string, error) {
	rows, err := conn.Query(ctx, `SELECT name, sha256 FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	done := map[string]string{}
	var name, sum string
	_, err = pgx.ForEachRow(rows, []any{&name, &sum}, func() error {
		done[name] = sum
		return nil
	})
	return done, err
}

// plan returns the files still to run. It refuses a database whose history does
// not match the files, because running more on top of it would hide the mismatch.
func plan(done map[string]string, roles file, migrations []file) ([]file, error) {
	known := map[string]bool{}
	for _, f := range append([]file{roles}, migrations...) {
		known[f.name] = true
		if sum, ran := done[f.name]; ran && sum != f.sha256 {
			return nil, fmt.Errorf("%s has changed since it was applied; add a new numbered file instead", f.name)
		}
	}
	var last string
	for name := range done {
		if !known[name] {
			return nil, fmt.Errorf("the database has %s, which this build does not know; use a newer build", name)
		}
		last = max(last, name)
	}
	pending := slices.DeleteFunc(slices.Clone(migrations), func(f file) bool {
		_, ran := done[f.name]
		return ran
	})
	if len(pending) > 0 && pending[0].name < last {
		return nil, fmt.Errorf("%s has not run, but the later %s has", pending[0].name, last)
	}
	return pending, nil
}

// apply runs one file and records it, in one transaction.
func apply(ctx context.Context, conn *pgx.Conn, f file) error {
	body, err := f.body()
	if err != nil {
		return err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	// The simple protocol takes a whole file of statements in one call.
	if _, err := conn.PgConn().Exec(ctx, body).ReadAll(); err != nil {
		return err
	}
	if conn.PgConn().TxStatus() != 'T' {
		return errors.New("the file ended the migration's transaction itself")
	}
	if _, err := tx.Exec(ctx, recordSQL, f.name, f.sha256); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
