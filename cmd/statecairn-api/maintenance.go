package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/hirokimatsueda/statecairn/internal/maintenance"
)

// runSetMaintenance turns maintenance mode on or off.
// On, the API refuses changes and the
// queue starts no new phase; phases already running go on to the end
// (stop them with the incident-response runbook §2 ③). The reason goes to
// the audit log and show-maintenance, never to users.
//
// GitHub events received meanwhile are held. While any are held, -off
// needs -process-held-events (make their runs, which may apply a merge
// made during the incident) or -drop-held-events (make none).
func runSetMaintenance(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-maintenance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	on := fs.Bool("on", false, "turn maintenance mode on")
	off := fs.Bool("off", false, "turn maintenance mode off")
	reason := fs.String("reason", "", fmt.Sprintf("with -on: why, for the audit log (1 to %d characters; not shown to users)", maintenance.MaxReason))
	process := fs.Bool("process-held-events", false, "with -off: make runs from the GitHub events held meanwhile")
	drop := fs.Bool("drop-held-events", false, "with -off: drop the GitHub events held meanwhile; no run is made from them")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *on == *off || (*on && (*reason == "" || *process || *drop)) || (*off && *reason != "") || (*process && *drop) || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if *on {
		changed, err := maintenance.On(ctx, conn, *reason)
		if err != nil {
			return err
		}
		if !changed {
			fmt.Fprintln(stderr, "maintenance mode was already on; the reason is unchanged")
			return nil
		}
		fmt.Fprintln(stderr, "maintenance mode is on: changes are refused, no new phase starts and GitHub events are held. Running phases go on.")
		return nil
	}
	held := maintenance.Unchosen
	switch {
	case *process:
		held = maintenance.ProcessHeld
	case *drop:
		held = maintenance.DropHeld
	}
	changed, n, err := maintenance.Off(ctx, conn, held)
	var heldErr *maintenance.HeldError
	if errors.As(err, &heldErr) {
		return fmt.Errorf("%d GitHub events are held; maintenance mode stays on. Run again with -process-held-events to make their runs (a merge may be applied) or -drop-held-events to make none", heldErr.N)
	} else if err != nil {
		return err
	}
	if !changed {
		fmt.Fprintln(stderr, "maintenance mode was already off")
		return nil
	}
	switch {
	case n == 0:
		fmt.Fprintln(stderr, "maintenance mode is off")
	case held == maintenance.DropHeld:
		fmt.Fprintf(stderr, "maintenance mode is off; dropped %d held GitHub events\n", n)
	default:
		fmt.Fprintf(stderr, "maintenance mode is off; %d held GitHub events will be processed\n", n)
	}
	return nil
}

// runShowMaintenance prints whether maintenance mode is on, since when and
// why.
func runShowMaintenance(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("show-maintenance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	s, err := maintenance.Get(ctx, conn)
	if err != nil {
		return err
	}
	if !s.Enabled {
		fmt.Fprintln(stdout, "off")
		return nil
	}
	n, err := maintenance.Held(ctx, conn)
	if err != nil {
		return err
	}
	// Phases that started before the mode was turned on go on, and their
	// jobs may be created up to the Kubernetes request timeout after it:
	// the operator waits for these to end or
	// stops them (incident-response.md §2 ③).
	var running int64
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM runs WHERE status IN ('planning', 'applying')`).Scan(&running); err != nil {
		return err
	}
	// The reason is the operator's text: no control character reaches
	// the terminal.
	reason := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s.Reason)
	fmt.Fprintf(stdout, "on\nsince: %s\nreason: %s\nheld GitHub events: %d\nrunning phases: %d\n",
		s.Since.UTC().Format(time.RFC3339), reason, n, running)
	return nil
}
