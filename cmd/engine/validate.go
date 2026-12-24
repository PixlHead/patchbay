package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/PixlHead/patchbay/core/catalog"
	"github.com/PixlHead/patchbay/core/definition"
	"github.com/PixlHead/patchbay/spec"
)

// runValidate checks one definition. Until M2, when the nodes are part of the
// binary, the manifests come from files: the examples in spec/, or a directory.
func runValidate(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("manifests", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 {
		return errors.New(usage)
	}
	var files fs.FS = spec.FS
	from := "examples"
	if *dir != "" {
		files, from = os.DirFS(*dir), "."
	}
	nodes, err := catalog.Load(files, from)
	if err != nil {
		return fmt.Errorf("manifests: %w", err)
	}
	name := flags.Arg(0)
	b, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	w, err := definition.Load(b, nodes)
	if problems, ok := errors.AsType[definition.Problems](err); ok {
		for _, p := range problems {
			fmt.Fprintln(out, p)
		}
		return fmt.Errorf("%s is not valid: %d found", filepath.Base(name), len(problems))
	}
	if err != nil {
		return err
	}
	var used []string
	for _, module := range slices.Sorted(maps.Keys(nodes.Modules())) {
		used = append(used, module+" "+nodes.Modules()[module])
	}
	fmt.Fprintf(out, "%s is valid: workflow %s, checked against %s\n", filepath.Base(name), w.ID, strings.Join(used, ", "))
	return nil
}
