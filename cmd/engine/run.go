package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/core/migrate"
	runs "github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
)

// runRun starts a run and prints its id. It does not wait for the run to end.
func runRun(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, out, notes io.Writer) error {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	input := flags.String("input", "{}", "")
	workflow, err := oneName(flags, args)
	if err != nil {
		return err
	}
	return withEngine(ctx, modules, getenv, func(conn *pgx.Conn, e *runs.Engine) error {
		run, err := e.Start(ctx, conn, workflow, []byte(*input), migrate.EngineUser)
		if err != nil {
			return notDone(out, workflow+" was not started", err)
		}
		switch run.Status {
		case "skipped", "failed":
			return fmt.Errorf("%s was not started: its limit on runs at once, %d, is reached. Run %s is stored as %s", workflow, run.Limit, run.ID, run.Status)
		case "queued":
			fmt.Fprintf(notes, "%s has reached its limit on runs at once, %d, so this run waits until another one ends\n", workflow, run.Limit)
		}
		fmt.Fprintln(out, run.ID)
		return nil
	})
}

// runCancel cancels a run.
func runCancel(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, out io.Writer) error {
	id, err := oneName(flag.NewFlagSet("cancel", flag.ContinueOnError), args)
	if err != nil {
		return err
	}
	return withEngine(ctx, modules, getenv, func(conn *pgx.Conn, e *runs.Engine) error {
		running, err := e.Cancel(ctx, conn, id, migrate.EngineUser)
		switch {
		case err != nil:
			return err
		case running == 0:
			fmt.Fprintf(out, "%s: cancelled\n", id)
		default:
			fmt.Fprintf(out, "%s: being cancelled; steps still running: %d\n", id, running)
		}
		return nil
	})
}

// oneName reads the one argument that is not an option. The options may come before it or
// after it.
func oneName(flags *flag.FlagSet, args []string) (string, error) {
	flags.SetOutput(io.Discard)
	var names []string
	for len(args) > 0 {
		if err := flags.Parse(args); err != nil {
			return "", errors.New(usage)
		}
		if args = flags.Args(); len(args) > 0 {
			names, args = append(names, args[0]), args[1:]
		}
	}
	if len(names) != 1 || names[0] == "" {
		return "", errors.New(usage)
	}
	return names[0], nil
}

// withEngine signs in as wf_engine only (D11).
func withEngine(ctx context.Context, modules []sdk.Module, getenv func(string) string, do func(*pgx.Conn, *runs.Engine) error) error {
	nodes, err := loadNodes(modules)
	if err != nil {
		return err
	}
	return withDatabase(ctx, getenv, func(conn *pgx.Conn) error { return do(conn, runs.New(nodes)) })
}

func withDatabase(ctx context.Context, getenv func(string) string, do func(*pgx.Conn) error) error {
	cfg, err := migrate.EngineConfigFromEnv(getenv)
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, cfg.URL(migrate.EngineUser, cfg.EnginePassword, cfg.Database))
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if err := save.Prepare(ctx, conn); err != nil {
		return err
	}
	return do(conn)
}

// notDone lists the reasons when there can be several.
func notDone(out io.Writer, outcome string, err error) error {
	var reasons []string
	if problems, ok := errors.AsType[definition.Problems](err); ok {
		for _, p := range problems {
			reasons = append(reasons, p.String())
		}
	} else if refused, ok := errors.AsType[*runs.Refused](err); ok {
		reasons = refused.Reasons
	} else {
		return err
	}
	if len(reasons) == 1 {
		return fmt.Errorf("%s: %s", outcome, reasons[0])
	}
	for _, r := range reasons {
		fmt.Fprintln(out, r)
	}
	return fmt.Errorf("%s: %d found", outcome, len(reasons))
}
