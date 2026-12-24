package sdk

import (
	"fmt"
	"io"
	"strings"
)

// Log takes the lines a node writes while it runs. A write never fails and never waits
// for the database.
type Log struct {
	Stdout, Stderr io.Writer // output of a program the node runs
	Notes          io.Writer // the node's own remarks
}

// Printf writes one line to Notes.
func (l *Log) Printf(format string, args ...any) {
	line := strings.TrimSuffix(fmt.Sprintf(format, args...), "\n") + "\n"
	io.WriteString(l.Notes, line)
}

// complete returns the log with a writer in every field, so that a node never finds nil.
func (l *Log) complete() *Log {
	c := Log{io.Discard, io.Discard, io.Discard}
	if l != nil {
		if l.Stdout != nil {
			c.Stdout = l.Stdout
		}
		if l.Stderr != nil {
			c.Stderr = l.Stderr
		}
		if l.Notes != nil {
			c.Notes = l.Notes
		}
	}
	return &c
}
