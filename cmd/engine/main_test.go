package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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
		err := run(t.Context(), nil, []string{"migrate"}, func(k string) string { return env[k] }, nil, &out, io.Discard)
		return out.String(), err
	}

	out, err := migrate()
	if want := "applied 000_roles.sql to " + cfg.Database + "\napplied 001_init.sql to " + cfg.Database + "\napplied 002_approvals.sql to " + cfg.Database + "\n"; err != nil || out != want {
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

// A command that waits for its input does not look at its context, so the first signal
// cannot stop it. The second one must.
func TestSecondSignalStopsTheEngine(t *testing.T) {
	dir := t.TempDir()
	engine, keys := filepath.Join(dir, "engine"), filepath.Join(dir, "keys")
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", engine, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	if err := os.WriteFile(keys, []byte(keyLine("k1")), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), engine, "credentials", "add", "x", "--type", "ssh.key")
			// It waits for the value before it connects, so it needs no database.
			cmd.Env = append(os.Environ(), "PATCHBAY_DB_HOST=127.0.0.1", "PATCHBAY_DB_PORT=1", "PATCHBAY_DB_NAME=none",
				"PATCHBAY_DB_ENGINE_PASSWORD=none", "PATCHBAY_CREDENTIAL_KEY_FILE="+keys)
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			// More than a pipe holds, so the engine is reading once this returns.
			_, err = in.Write(make([]byte, 512<<10))
			go func() { ended <- cmd.Wait() }()
			if err != nil {
				t.Fatalf("the engine did not read its input: %v, %v", err, <-ended)
			}
			// Again and again, because two at once can count as one.
			for deadline := time.After(10 * time.Second); ; {
				cmd.Process.Signal(sig)
				select {
				case <-ended:
					if status := cmd.ProcessState.Sys().(syscall.WaitStatus); status.Signal() != sig {
						t.Errorf("it ended with %v", cmd.ProcessState)
					}
					return
				case <-deadline:
					cmd.Process.Kill()
					t.Fatal("it did not end")
				case <-time.After(100 * time.Millisecond):
				}
			}
		})
	}
}

func TestUnknownCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"server"}, {"migrate", "extra"}, {"nodes", "extra"}} {
		if err := run(t.Context(), nil, args, func(string) string { return "" }, nil, &strings.Builder{}, io.Discard); err == nil {
			t.Errorf("%v: want the usage text", args)
		}
	}
}
