package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/PixlHead/patchbay/core/config"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/policy"
	"github.com/jackc/pgx/v5"
)

const configVariable = "PATCHBAY_CONFIG_FILE"

// moved has the variables that "engine serve" read before there was a config file, each with its key
// in the file.
var moved = [][2]string{
	{"PATCHBAY_CATCH_UP", "defaults.catch_up"},
	{"PATCHBAY_LISTEN", "webhooks.listen"},
	{"PATCHBAY_PING_CREDENTIAL", "notifier.credential"},
}

// refuseMoved makes sure that no such variable is set. Ignoring one would change what the engine does
// without a word.
func refuseMoved(getenv func(string) string) error {
	var found []string
	for _, m := range moved {
		if getenv(m[0]) != "" {
			found = append(found, fmt.Sprintf("%s is not read any more. Write its value as %s in the file that %s names, and unset it", m[0], m[1], configVariable))
		}
	}
	if found == nil {
		return nil
	}
	return errors.New(strings.Join(found, "\n"))
}

// readConfig reads the config file, or returns the defaults if there is none.
func readConfig(getenv func(string) string) (*config.Config, error) {
	path := getenv(configVariable)
	if path == "" {
		return config.Default(), nil
	}
	c, err := config.Read(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", configVariable, err)
	}
	return c, nil
}

// notYetAsked is for a policy with rules. Someone who wrote one would rely on it.
const notYetAsked = "the policy has rules, but this version of the engine does not ask for approval yet: no step waits because of them"

// runPolicy shows the policy in force, or puts the one of the config file in force.
func runPolicy(ctx context.Context, args []string, getenv func(string) string, out, notes io.Writer) error {
	switch {
	case len(args) == 0:
		return withDatabase(ctx, getenv, func(conn *pgx.Conn) error { return showPolicy(ctx, conn, out) })
	case len(args) > 1 || args[0] != "apply":
		return errors.New(usage)
	}
	if getenv(configVariable) == "" {
		return fmt.Errorf("%s is not set: it names the file with the policy", configVariable)
	}
	c, err := readConfig(getenv)
	if err != nil {
		return err
	}
	if c.Policy == nil {
		return fmt.Errorf(`%s: the file has no policy. One without rules is written as "policy": {}`, configVariable)
	}
	return withDatabase(ctx, getenv, func(conn *pgx.Conn) error {
		version, previous, err := policy.Apply(ctx, conn, c.Policy, migrate.EngineUser)
		switch {
		case err != nil:
			return err
		case version == previous:
			fmt.Fprintf(out, "policy: version %d is unchanged\n", version)
		case previous == 0:
			fmt.Fprintf(out, "policy: version %d is in force\n", version)
		default:
			fmt.Fprintf(out, "policy: version %d is in force (was version %d)\n", version, previous)
		}
		if len(c.Policy.RequireApproval) > 0 {
			fmt.Fprintln(notes, notYetAsked)
		}
		return nil
	})
}

func showPolicy(ctx context.Context, conn *pgx.Conn, out io.Writer) error {
	p, err := policy.Current(ctx, conn)
	if err != nil {
		return err
	}
	if p.Version == 0 {
		fmt.Fprintln(out, "no policy is stored yet, so nothing needs approval")
		return nil
	}
	var b bytes.Buffer
	if err := json.Indent(&b, p.Document, "", "  "); err != nil {
		return err
	}
	fmt.Fprintf(out, "version %d\n%s\n", p.Version, &b)
	return nil
}

// checkPolicy makes sure that the policy in force is the one of the config file, unless the file says
// nothing about it (nil).
func checkPolicy(ctx context.Context, conn policy.Database, p *policy.Policy) error {
	if p == nil {
		return nil
	}
	current, err := policy.Current(ctx, conn)
	if err != nil || current.Is(p) {
		return err
	}
	return fmt.Errorf(`the config file has another policy than the database, where %s is in force. "engine policy" shows that one, and "engine policy apply" puts the one of the file in force`, current.Name())
}
