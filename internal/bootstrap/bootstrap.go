// Package bootstrap creates the first organization, its owner team, its
// default project and a token for that team, so that an operator can start using a new
// installation. Everything it creates is
// recorded in the audit log with the principal "system".
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The same rules as the CHECK constraints of organizations.name and
// teams.name, checked first for a clearer error.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)

// DefaultProjectName is the name of the project created with the
// organization. Workspaces created without a project go there.
const DefaultProjectName = "Default Project"

// Options are the names and token lifetime for Run.
type Options struct {
	Organization string
	Team         string
	TokenTTL     time.Duration
}

// Result describes what Run created. Token is shown to the operator once
// and is not stored.
type Result struct {
	OrganizationID string
	TeamID         string
	ProjectID      string // the default project
	TokenID        string
	Token          string
	ExpiresAt      time.Time
}

// Beginner starts transactions; *pgx.Conn and the connection pool
// implement it.
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Run creates the organization, an owner team, the default project and a
// team token in one transaction. It fails, creating nothing, if the organization exists.
func Run(ctx context.Context, conn Beginner, opts Options) (*Result, error) {
	for _, n := range []struct{ what, v string }{{"organization", opts.Organization}, {"team", opts.Team}} {
		if !namePattern.MatchString(n.v) {
			return nil, fmt.Errorf("%s name must be 1 to 40 letters, digits, '-' or '_'", n.what)
		}
	}
	res := &Result{OrganizationID: id.New("org"), TeamID: id.New("team"), ProjectID: id.New("prj")}
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO organizations (id, name) VALUES ($1, $2)`, res.OrganizationID, opts.Organization)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("organization %q already exists", opts.Organization)
		} else if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO teams (id, organization_id, name) VALUES ($1, $2, $3)`, res.TeamID, res.OrganizationID, opts.Team); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO org_owners (organization_id, team_id) VALUES ($1, $2)`, res.OrganizationID, res.TeamID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO projects (id, organization_id, name, is_default) VALUES ($1, $2, $3, true)`, res.ProjectID, res.OrganizationID, DefaultProjectName); err != nil {
			return err
		}
		for _, e := range []audit.Entry{
			{Action: "organization.create", TargetType: "organization", TargetID: res.OrganizationID},
			{Action: "team.create", TargetType: "team", TargetID: res.TeamID},
			{Action: "organization.add_owner", TargetType: "organization", TargetID: res.OrganizationID, Details: map[string]any{"team_id": res.TeamID}},
			{Action: "project.create", TargetType: "project", TargetID: res.ProjectID, Details: map[string]any{"is_default": true}},
		} {
			e.OrganizationID = res.OrganizationID
			e.PrincipalID = audit.System
			e.Outcome = audit.Success
			if err := audit.Record(ctx, tx, e); err != nil {
				return err
			}
		}
		res.Token, res.TokenID, res.ExpiresAt, err = auth.IssueToken(ctx, tx, auth.Team, res.TeamID, audit.System, "bootstrap", opts.TokenTTL)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
