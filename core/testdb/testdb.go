// Package testdb gives each test its own database on the development Postgres,
// so that tests, packages and whole sessions can run side by side.
package testdb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/spec"
	"github.com/jackc/pgx/v5"
)

// The defaults match the Makefile. The passwords protect nothing: they belong to
// a throwaway server that listens on this machine only.
func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// Name returns the settings for a database that does not exist yet, and drops
// the database, if the test created it, when the test ends. The name is
// PATCHBAY_TEST_DB_NAME plus a random ending.
func Name(t testing.TB) migrate.Config {
	t.Helper()
	base := env("PATCHBAY_TEST_DB_NAME", "patchbay_test")
	if !strings.Contains(base, "test") || len(base) > 50 {
		t.Fatalf("PATCHBAY_TEST_DB_NAME is %q: it must contain \"test\", because these databases are dropped, and have at most 50 characters", base)
	}
	port, err := migrate.ParsePort(env("PATCHBAY_DB_PORT", "54316"))
	if err != nil {
		t.Fatalf("PATCHBAY_DB_PORT: %v", err)
	}
	ending := make([]byte, 4)
	rand.Read(ending)
	cfg := migrate.Config{
		Host:           env("PATCHBAY_DB_HOST", "127.0.0.1"),
		Port:           port,
		Database:       base + "_" + hex.EncodeToString(ending),
		AdminUser:      env("PATCHBAY_DB_ADMIN_USER", "postgres"),
		AdminPassword:  env("PATCHBAY_DB_ADMIN_PASSWORD", "dev-admin"),
		OwnerPassword:  env("PATCHBAY_DB_OWNER_PASSWORD", "dev-owner"),
		EnginePassword: env("PATCHBAY_DB_ENGINE_PASSWORD", "dev-engine"),
	}
	t.Cleanup(func() {
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, cfg.URL(cfg.AdminUser, cfg.AdminPassword, "postgres"))
		if err != nil {
			t.Errorf("drop %s: %v", cfg.Database, err)
			return
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{cfg.Database}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop %s: %v", cfg.Database, err)
		}
	})
	return cfg
}

// New returns the settings for a fresh database with every migration applied.
func New(t testing.TB) migrate.Config {
	t.Helper()
	cfg := Name(t)
	if _, err := migrate.Run(t.Context(), cfg, spec.FS); err != nil {
		t.Fatalf("migrate %s (is Postgres up? run: make db-up): %v", cfg.Database, err)
	}
	return cfg
}

// Engine connects as wf_engine, the way the running engine does.
func Engine(t testing.TB, cfg migrate.Config) *pgx.Conn {
	t.Helper()
	return Connect(t, cfg, "wf_engine", cfg.EnginePassword)
}

// Owner connects as wf_owner.
func Owner(t testing.TB, cfg migrate.Config) *pgx.Conn {
	t.Helper()
	return Connect(t, cfg, "wf_owner", cfg.OwnerPassword)
}

// Connect opens a connection that closes when the test ends.
func Connect(t testing.TB, cfg migrate.Config, user, password string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), cfg.URL(user, password, cfg.Database))
	if err != nil {
		t.Fatalf("connect as %s (is Postgres up? run: make db-up): %v", user, err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}
