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

// runSetProviderLock sets whether a workspace's runs require the
// dependency lock file, that is whether the runner runs terraform init
// with -lockfile=readonly. The setting
// takes effect at the next phase a runner starts. Only the
// organization's owners run administrative commands (docs/security/threat-model.md T6).
func runSetProviderLock(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("set-provider-lock", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	required := fs.String("required", "", "true or false")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ws == "" || (*required != "true" && *required != "false") || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	want := *required == "true"
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var orgID string
		var old bool
		err := tx.QueryRow(ctx, `SELECT organization_id, provider_lock_required FROM workspaces WHERE id = $1 FOR UPDATE`, *ws).Scan(&orgID, &old)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no workspace %s", *ws)
		} else if err != nil {
			return err
		}
		if old == want {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET provider_lock_required = $2, updated_at = now() WHERE id = $1`, *ws, want); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{OrganizationID: orgID, PrincipalID: audit.System, Action: "workspace.update",
			TargetType: "workspace", TargetID: *ws, Outcome: audit.Success,
			Details: map[string]any{"setting": "provider_lock_required", "from": old, "to": want, "source": "cli"}})
	})
}
