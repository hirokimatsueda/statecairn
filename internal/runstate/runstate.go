// Package runstate writes the State a run's apply produced as a new state
// version of its workspace. The runner API
// (internal/runnerapi, POST /state) calls it for the runner.
package runstate

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/statestore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// maxSerial and maxLineage are the bounds S-6 puts on what the CLI
// declares (internal/api/states.go).
const (
	maxSerial  = int64(1) << 53
	maxLineage = 128
)

// Errors for a write that is refused.
var (
	// ErrNotApplying: the run is not applying, or it does not hold its
	// workspace's lock.
	ErrNotApplying = errors.New("runstate: the run is not applying under its workspace's lock")
	// ErrSerial: the serial is not greater than the current State's.
	ErrSerial = errors.New("runstate: the serial must be greater than the serial of the current state")
	// ErrInvalid: the State or the JSON State cannot be read.
	ErrInvalid = errors.New("runstate: the state is not valid")
)

// Write stores state and its JSON form (terraform show -json) as a
// finalized state version written by runID, and makes it the workspace's
// current version. It returns the version's ID.
//
// The run must be applying and hold its workspace's lock, and the serial
// in state must be greater than any kept version's. The State, the JSON
// State and the outputs (values.outputs of the JSON State) are sealed
// separately, three KMS data keys as for a version from the CLI,
// before the transaction, so that no row lock is
// held while KMS answers.
func Write(ctx context.Context, db *pgxpool.Pool, store *statestore.Store, runID string, state, jsonState []byte) (string, error) {
	if len(state) > statestore.MaxObject || len(jsonState) > statestore.MaxObject {
		return "", fmt.Errorf("%w: larger than %d bytes", ErrInvalid, statestore.MaxObject)
	}
	var head struct {
		Serial  *int64 `json:"serial"`
		Lineage string `json:"lineage"`
	}
	if err := json.Unmarshal(state, &head); err != nil || head.Serial == nil || *head.Serial < 0 || *head.Serial >= maxSerial || len(head.Lineage) > maxLineage {
		return "", fmt.Errorf("%w: no usable serial or lineage", ErrInvalid)
	}
	rawOutputs, err := statestore.JSONStateOutputs(jsonState)
	if err != nil {
		return "", fmt.Errorf("%w: JSON state", ErrInvalid)
	}
	outputs, values, err := statestore.ParseOutputs(rawOutputs)
	if err != nil {
		return "", fmt.Errorf("%w: outputs", ErrInvalid)
	}
	// Counted for safe delete; NULL when the
	// document cannot be counted.
	var managed *int
	if n, ok := statestore.CountManagedResources(jsonState); ok {
		managed = &n
	}

	var orgID, wsID string
	if err := db.QueryRow(ctx, `SELECT w.organization_id, r.workspace_id FROM runs r JOIN workspaces w ON w.id = r.workspace_id
WHERE r.id = $1 AND r.status = 'applying' AND w.locked_by_kind = 'run' AND w.locked_by_id = r.id`, runID).Scan(&orgID, &wsID); errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotApplying
	} else if err != nil {
		return "", err
	}
	svID := id.New("sv")
	for _, o := range []struct {
		kind statestore.Kind
		body []byte
	}{{statestore.State, state}, {statestore.JSONState, jsonState}} {
		if err := store.Put(ctx, statestore.Object{Org: orgID, Workspace: wsID, ID: svID, Kind: o.kind}, o.body); err != nil {
			return "", err
		}
	}
	sealed, err := store.SealOutputs(ctx, orgID, wsID, svID, values)
	if err != nil {
		return "", err
	}
	sum := md5.Sum(state)

	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		// The workspace's row first, as S-6 and the queue lock it.
		var holder *string
		if err := tx.QueryRow(ctx, `SELECT locked_by_id FROM workspaces WHERE id = $1 AND locked_by_kind = 'run' FOR UPDATE`, wsID).Scan(&holder); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotApplying
		} else if err != nil {
			return err
		}
		var status string
		if err := tx.QueryRow(ctx, `SELECT status FROM runs WHERE id = $1 FOR UPDATE`, runID).Scan(&status); err != nil {
			return err
		}
		if holder == nil || *holder != runID || status != "applying" {
			return ErrNotApplying
		}
		var current int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(serial), -1) FROM state_versions WHERE workspace_id = $1 AND status <> 'discarded'`, wsID).Scan(&current); err != nil {
			return err
		}
		if *head.Serial <= current {
			return ErrSerial
		}
		_, err := tx.Exec(ctx, `INSERT INTO state_versions (id, workspace_id, serial, lineage, md5, status, state_size, has_json_state, managed_resources,
  created_by, finalized_at, outputs_ciphertext, run_id)
VALUES ($1, $2, $3, $4, $5, 'finalized', $6, true, $7, $8, now(), $9, $10)`,
			svID, wsID, *head.Serial, head.Lineage, sum[:], len(state), managed, audit.System, sealed, runID)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrSerial
		} else if err != nil {
			return err
		}
		for _, o := range outputs {
			if _, err := tx.Exec(ctx, `INSERT INTO state_version_outputs (id, state_version_id, name, sensitive, detailed_type) VALUES ($1, $2, $3, $4, $5)`,
				id.New("wsout"), svID, o.Name, o.Sensitive, o.Type); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET current_state_version_id = $2, updated_at = now() WHERE id = $1`, wsID, svID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{
			OrganizationID: orgID, PrincipalID: audit.System, Action: "state_version.create", TargetType: "state_version", TargetID: svID,
			Outcome: audit.Success, Details: map[string]any{"workspace_id": wsID, "run_id": runID, "serial": *head.Serial, "bytes": len(state)},
		})
	})
	if err != nil {
		// No row names the objects; remove them, best effort. Left behind,
		// they cannot be opened as another version's (statestore binds
		// each to its ID).
		dctx := context.WithoutCancel(ctx)
		for _, k := range []statestore.Kind{statestore.State, statestore.JSONState} {
			_ = store.Delete(dctx, statestore.Object{Org: orgID, Workspace: wsID, ID: svID, Kind: k})
		}
		return "", err
	}
	return svID, nil
}
