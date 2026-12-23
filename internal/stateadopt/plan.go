package stateadopt

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/db"
	"github.com/jackc/pgx/v5"
)

// maxAuditLine bounds one line of the exported audit log. A line is one
// audit row, whose details are small.
const maxAuditLine = 1 << 20

// auditLine is the part of an exported audit row (internal/auditexport)
// that is read here.
type auditLine struct {
	OccurredAt     time.Time `json:"occurred_at"`
	OrganizationID *string   `json:"organization_id"`
	Action         string    `json:"action"`
	TargetType     string    `json:"target_type"`
	TargetID       string    `json:"target_id"`
	Outcome        string    `json:"outcome"`
	Details        struct {
		WorkspaceID string  `json:"workspace_id"`
		Serial      *int64  `json:"serial"`
		RunID       *string `json:"run_id"`
		Kind        string  `json:"kind"`
	} `json:"details"`
}

// candidate is a version the audit log names.
type candidate struct {
	Version
	org, workspace string
	// cli: created by the CLI, whose State comes in a later upload; a
	// version from a run or a rollback is written with its body.
	cli bool
}

// Found collects, from the exported audit log, the state versions written
// after a time: state_version.create and successful
// state_version.rollback rows. Feed it every file with Read; repeated rows
// (an export may write a row twice) are harmless.
type Found struct {
	since    time.Time
	versions map[string]candidate
	uploaded map[string]bool
}

// NewFound returns a Found for the versions written after since.
func NewFound(since time.Time) *Found {
	return &Found{since: since, versions: map[string]candidate{}, uploaded: map[string]bool{}}
}

// Read reads one file of the exported audit log (JSON Lines).
func (f *Found) Read(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxAuditLine)
	for n := 1; sc.Scan(); n++ {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var l auditLine
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return fmt.Errorf("line %d: not an audit row", n)
		}
		if !l.OccurredAt.After(f.since) || l.Outcome != "success" || l.TargetType != "state_version" {
			continue
		}
		switch l.Action {
		case "state_version.upload":
			if l.Details.Kind == "state" {
				f.uploaded[l.TargetID] = true
			}
			continue
		case "state_version.create", "state_version.rollback":
		default:
			continue
		}
		d := l.Details
		if l.OrganizationID == nil || !validID(l.TargetID, "sv") || !validID(d.WorkspaceID, "ws") || d.Serial == nil {
			return fmt.Errorf("line %d: %s without a usable version, workspace or serial", n, l.Action)
		}
		f.versions[l.TargetID] = candidate{Version: Version{ID: l.TargetID, Serial: *d.Serial}, org: *l.OrganizationID, workspace: d.WorkspaceID,
			cli: l.Action == "state_version.create" && d.RunID == nil}
	}
	if errors.Is(sc.Err(), bufio.ErrTooLong) {
		return fmt.Errorf("a line is longer than %d bytes", maxAuditLine)
	}
	return sc.Err()
}

// Why a version found in the audit log is not adopted.
const (
	// SkipNoWorkspace: the workspace is not in the database (it was made
	// after the backup), or belongs to another organization. Its versions
	// cannot be registered: the encryption context binds them to the
	// workspace's ID.
	SkipNoWorkspace = "workspace_not_found"
	// SkipKnown: the version is in the database already.
	SkipKnown = "already_registered"
	// SkipNoUpload: the CLI created the version but the audit log has no
	// upload of its State; it has no body, or the upload is not exported
	// yet.
	SkipNoUpload = "no_upload_in_audit_log"
	// SkipNotNewer: the serial is not above the workspace's newest.
	SkipNotNewer = "serial_not_above_current"
	// SkipSameSerial: two versions found carry the serial.
	SkipSameSerial = "serial_repeated"
	// SkipTooMany: more than MaxVersions versions for one workspace; the
	// newer ones wait for another run of the command.
	SkipTooMany = "too_many_versions"
)

// Planned is a version found in the audit log and what is done with it.
type Planned struct {
	Version
	// Skip is a Skip* when the version is not adopted.
	Skip string
}

// WorkspacePlan is what is done in one workspace.
type WorkspacePlan struct {
	Workspace, Organization string
	// Locked: the workspace is locked, and nothing is asked for it.
	Locked bool
	// Versions are in serial order.
	Versions []Planned
}

// Adopt returns the versions to ask for, in serial order.
func (p WorkspacePlan) Adopt() []Version {
	var vs []Version
	for _, v := range p.Versions {
		if v.Skip == "" {
			vs = append(vs, v.Version)
		}
	}
	return vs
}

// Plan matches what f found with the database, workspace by workspace in
// ID order.
func (f *Found) Plan(ctx context.Context, q db.Querier) ([]WorkspacePlan, error) {
	byWS := map[string][]candidate{}
	var ids []string
	for _, c := range f.versions {
		byWS[c.workspace] = append(byWS[c.workspace], c)
		ids = append(ids, c.ID)
	}
	known := map[string]bool{}
	rows, err := q.Query(ctx, `SELECT id FROM state_versions WHERE id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	knownIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, id := range knownIDs {
		known[id] = true
	}

	var plans []WorkspacePlan
	for _, ws := range slices.Sorted(maps.Keys(byWS)) {
		cs := byWS[ws]
		slices.SortFunc(cs, func(a, b candidate) int { return cmp.Or(cmp.Compare(a.Serial, b.Serial), cmp.Compare(a.ID, b.ID)) })
		p := WorkspacePlan{Workspace: ws, Organization: cs[0].org}
		var org string
		var current int64
		err := q.QueryRow(ctx, `SELECT organization_id, locked_by_kind IS NOT NULL,
  coalesce((SELECT max(serial) FROM state_versions WHERE workspace_id = w.id AND status <> 'discarded'), -1)
FROM workspaces w WHERE id = $1`, ws).Scan(&org, &p.Locked, &current)
		found := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		serials := map[int64]int{}
		for _, c := range cs {
			if !c.cli || f.uploaded[c.ID] {
				serials[c.Serial]++
			}
		}
		adopt := 0
		for _, c := range cs {
			v := Planned{Version: c.Version}
			switch {
			case !found || c.org != org:
				v.Skip = SkipNoWorkspace
			case known[c.ID]:
				v.Skip = SkipKnown
			case c.cli && !f.uploaded[c.ID]:
				v.Skip = SkipNoUpload
			case c.Serial <= current:
				v.Skip = SkipNotNewer
			case serials[c.Serial] > 1:
				v.Skip = SkipSameSerial
			case adopt == MaxVersions:
				v.Skip = SkipTooMany
			default:
				adopt++
			}
			p.Versions = append(p.Versions, v)
		}
		plans = append(plans, p)
	}
	return plans, nil
}
