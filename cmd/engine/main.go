// Command engine is the workflow engine's one binary.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/spec"
)

const usage = `usage: engine <command>

commands:
  migrate                              create the roles and the database if needed, then apply the SQL files that have not run
  validate [--manifests <dir>] <file>  check a workflow definition and list everything wrong with it
  apply [--manifests <dir>] <file>     check a workflow definition and save it
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "engine:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch command, args := args[0], args[1:]; command {
	case "migrate":
		return runMigrate(ctx, args, getenv, out)
	case "validate":
		return runValidate(args, out)
	case "apply":
		return runApply(ctx, args, getenv, out)
	}
	return errors.New(usage)
}

func runMigrate(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) != 0 {
		return errors.New(usage)
	}
	cfg, err := migrate.ConfigFromEnv(getenv)
	if err != nil {
		return err
	}
	applied, err := migrate.Run(ctx, cfg, spec.FS)
	for _, name := range applied {
		fmt.Fprintf(out, "applied %s to %s\n", name, cfg.Database)
	}
	if err != nil {
		return err
	}
	if len(applied) == 0 {
		fmt.Fprintf(out, "%s is up to date\n", cfg.Database)
	}
	return nil
}
