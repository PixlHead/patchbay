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
	"github.com/PixlHead/patchbay/sdk"
	"github.com/PixlHead/patchbay/spec"
)

const usage = `usage: engine <command>

commands:
  migrate          create the roles and the database if needed, then apply the SQL files that have not run
  nodes            list the nodes in this build and what each is able to do
  validate <file>  check a workflow definition and list everything wrong with it
  apply <file>     check a workflow definition and save it
  run <workflow> [--input <json>]
                   start a run of a saved workflow and print its id. If the workflow has
                   reached its limit on runs at once, the run waits, or is not started
  cancel <run id>  cancel a run
  serve [--lanes <list>] [--slots <n>]
                   run everything until it is stopped: a worker, the search for steps whose
                   worker died or whose time is up, the runs of schedules, the start of runs
                   that wait for others to end, the engine's own pings, and the webhooks if
                   the config file has an address for them. The lanes are default and timed,
                   and it takes both unless told otherwise
  worker --lanes <list> [--slots <n>]
                   a worker only: carry out the steps of runs until it is stopped. Like
                   serve it runs 10 steps at once unless told otherwise

  policy           show the policy in force, which says what needs a person's approval
  policy apply     put the policy of the config file in force, for the runs that start from
                   then on

  approvals list   show which steps wait for a person's approval, the most urgent first
  approvals show <id>
                   show one request: what will run, why it needs approval, and until when
  approvals approve <id> [--comment <text>]
                   let the step run, or let the run go on if it is an approval step
  approvals deny <id> [--comment <text>]
                   refuse it, which fails the step. So does no answer in time

  credentials add <name> --type <type>
                   store a new credential, such as one of the type ssh.key
  credentials rotate <name>
                   replace the value of a credential
  credentials rotate --key
                   encrypt every credential again with the first key in the key file
  credentials delete <name>
                   delete a credential

PATCHBAY_CONFIG_FILE names the config file, which "serve" and "policy apply" read.

"credentials add" and "credentials rotate <name>" read the value from standard input, as
a JSON object with a string for each field. Never write it as an argument.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The first signal ends ctx, which a command that waits for its input does not see. So
	// a second one ends the program.
	context.AfterFunc(ctx, stop)
	if err := run(ctx, modules(), os.Args[1:], os.Getenv, os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "engine:", err)
		os.Exit(1)
	}
}

// run does what the arguments say. modules are the node modules to offer. What a person should
// know, but a script does not expect among the results, goes to notes.
func run(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, in io.Reader, out, notes io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch command, args := args[0], args[1:]; command {
	case "migrate":
		return runMigrate(ctx, args, getenv, out)
	case "nodes":
		if len(args) == 0 {
			return runNodes(modules, out)
		}
	case "validate":
		return runValidate(modules, args, out)
	case "apply":
		return runApply(ctx, modules, args, getenv, out)
	case "run":
		return runRun(ctx, modules, args, getenv, out, notes)
	case "cancel":
		return runCancel(ctx, modules, args, getenv, out)
	case "serve":
		return runServe(ctx, modules, args, getenv, out)
	case "worker":
		return runWorker(ctx, modules, args, getenv, out)
	case "policy":
		return runPolicy(ctx, args, getenv, out)
	case "approvals":
		return runApprovals(ctx, modules, args, getenv, out, notes)
	case "credentials":
		return runCredentials(ctx, modules, args, getenv, in, out)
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
