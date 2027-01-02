package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf16"

	runs "github.com/PixlHead/patchbay/core/run"
	"github.com/PixlHead/patchbay/sdk"
	"github.com/jackc/pgx/v5"
)

// toTheMinute is how a deadline is shown. It leaves the seconds out, so it never shows a later one.
const toTheMinute = "2006-01-02 15:04 UTC"

// mostListed is how many requests "engine approvals list" shows.
const mostListed = 200

// runApprovals shows the requests for a person's approval, or answers one.
func runApprovals(ctx context.Context, modules []sdk.Module, args []string, getenv func(string) string, out, notes io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	command, args := args[0], args[1:]
	flags := flag.NewFlagSet("approvals", flag.ContinueOnError)
	switch command {
	case "list":
		if len(args) > 0 {
			return errors.New(usage)
		}
		return withDatabase(ctx, getenv, func(conn *pgx.Conn) error { return listApprovals(ctx, conn, out, notes) })
	case "show":
		id, err := oneName(flags, args)
		if err != nil {
			return err
		}
		return withDatabase(ctx, getenv, func(conn *pgx.Conn) error {
			a, err := runs.ReadApproval(ctx, conn, id)
			if err != nil {
				return err
			}
			return showApproval(out, a)
		})
	case "approve", "deny":
		comment := flags.String("comment", "", "")
		id, err := oneName(flags, args)
		if err != nil {
			return err
		}
		answer := runs.Answer{Approve: command == "approve", Comment: *comment, Via: "command"}
		return withEngine(ctx, modules, getenv, func(conn *pgx.Conn, e *runs.Engine) error {
			if err := e.Decide(ctx, conn, id, answer); err != nil {
				return err
			}
			fmt.Fprintf(out, "%s: %s\n", id, map[bool]string{true: "approved", false: "denied"}[answer.Approve])
			return nil
		})
	}
	return errors.New(usage)
}

func listApprovals(ctx context.Context, conn *pgx.Conn, out, notes io.Writer) error {
	list, err := runs.ListApprovals(ctx, conn, mostListed+1)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(out, "nothing waits for approval")
		return nil
	}
	more := len(list) > mostListed
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tUNTIL\tWORKFLOW\tSTEP\tNODE\tASKED BY")
	for _, a := range list[:min(len(list), mostListed)] {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", a.ID, a.ExpiresAt.UTC().Format(toTheMinute), shown(a.Workflow), shown(a.Step), shown(cmp.Or(a.Node, "-")), askedBy(&a))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if more {
		fmt.Fprintf(notes, "there are more: only the %d most urgent ones are listed\n", mostListed)
	}
	return nil
}

// askedBy says why a step needs approval.
func askedBy(a *runs.Approval) string {
	var why []string
	if a.ByPolicy {
		why = append(why, "the policy ("+strings.Join(a.Capabilities, ", ")+")")
	}
	if a.ByFlow {
		why = append(why, "the workflow")
	}
	return shown(strings.Join(why, ", "))
}

// showApproval writes everything about a request. What comes from outside the engine is indented, so
// that no line of it can pass for one of the engine's own.
func showApproval(out io.Writer, a *runs.Approval) error {
	var b strings.Builder
	line := func(name, value string) { fmt.Fprintf(&b, "%-11s%s\n", name+":", shown(value)) }
	moment := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	line("Approval", a.ID)
	status := a.Status
	if status == "pending" && a.Overdue {
		status = "nobody answered in time"
	}
	line("Status", status)
	line("Workflow", a.Workflow)
	line("Run", a.Run)
	line("Step", a.Step)
	if a.Node != "" {
		line("Node", a.Node)
	}
	line("Asked by", askedBy(a))
	line("Asked at", moment(a.RequestedAt))
	line("Until", moment(a.ExpiresAt))
	if a.DecidedBy != "" {
		line("Answer by", a.DecidedBy)
	}
	if !a.DecidedAt.IsZero() {
		line("Closed at", moment(a.DecidedAt))
	}
	block := func(name, text string) { fmt.Fprintf(&b, "\n%s:\n%s\n", name, indented(text)) }
	document := func(name string, doc []byte) error {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, doc, "", "  "); err != nil {
			return err
		}
		block(name, pretty.String())
		return nil
	}
	if a.Comment != "" {
		block("Comment", a.Comment)
	}
	if a.Node == "" {
		block("Message", a.Message)
		if err := document("Details", a.Details); err != nil {
			return err
		}
	} else if err := document("What will run", a.Input); err != nil {
		return err
	}
	_, err := io.WriteString(out, b.String())
	return err
}

// indented is a text of several lines with two spaces before each.
func indented(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = "  " + shown(l)
	}
	return strings.Join(lines, "\n")
}

// shown writes each character that a terminal would not show as what it is in the way of JSON, such as
// \u202e: control characters, those that change the direction of writing, invisible ones, and every
// space but the usual one. Otherwise a text could look like another one. In JSON it stays the same
// value.
func shown(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsPrint(r) && !unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector):
			b.WriteRune(r)
		case r > 0xFFFF:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, high, low)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}
