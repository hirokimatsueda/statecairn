package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/jackc/pgx/v5"
)

// Bounds of a project's concurrency limit, as in the projects table.
const (
	minProjectRuns = 1
	maxProjectRuns = 100
)

// runSetProjectLimits sets how many phases of a project's runs may run at
// once. Lowering it stops no running
// phase: the dispatcher applies it when it next picks a run. Only the
// organization's owners run administrative commands (docs/security/threat-model.md T6).
func runSetProjectLimits(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-project-limits", flag.ContinueOnError)
	fs.SetOutput(stderr)
	prj := fs.String("project", "", "ID of the project (prj-…)")
	limit := fs.Int("max-concurrent-runs", 0, fmt.Sprintf("plans and applies of the project's runs that may run at once (%d to %d)", minProjectRuns, maxProjectRuns))
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *prj == "" || *limit < minProjectRuns || *limit > maxProjectRuns || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var orgID string
		var old int
		err := tx.QueryRow(ctx, `SELECT organization_id, max_concurrent_runs FROM projects WHERE id = $1 FOR UPDATE`, *prj).Scan(&orgID, &old)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no project %s", *prj)
		} else if err != nil {
			return err
		}
		if old == *limit {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE projects SET max_concurrent_runs = $2, updated_at = now() WHERE id = $1`, *prj, *limit); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "project.limits",
			TargetType: "project", TargetID: *prj, Outcome: audit.Success,
			Details: map[string]any{"setting": "max_concurrent_runs", "from": old, "to": *limit, "source": "cli"}})
	})
}
