package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/staterollback"
	"github.com/jackc/pgx/v5"
)

const (
	defaultStateVersionList = 50
	maxStateVersionList     = 1000
)

// runListStateVersions prints a workspace's state versions, newest first.
// It reads the metadata only: nothing
// from the State itself (resource addresses, values) is shown, and it
// needs no AWS access. Like the other listings it is not audited.
func runListStateVersions(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("list-state-versions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	limit := fs.Int("limit", defaultStateVersionList, fmt.Sprintf("how many versions to show (1 to %d)", maxStateVersionList))
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ws == "" || *limit < 1 || *limit > maxStateVersionList || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	var current *string
	err = conn.QueryRow(ctx, `SELECT current_state_version_id FROM workspaces WHERE id = $1`, *ws).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("no workspace %s", *ws)
	} else if err != nil {
		return err
	}
	rows, err := conn.Query(ctx, `SELECT id, serial, status, created_at, created_by, run_id, managed_resources, state_size, lineage, rollback_of
FROM state_versions WHERE workspace_id = $1 ORDER BY created_at DESC, serial DESC LIMIT $2`, *ws, *limit)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, status, createdBy, lineage string
		var serial int64
		var createdAt time.Time
		var runID, rollbackOf *string
		var managed *int
		var size *int64
		if err := rows.Scan(&id, &serial, &status, &createdAt, &createdBy, &runID, &managed, &size, &lineage, &rollbackOf); err != nil {
			return err
		}
		line := fmt.Sprintf("%s serial=%d status=%s created=%s by=%s run=%s resources=%s size=%s lineage=%s rollback-of=%s",
			id, serial, status, createdAt.UTC().Format(time.RFC3339), createdBy, orDash(runID), intOrDash(managed), int64OrDash(size), orDash(&lineage), orDash(rollbackOf))
		if current != nil && *current == id {
			line += " current"
		}
		if _, err := fmt.Fprintln(stdout, line); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Bounds of how long rollback-state waits for the API to carry out the
// request.
const (
	defaultRollbackWait = 2 * time.Minute
	rollbackPoll        = time.Second
)

// rollbackMessages explain the codes of a failed rollback
// (internal/staterollback).
var rollbackMessages = map[string]string{
	staterollback.CodeWorkspaceLocked: "the workspace is locked; retry when it is unlocked",
	staterollback.CodeUploadPending:   "a State upload is pending in the workspace",
	staterollback.CodeTargetUnusable:  "the version can no longer be used",
	staterollback.CodeTargetCorrupt:   "the stored State of the version does not match its record",
	staterollback.CodeUnsupported:     "the State of the version is in a format that is not handled (only version 4)",
	staterollback.CodeStateChanged:    "the State was written during the rollback; look at the versions and ask again",
	staterollback.CodeInterrupted:     "the rollback was interrupted",
	staterollback.CodeInternal:        "the API failed; see its logs",
}

// runRollbackState asks the API to roll a workspace's State back to an
// older version and waits for the result.
// The command cannot read the State: the API process does the work.
func runRollbackState(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rollback-state", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ws := fs.String("workspace", "", "ID of the workspace (ws-…)")
	to := fs.String("to", "", "ID of the state version to go back to (sv-…; see list-state-versions)")
	reason := fs.String("reason", "", fmt.Sprintf("why, for the audit log (1 to %d characters)", staterollback.MaxReason))
	wait := fs.Duration("wait", defaultRollbackWait, fmt.Sprintf("how long to wait for the result (at most %s)", staterollback.RequestTTL))
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ws == "" || *to == "" || *reason == "" || *wait <= 0 || *wait > staterollback.RequestTTL || fs.NArg() != 0 {
		fs.Usage()
		return errUsage
	}
	conn, err := connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	reqID, err := staterollback.Request(ctx, conn, *ws, *to, *reason)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "requested rollback %s; waiting for the API\n", reqID)
	deadline := time.Now().Add(*wait)
	for {
		res, err := staterollback.Lookup(ctx, conn, reqID)
		if err != nil {
			return err
		}
		switch res.Status {
		case staterollback.Succeeded:
			_, err := fmt.Fprintf(stdout, "%s serial=%d rollback-of=%s\n", res.NewVersion, res.Serial, *to)
			return err
		case staterollback.Failed:
			msg := rollbackMessages[res.Error]
			if msg == "" {
				msg = res.Error
			}
			return fmt.Errorf("rollback %s failed: %s", reqID, msg)
		case staterollback.Expired:
			return fmt.Errorf("rollback %s expired: no API process took it", reqID)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("rollback %s is still %s; see list-state-versions later (a request not taken within %s expires)", reqID, res.Status, staterollback.RequestTTL)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(rollbackPoll):
		}
	}
}

func orDash(s *string) string {
	if s == nil || *s == "" {
		return "-"
	}
	return *s
}

func intOrDash(n *int) string {
	if n == nil {
		return "-"
	}
	return strconv.Itoa(*n)
}

func int64OrDash(n *int64) string {
	if n == nil {
		return "-"
	}
	return strconv.FormatInt(*n, 10)
}
