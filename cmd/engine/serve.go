package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/credentials"
	runs "github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/core/upkeep"
	"github.com/PixlHead/patchbay/core/webhook"
	"github.com/PixlHead/patchbay/nodes/discord"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5/pgxpool"
)

// listenOn opens the address that webhooks are received on, or returns nil if there is none. Calls
// that come before the engine is ready wait. The error does not quote the address, like those of the
// config.
func listenOn(ctx context.Context, address string) (net.Listener, error) {
	if address == "" {
		return nil, nil
	}
	l, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
	if err == nil {
		return l, nil
	}
	reason := "it is no address to listen on"
	if system, ok := errors.AsType[*os.SyscallError](err); ok {
		reason = system.Error()
	} else if a, ok := errors.AsType[*net.AddrError](err); ok {
		reason = a.Err
	} else if d, ok := errors.AsType[*net.DNSError](err); ok {
		reason = d.Err
	}
	return nil, fmt.Errorf("webhooks.listen in the config file: cannot listen there: %s", reason)
}

// runServe is a worker, the upkeep and the receiver of webhooks, until ctx ends.
func runServe(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, out io.Writer) error {
	if err := refuseMoved(getenv); err != nil {
		return err
	}
	settings, err := readConfig(getenv)
	if err != nil {
		return err
	}
	listener, err := listenOn(ctx, settings.Listen)
	if err != nil {
		return err
	}
	if listener != nil {
		defer listener.Close()
	}
	p, err := newProcess(ctx, modules, args, strings.Join(lanes, ","), getenv, out)
	if err != nil {
		return err
	}
	defer p.pool.Close()
	if err := checkPolicy(ctx, p.pool, settings.Policy); err != nil {
		return err
	}
	c := upkeep.Config{Pool: p.pool, Nodes: p.nodes, CatchUp: settings.CatchUp, Restarts: settings.Restarts, Say: p.say}
	if n := settings.Notifier; n != nil {
		c.Sender = pingSender(&credentials.Store{Conn: p.pool, Nodes: p.nodes, Keys: p.keys}, p.nodes, n.Credential)
	} else {
		p.say("the config has no notifier, so no pings are sent. They wait until it has one")
	}
	var receiver *webhook.Receiver
	if listener != nil {
		pool, err := pgxpool.NewWithConfig(ctx, p.pool.Config())
		if err != nil {
			return err
		}
		defer pool.Close()
		receiver = webhook.New(webhook.Config{Pool: pool, Nodes: p.nodes, Keys: p.keys, Say: p.say})
	} else {
		p.say("the config has no webhooks.listen, so no webhooks are received")
	}
	// These two write events too, maybe before the worker has prepared their table.
	if err := save.Prepare(ctx, p.pool); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	var beside sync.WaitGroup
	beside.Go(func() { upkeep.New(c).Run(ctx) })
	if receiver != nil {
		p.say("webhooks are received on http://%s%s", listener.Addr(), webhook.Prefix)
		beside.Go(func() { receiver.Run(ctx, listener) })
	}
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
			return nil, fmt.Errorf("notifier.credential in the config file: %w", err)
		}
		var webhook struct {
			URL sdk.Secret `json:"url"`
		}
		if err := json.Unmarshal(slots["webhook"], &webhook); err != nil {
			return nil, fmt.Errorf("notifier.credential in the config file: the credential %q cannot be read", name) // the error may quote it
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
	case p.Kind == "approval_requested":
		fmt.Fprintf(&b, "**`%s` needs your approval**\n", p.Workflow)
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
	if p.Kind == "approval_requested" {
		fmt.Fprintf(&b, "Until: %s\n`engine approvals show %s`", p.Until.UTC().Format(toTheMinute), p.Approval)
		return b.String()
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
