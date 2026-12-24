package main

import (
	"context"
	"fmt"
	"io"

	"github.com/PixlHead/patchbay/core/migrate"
	"github.com/PixlHead/patchbay/core/save"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
)

// runApply checks one definition and saves it. It signs in as wf_engine only (D11).
func runApply(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, out io.Writer) error {
	f, err := readFile("apply", modules, args)
	if err != nil {
		return err
	}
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
	r, err := save.Definition(ctx, conn, f.content, f.nodes, migrate.EngineUser)
	if err != nil {
		return f.report(out, "was not saved", err)
	}
	what := "is unchanged"
	switch {
	case r.Created:
		fmt.Fprintf(out, "%s: saved version %d\n", r.Workflow, r.Version)
		return nil
	case r.Activated:
		what = fmt.Sprintf("is current again (was version %d)", r.Previous)
	case r.Layout:
		what = "is unchanged; layout saved"
	}
	fmt.Fprintf(out, "%s: version %d %s\n", r.Workflow, r.Version, what)
	return nil
}
