package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/vcsrun"
	"github.com/jackc/pgx/v5"
)

// Drift checks cost a plan each time, so
// their interval is set by the owners with these commands, within
// minDriftInterval and maxDriftInterval, and only on a workspace
// linked to a repository. The checks are made by a serve configured
// for GitHub only; without it, a setting does nothing.
const (
	minDriftInterval = vcsrun.MinDriftInterval
	maxDriftInterval = vcsrun.MaxDriftInterval
)

func runSetDriftCheck(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-drift-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	interval := fs.Duration("interval", 0, "how often to check, from 1h to 720h (for example 24h)")
	off := fs.Bool("off", false, "stop checking the workspace")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ws == "" || (*interval == 0) == !*off || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	if !*off && (*interval < minDriftInterval || *interval > maxDriftInterval || *interval%time.Second != 0) {
		return fmt.Errorf("-interval must be whole seconds from %s to %s", minDriftInterval, maxDriftInterval)
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var orgID string
		var linked bool
		err := tx.QueryRow(ctx, `SELECT w.organization_id, v.workspace_id IS NOT NULL FROM workspaces w
LEFT JOIN workspace_vcs v ON v.workspace_id = w.id WHERE w.id = $1`, *ws).Scan(&orgID, &linked)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no workspace %s", *ws)
		} else if err != nil {
			return err
		}
		if *off {
			tag, err := tx.Exec(ctx, `DELETE FROM workspace_drift_checks WHERE workspace_id = $1`, *ws)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return fmt.Errorf("%s has no drift check", *ws)
			}
			return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "workspace.drift_check_unset",
				TargetType: "workspace", TargetID: *ws, Outcome: audit.Success, Details: map[string]any{"source": "cli"}})
		}
		if !linked {
			return fmt.Errorf("%s is not linked to a repository: drift checks plan the latest push to its branch (link-github-repo)", *ws)
		}
		// The first check comes at a random time within the interval, so
		// that workspaces set together are not checked together.
		secs := int(*interval / time.Second)
		if _, err := tx.Exec(ctx, `INSERT INTO workspace_drift_checks (workspace_id, interval_seconds, next_at)
VALUES ($1, $2, now() + random() * make_interval(secs => $3))
ON CONFLICT (workspace_id) DO UPDATE SET interval_seconds = EXCLUDED.interval_seconds, next_at = EXCLUDED.next_at`, *ws, secs, float64(secs)); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "workspace.drift_check_set",
			TargetType: "workspace", TargetID: *ws, Outcome: audit.Success, Details: map[string]any{"interval_seconds": secs, "source": "cli"}})
	})
}

func runListDriftChecks(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-drift-checks", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("organization", "", "name of the organization")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org == "" || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	rows, err := conn.Query(ctx, `SELECT d.workspace_id, w.name, d.interval_seconds, d.next_at, coalesce(d.last_run_id, ''), coalesce(d.last_skip, '')
FROM workspace_drift_checks d JOIN workspaces w ON w.id = d.workspace_id JOIN organizations o ON o.id = w.organization_id
WHERE o.name = $1 ORDER BY w.name`, *org)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var wsID, name, lastRun, skip string
		var secs int
		var next time.Time
		if err := rows.Scan(&wsID, &name, &secs, &next, &lastRun, &skip); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s %s interval=%s next=%s last-run=%s", wsID, name, time.Duration(secs)*time.Second, next.UTC().Format(time.RFC3339), lastRun)
		if skip != "" {
			fmt.Fprintf(stdout, " last-skip=%q", skip)
		}
		fmt.Fprintln(stdout)
	}
	return rows.Err()
}
