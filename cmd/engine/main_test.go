package main

import (
	"strconv"
	"strings"
	"testing"

	"github.com/PixlHead/patchbay/core/testdb"
)

func TestMigrateCommand(t *testing.T) {
	cfg := testdb.Name(t)
	env := map[string]string{
		"PATCHBAY_DB_HOST":            cfg.Host,
		"PATCHBAY_DB_PORT":            strconv.Itoa(int(cfg.Port)),
		"PATCHBAY_DB_NAME":            cfg.Database,
		"PATCHBAY_DB_ADMIN_USER":      cfg.AdminUser,
		"PATCHBAY_DB_ADMIN_PASSWORD":  cfg.AdminPassword,
		"PATCHBAY_DB_OWNER_PASSWORD":  cfg.OwnerPassword,
		"PATCHBAY_DB_ENGINE_PASSWORD": cfg.EnginePassword,
	}
	migrate := func() (string, error) {
		var out strings.Builder
		err := run(t.Context(), nil, []string{"migrate"}, func(k string) string { return env[k] }, nil, &out)
		return out.String(), err
	}

	out, err := migrate()
	if want := "applied 000_roles.sql to " + cfg.Database + "\napplied 001_init.sql to " + cfg.Database + "\n"; err != nil || out != want {
		t.Errorf("first run printed %q, error %v", out, err)
	}
	out, err = migrate()
	if want := cfg.Database + " is up to date\n"; err != nil || out != want {
		t.Errorf("second run printed %q, error %v", out, err)
	}

	env["PATCHBAY_DB_OWNER_PASSWORD"] = "wrong-password"
	out, err = migrate()
	if err == nil {
		t.Fatal("a wrong password was accepted")
	}
	if strings.Contains(out+err.Error(), "wrong-password") {
		t.Errorf("the error shows the password: %v", err)
	}
}

func TestUnknownCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"serve"}, {"migrate", "extra"}, {"nodes", "extra"}} {
		if err := run(t.Context(), nil, args, func(string) string { return "" }, nil, &strings.Builder{}); err == nil {
			t.Errorf("%v: want the usage text", args)
		}
	}
}
