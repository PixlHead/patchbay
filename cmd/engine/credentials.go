package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
)

const (
	keyFileVariable = "PATCHBAY_CREDENTIAL_KEY_FILE"
	longestValue    = 1 << 20 // bytes of JSON
)

// credentialCommand is what the arguments of "engine credentials" ask for.
type credentialCommand struct {
	action string // add, rotate or delete
	name   string // empty for rotate --key
	kind   string // for add
}

func (c credentialCommand) reencrypts() bool { return c.action == "rotate" && c.name == "" }

// readsValue says whether the command takes a value from standard input.
func (c credentialCommand) readsValue() bool { return c.action != "delete" && !c.reencrypts() }

// parseCredentials reads the arguments. The usage text is the only error, because an
// argument that does not belong there may be a secret.
func parseCredentials(args []string) (credentialCommand, error) {
	wrong := errors.New(usage)
	if len(args) == 0 {
		return credentialCommand{}, wrong
	}
	c := credentialCommand{action: args[0]}
	flags := flag.NewFlagSet("credentials", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	key := false
	switch c.action {
	case "add":
		flags.StringVar(&c.kind, "type", "", "")
	case "rotate":
		flags.BoolVar(&key, "key", false, "")
	case "delete":
	default:
		return credentialCommand{}, wrong
	}
	// The options may come before the name or after it.
	var names []string
	for rest := args[1:]; len(rest) > 0; {
		if err := flags.Parse(rest); err != nil {
			return credentialCommand{}, wrong
		}
		if rest = flags.Args(); len(rest) > 0 {
			names, rest = append(names, rest[0]), rest[1:]
		}
	}
	if len(names) == 1 && names[0] != "" {
		c.name = names[0]
	}
	if key && len(names) == 0 {
		return c, nil
	}
	if key || len(names) != 1 || c.name == "" || c.action == "add" && c.kind == "" {
		return credentialCommand{}, wrong
	}
	return c, nil
}

// runCredentials changes the stored credentials. It reads a value from in and never
// prints one. Everything that can be checked without the database is checked first.
func runCredentials(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, in io.Reader, out io.Writer) error {
	c, err := parseCredentials(args)
	if err != nil {
		return err
	}
	store := &credentials.Store{Operator: migrate.EngineUser}
	if c.readsValue() {
		if store.Nodes, err = loadNodes(modules); err != nil {
			return err
		}
	}
	if c.action != "delete" {
		path := getenv(keyFileVariable)
		if path == "" {
			return fmt.Errorf("%s is not set", keyFileVariable)
		}
		if store.Keys, err = credentials.ReadKeys(path); err != nil {
			return err
		}
	}
	cfg, err := migrate.EngineConfigFromEnv(getenv)
	if err != nil {
		return err
	}
	var value []byte
	if c.readsValue() {
		if value, err = io.ReadAll(io.LimitReader(in, longestValue+1)); err != nil {
			return fmt.Errorf("read the value from standard input: %w", err)
		}
		if len(value) > longestValue {
			return fmt.Errorf("the value has more than %d bytes", longestValue)
		}
	}
	conn, err := pgx.Connect(ctx, cfg.URL(migrate.EngineUser, cfg.EnginePassword, cfg.Database))
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if err := save.Prepare(ctx, conn); err != nil {
		return err
	}
	store.Conn = conn

	if c.reencrypts() {
		all, err := store.Reencrypt(ctx)
		if err != nil {
			return fmt.Errorf("no credential was changed: %w", err)
		}
		for _, one := range all {
			fmt.Fprintf(out, "%s: encrypted again with the key %s\n", one.Name, one.KeyID)
		}
		if len(all) == 0 {
			fmt.Fprintln(out, "there are no credentials")
		}
		return nil
	}
	var done credentials.Credential
	var what string
	switch c.action {
	case "add":
		done, err = store.Add(ctx, c.name, c.kind, value)
		what = "added"
	case "rotate":
		done, err = store.Rotate(ctx, c.name, value)
		what = "value replaced"
	case "delete":
		done, err = store.Delete(ctx, c.name)
		what = "deleted"
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s: %s (type %s, key %s)\n", done.Name, what, done.Type, done.KeyID)
	if len(done.Short) > 0 {
		fmt.Fprintf(out, "warning: fewer than 8 characters in %s: the engine cannot remove such a value from outputs, errors and logs\n", strings.Join(done.Short, ", "))
	}
	return nil
}
