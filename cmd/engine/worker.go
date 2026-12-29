package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/worker"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultSlots = 10
	mostSlots    = 1000
	connections  = 10 // in the pool, however many slots there are. No step holds one while it runs
)

// lanes are all that a step can be in. A misspelt one would leave a worker idle for good.
var lanes = []string{"default", "timed"}

// parseWorker reads the arguments of "engine worker" and "engine serve". ifNone are the
// lanes to take when the arguments name none, or empty if they must.
func parseWorker(args []string, ifNone string) (chosen []string, slots int, err error) {
	flags := flag.NewFlagSet("worker", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	list := flags.String("lanes", ifNone, "")
	flags.IntVar(&slots, "slots", defaultSlots, "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 || *list == "" {
		return nil, 0, errors.New(usage)
	}
	for lane := range strings.SplitSeq(*list, ",") {
		lane = strings.TrimSpace(lane)
		if !slices.Contains(lanes, lane) {
			return nil, 0, fmt.Errorf("--lanes: there is no lane %q: the lanes are %s", lane, strings.Join(lanes, " and "))
		}
		if !slices.Contains(chosen, lane) {
			chosen = append(chosen, lane)
		}
	}
	if slots < 1 || slots > mostSlots {
		return nil, 0, fmt.Errorf("--slots must be from 1 to %d", mostSlots)
	}
	return chosen, slots, nil
}

// runWorker carries out steps until ctx ends.
func runWorker(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, out io.Writer) error {
	p, err := newProcess(ctx, modules, args, "", getenv, out)
	if err != nil {
		return err
	}
	defer p.pool.Close()
	return p.worker.Run(ctx)
}

// process is what "engine worker" and "engine serve" have in common.
type process struct {
	nodes  *catalog.Catalog
	keys   *credentials.Keys
	pool   *pgxpool.Pool
	worker *worker.Worker
	say    func(format string, args ...any)
}

// newProcess makes a worker that has not begun. Everything that can be checked without the
// database is checked first. The caller closes the pool.
func newProcess(ctx context.Context, modules []sdk.Module, args []string, ifNone string, getenv func(string) string, out io.Writer) (*process, error) {
	chosen, slots, err := parseWorker(args, ifNone)
	if err != nil {
		return nil, err
	}
	nodes, err := loadNodes(modules)
	if err != nil {
		return nil, err
	}
	keys, err := readKeys(getenv)
	if err != nil {
		return nil, err
	}
	cfg, err := migrate.EngineConfigFromEnv(getenv)
	if err != nil {
		return nil, err
	}
	pool, err := openPool(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var printing sync.Mutex
	say := func(format string, args ...any) {
		printing.Lock()
		defer printing.Unlock()
		fmt.Fprintf(out, format+"\n", args...)
	}
	w, err := worker.New(worker.Config{Pool: pool, Nodes: nodes, Keys: keys, Version: version(), Lanes: chosen, Slots: slots, Say: say})
	if err != nil {
		pool.Close()
		return nil, err
	}
	say("worker %s: lanes %s, %d slots", w.ID(), strings.Join(chosen, ", "), slots)
	return &process{nodes, keys, pool, w, say}, nil
}

// openPool signs in as wf_engine only (D11).
func openPool(ctx context.Context, cfg migrate.Config) (*pgxpool.Pool, error) {
	c, err := pgxpool.ParseConfig(cfg.URL(migrate.EngineUser, cfg.EnginePassword, cfg.Database))
	if err != nil {
		return nil, err
	}
	c.MaxConns = connections
	pool, err := pgxpool.NewWithConfig(ctx, c)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil { // the pool connects only when it has to
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func readKeys(getenv func(string) string) (*credentials.Keys, error) {
	path := getenv(keyFileVariable)
	if path == "" {
		return nil, fmt.Errorf("%s is not set", keyFileVariable)
	}
	return credentials.ReadKeys(path)
}

// version is what Go knows about this build: a release, or the commit it was made from.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	settings := map[string]string{}
	for _, s := range info.Settings {
		settings[s.Key] = s.Value
	}
	commit := settings["vcs.revision"]
	if v := info.Main.Version; commit == "" || v != "" && v != "(devel)" {
		return cmp.Or(v, "unknown")
	}
	if settings["vcs.modified"] == "true" {
		commit += "+changes"
	}
	return commit
}
