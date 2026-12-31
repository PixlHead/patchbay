package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/definition"
	runs "github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/upkeep"
	"github.com/PixlHead/patchbay/nodes/discord"
	"github.com/PixlHead/patchbay/sdk"
)

// pingVariable names the credential of the type discord.webhook that the pings go to.
const pingVariable = "PATCHBAY_PING_CREDENTIAL"

// catchUpVariable says how many missed slots are run for a schedule that has no catch_up.
const catchUpVariable = "PATCHBAY_CATCH_UP"

// catchUpFrom reads it (D16).
func catchUpFrom(getenv func(string) string) (definition.CatchUp, error) {
	value := getenv(catchUpVariable)
	if value == "" {
		return definition.DefaultCatchUp, nil
	}
	c, err := definition.ParseCatchUp(value)
	if err != nil {
		return c, fmt.Errorf("%s: %w", catchUpVariable, err)
	}
	return c, nil
}

// runServe is a worker and the upkeep, until ctx ends.
func runServe(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, out io.Writer) error {
	catchUp, err := catchUpFrom(getenv)
	if err != nil {
		return err
	}
	p, err := newProcess(ctx, modules, args, strings.Join(lanes, ","), getenv, out)
	if err != nil {
		return err
	}
	defer p.pool.Close()
	c := upkeep.Config{Pool: p.pool, Nodes: p.nodes, CatchUp: catchUp, Say: p.say}
	if name := getenv(pingVariable); name != "" {
		c.Sender = pingSender(&credentials.Store{Conn: p.pool, Nodes: p.nodes, Keys: p.keys}, p.nodes, name)
	} else {
		p.say("%s is not set, so no pings are sent. They wait until it is", pingVariable)
	}
	// The upkeep writes events too, maybe before the worker has prepared their table.
	if err := save.Prepare(ctx, p.pool); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	var beside sync.WaitGroup
	beside.Go(func() { upkeep.New(c).Run(ctx) })
	err = p.worker.Run(ctx)
	stop() // the worker may not have been able to start
	beside.Wait()
	return err
}

// pingSender reads the credential each time, as a step does.
func pingSender(store *credentials.Store, nodes *catalog.Catalog, name string) func(context.Context) (upkeep.Send, error) {
	return func(ctx context.Context) (upkeep.Send, error) {
		// The node has the slot that says which type the credential must have.
		node, known := nodes.Node("discord.send_message")
		if !known {
			return nil, errors.New("this build of the engine has no node discord.send_message")
		}
		slots, filter, err := store.Read(ctx, node, map[string]string{"webhook": name})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", pingVariable, err)
		}
		var webhook struct {
			URL sdk.Secret `json:"url"`
		}
		if err := json.Unmarshal(slots["webhook"], &webhook); err != nil {
			return nil, fmt.Errorf("%s: the credential %q cannot be read", pingVariable, name) // the error may quote it
		}
		return func(ctx context.Context, p runs.Ping) error {
			if err := discord.Ping(ctx, webhook.URL, pingText(p)); err != nil {
				return errors.New(filter.Text(err.Error()))
			}
			return nil
		}, nil
	}
}

// longestCode is how much of an error's code a ping has. A node can choose a long one, and
// Discord refuses a message of more than 2,000 characters.
const longestCode = 100

// pingText is a ping as Discord shows it.
func pingText(p runs.Ping) string {
	var b strings.Builder
	switch {
	case p.Kind == "run_failed":
		fmt.Fprintf(&b, "**A run of `%s` failed**\n", p.Workflow)
	case p.Requeued:
		fmt.Fprintf(&b, "**A step of `%s` lost its worker** and is in the queue again\n", p.Workflow)
	default:
		fmt.Fprintf(&b, "**A step of `%s` lost its worker** and has failed\n", p.Workflow)
	}
	fmt.Fprintf(&b, "Run: `%s`\n", p.Run)
	if p.Step != "" {
		fmt.Fprintf(&b, "Step: `%s`", p.Step)
		if p.Attempt > 0 {
			fmt.Fprintf(&b, ", attempt %d", p.Attempt)
		}
		b.WriteByte('\n')
	}
	code := p.Code
	if len(code) > longestCode { // it has only letters, digits and underscores
		code = code[:longestCode] + "…"
	}
	fmt.Fprintf(&b, "Error: `%s`", code)
	if p.Message != "" {
		// In a block, so that nothing in it is formatted. It must not be able to end the block.
		fmt.Fprintf(&b, "\n```\n%s\n```", strings.ReplaceAll(p.Message, "```", "'''"))
	}
	return b.String()
}
