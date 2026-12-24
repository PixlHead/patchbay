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

// file is a definition to check, with the manifests to check it against.
type file struct {
	name    string
	content []byte
	nodes   *catalog.Catalog
}

// readFile reads the arguments that validate and apply share. Until M2, when the nodes
// are part of the binary, the manifests come from files: the examples in spec/, or a
// directory.
func readFile(command string, args []string) (*file, error) {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	dir := flags.String("manifests", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() != 1 {
		return nil, errors.New(usage)
	}
	var files fs.FS = spec.FS
	from := "examples"
	if *dir != "" {
		files, from = os.DirFS(*dir), "."
	}
	nodes, err := catalog.Load(files, from)
	if err != nil {
		return nil, fmt.Errorf("manifests: %w", err)
	}
	name := flags.Arg(0)
	b, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	return &file{filepath.Base(name), b, nodes}, nil
}

// report lists everything wrong with the definition, if that is what the error is.
func (f *file) report(out io.Writer, outcome string, err error) error {
	problems, ok := errors.AsType[definition.Problems](err)
	if !ok {
		return err
	}
	for _, p := range problems {
		fmt.Fprintln(out, p)
	}
	return fmt.Errorf("%s %s: %d found", f.name, outcome, len(problems))
}

// runValidate checks one definition.
func runValidate(args []string, out io.Writer) error {
	f, err := readFile("validate", args)
	if err != nil {
		return err
	}
	w, err := definition.Load(f.content, f.nodes)
	if err != nil {
		return f.report(out, "is not valid", err)
	}
	var used []string
	for _, module := range slices.Sorted(maps.Keys(f.nodes.Modules())) {
		used = append(used, module+" "+f.nodes.Modules()[module])
	}
	fmt.Fprintf(out, "%s is valid: workflow %s, checked against %s\n", f.name, w.ID, strings.Join(used, ", "))
	return nil
}
