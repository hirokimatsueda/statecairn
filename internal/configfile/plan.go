package configfile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/teams"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Source is the audit log's "source" of the changes Apply makes; the
// commands that make the same changes record "cli".
const Source = "config"

// Change is one difference between the file and the database: a setting,
// a role or a subscription to add (From empty), change, or remove (To
// empty). Variables are not here: config-vars compares them through the
// API.
type Change struct {
	TargetType string // project or workspace
	TargetID   string
	// Target names the project, or the workspace as project/workspace.
	Target string
	// Setting is provider_lock_required, runner_scope,
	// drift_check_interval, approval_policy, role or notification.
	Setting string
	// Key is the team of a role, or the destination of a notification.
	Key      string
	From, To string
	// Widens, for a removal (-prune), says how it widens access: a
	// workspace's role that hid or narrowed the project's role, or an
	// approval policy. Empty for other changes.
	Widens string

	// do makes the change in the transaction the plan was read in, and
	// audits it.
	do func(ctx context.Context, tx pgx.Tx) error
}

// Plan is what the file would change.
type Plan struct {
	OrganizationID string
	Changes        []Change
	// Warnings are about what the file sets, as the commands that set the
	// same warn.
	Warnings []string
	// Variables counts the workspaces whose variables the file sets, which
	// config-plan does not compare.
	Variables int
	// RunnerScopes are the workspaces whose runner_scope changes, whose
	// runners then need the service accounts of the new scope.
	RunnerScopes []RunnerScope
	// Destinations are the notification destinations the plan adds
	// subscriptions to, which must be in the API's webhooks file.
	Destinations []string
}

// RunnerScope is a workspace whose runner_scope changes.
type RunnerScope struct {
	WorkspaceID, ProjectID, Scope string
}

// Options are the choices of config-plan and config-apply.
type Options struct {
	// Prune removes, from the projects and workspaces the file names, the
	// roles, approval policies and subscriptions it leaves out.
	// Without it, what the file leaves out is
	// kept.
	Prune bool
}

// TxStarter is what Compute and Apply need of a connection or a pool.
type TxStarter interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// Compute compares f with the database, reading it in one read-only
// transaction so that the plan is of one moment.
func Compute(ctx context.Context, conn TxStarter, f *File, opts Options) (*Plan, error) {
	var p *Plan
	err := pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var err error
		p, err = compute(ctx, tx, f, opts)
		return err
	})
	return p, err
}

// ErrConcurrent is returned by Apply when another change to the same rows
// was made at the same time; nothing was applied, and Apply may be run
// again.
var ErrConcurrent = errors.New("the database changed while the file was applied; nothing was applied: run config-apply again")

// Apply compares f with the database and makes the changes, all in one
// serializable transaction: either every change is made and audited, or
// none. It returns the plan it applied.
func Apply(ctx context.Context, conn TxStarter, f *File, opts Options) (*Plan, error) {
	var p *Plan
	err := pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		var err error
		if p, err = compute(ctx, tx, f, opts); err != nil {
			return err
		}
		for _, c := range p.Changes {
			if err := c.do(ctx, tx); err != nil {
				return fmt.Errorf("%s %s: %s: %w", c.TargetType, c.Target, c.Setting, err)
			}
		}
		return nil
	})
	var pgErr *pgconn.PgError
	// 40P01: a deadlock, with a drift check run, say.
	if errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01") {
		return nil, ErrConcurrent
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

// org is what the comparison needs of the organization.
type org struct {
	id     string
	teams  map[string]string // name to ID
	owners map[string]bool   // names of the owner teams
	prune  bool
	p      *Plan
	// projectRoles and projectPolicy are, by project ID, the teams'
	// roles and whether there is an approval policy once the plan is
	// applied: what a workspace falls back to.
	projectRoles  map[string]map[string]string
	projectPolicy map[string]bool
}

func compute(ctx context.Context, tx pgx.Tx, f *File, opts Options) (*Plan, error) {
	o := org{teams: map[string]string{}, owners: map[string]bool{}, prune: opts.Prune, p: &Plan{},
		projectRoles: map[string]map[string]string{}, projectPolicy: map[string]bool{}}
	err := tx.QueryRow(ctx, `SELECT id FROM organizations WHERE name = $1`, f.Organization).Scan(&o.id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("no organization %q", f.Organization)
	} else if err != nil {
		return nil, err
	}
	o.p.OrganizationID = o.id
	rows, err := tx.Query(ctx, `SELECT t.name, t.id, EXISTS (SELECT 1 FROM org_owners WHERE team_id = t.id) FROM teams t WHERE t.organization_id = $1`, o.id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, id string
		var owner bool
		if err := rows.Scan(&name, &id, &owner); err != nil {
			return nil, err
		}
		o.teams[name] = id
		o.owners[name] = owner
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, name := range sortedKeys(f.Projects) {
		if err := o.project(ctx, tx, name, f.Projects[name]); err != nil {
			return nil, err
		}
	}
	widens := 0
	for _, c := range o.p.Changes {
		if c.Widens != "" {
			widens++
		}
	}
	if widens > 0 {
		o.p.Warnings = append(o.p.Warnings, fmt.Sprintf("%d removals widen access (marked \"widens access\"): check that the file does not leave them out by mistake", widens))
	}
	return o.p, nil
}

// target is the project or workspace being compared.
type target struct {
	kind, id, name string
	column         string // project_id or workspace_id
	project        string // a workspace's project's ID
}

// add appends a change and returns it, to set Widens on before anything
// else is added.
func (o *org) add(t target, setting, key, from, to string, do func(ctx context.Context, tx pgx.Tx) error) *Change {
	o.p.Changes = append(o.p.Changes, Change{TargetType: t.kind, TargetID: t.id, Target: t.name, Setting: setting, Key: key, From: from, To: to, do: do})
	return &o.p.Changes[len(o.p.Changes)-1]
}

// record audits a change as the command that makes the same change does,
// with Source.
func (o *org) record(ctx context.Context, tx pgx.Tx, action, targetType, targetID string, details map[string]any) error {
	details["source"] = Source
	return audit.Record(ctx, tx, audit.Entry{OrganizationID: o.id, PrincipalID: audit.System, Action: action,
		TargetType: targetType, TargetID: targetID, Outcome: audit.Success, Details: details})
}

// exec runs one statement that must change one row.
func exec(ctx context.Context, tx pgx.Tx, sql string, args ...any) error {
	tag, err := tx.Exec(ctx, sql, args...)
	if err == nil && tag.RowsAffected() != 1 {
		err = fmt.Errorf("changed %d rows, not 1", tag.RowsAffected())
	}
	return err
}

func (o *org) project(ctx context.Context, tx pgx.Tx, name string, p *Project) error {
	t := target{kind: "project", name: name, column: "project_id"}
	// The exact name: the file is read as written.
	err := tx.QueryRow(ctx, `SELECT id FROM projects WHERE organization_id = $1 AND name = $2`, o.id, name).Scan(&t.id)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("projects[%q]: no such project (the file does not create projects)", name)
	} else if err != nil {
		return err
	}
	if err := o.roles(ctx, tx, t, "project_team_roles", p.Roles); err != nil {
		return err
	}
	if err := o.policy(ctx, tx, t, p.ApprovalPolicy); err != nil {
		return err
	}
	if err := o.notifications(ctx, tx, t, p.Notifications); err != nil {
		return err
	}
	for _, wsName := range sortedKeys(p.Workspaces) {
		if err := o.workspace(ctx, tx, t, wsName, p.Workspaces[wsName]); err != nil {
			return err
		}
	}
	return nil
}

func (o *org) workspace(ctx context.Context, tx pgx.Tx, prj target, name string, w *Workspace) error {
	t := target{kind: "workspace", name: prj.name + "/" + name, column: "workspace_id", project: prj.id}
	var projectID, scope string
	var lock, linked bool
	var interval *int
	err := tx.QueryRow(ctx, `SELECT w.id, w.project_id, w.provider_lock_required, w.runner_scope,
  EXISTS (SELECT 1 FROM workspace_vcs WHERE workspace_id = w.id),
  (SELECT interval_seconds FROM workspace_drift_checks WHERE workspace_id = w.id)
FROM workspaces w WHERE w.organization_id = $1 AND w.name = $2`, o.id, name).Scan(&t.id, &projectID, &lock, &scope, &linked, &interval)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("workspace %q: no such workspace (the file does not create workspaces)", t.name)
	} else if err != nil {
		return err
	}
	if projectID != prj.id {
		return fmt.Errorf("workspace %q: the workspace is in another project", t.name)
	}
	// As set-provider-lock.
	if w.ProviderLockRequired != nil && *w.ProviderLockRequired != lock {
		want := *w.ProviderLockRequired
		o.add(t, "provider_lock_required", "", fmt.Sprint(lock), fmt.Sprint(want), func(ctx context.Context, tx pgx.Tx) error {
			if err := exec(ctx, tx, `UPDATE workspaces SET provider_lock_required = $2, updated_at = now() WHERE id = $1`, t.id, want); err != nil {
				return err
			}
			return o.record(ctx, tx, "workspace.update", "workspace", t.id, map[string]any{"setting": "provider_lock_required", "from": lock, "to": want})
		})
	}
	// As set-runner-scope.
	if w.RunnerScope != nil && *w.RunnerScope != scope {
		want := *w.RunnerScope
		o.add(t, "runner_scope", "", scope, want, func(ctx context.Context, tx pgx.Tx) error {
			if err := exec(ctx, tx, `UPDATE workspaces SET runner_scope = $2, updated_at = now() WHERE id = $1`, t.id, want); err != nil {
				return err
			}
			return o.record(ctx, tx, "workspace.runner_scope", "workspace", t.id, map[string]any{"from": scope, "to": want})
		})
		o.p.RunnerScopes = append(o.p.RunnerScopes, RunnerScope{WorkspaceID: t.id, ProjectID: prj.id, Scope: want})
	}
	// As set-drift-check.
	if w.DriftCheckInterval != nil {
		want, _ := DriftInterval(*w.DriftCheckInterval) // checked by Parse
		var have time.Duration
		if interval != nil {
			have = time.Duration(*interval) * time.Second
		}
		if want != 0 && !linked {
			return fmt.Errorf("workspace %q: drift_check_interval needs the workspace linked to a repository (link-github-repo)", t.name)
		}
		if want != have {
			o.add(t, "drift_check_interval", "", durationText(have), durationText(want), func(ctx context.Context, tx pgx.Tx) error {
				if want == 0 {
					if err := exec(ctx, tx, `DELETE FROM workspace_drift_checks WHERE workspace_id = $1`, t.id); err != nil {
						return err
					}
					return o.record(ctx, tx, "workspace.drift_check_unset", "workspace", t.id, map[string]any{})
				}
				// The first check comes at a random time within the
				// interval.
				secs := int(want / time.Second)
				if err := exec(ctx, tx, `INSERT INTO workspace_drift_checks (workspace_id, interval_seconds, next_at)
VALUES ($1, $2, now() + random() * make_interval(secs => $3))
ON CONFLICT (workspace_id) DO UPDATE SET interval_seconds = EXCLUDED.interval_seconds, next_at = EXCLUDED.next_at`, t.id, secs, float64(secs)); err != nil {
					return err
				}
				return o.record(ctx, tx, "workspace.drift_check_set", "workspace", t.id, map[string]any{"interval_seconds": secs})
			})
		}
	}
	if err := o.policy(ctx, tx, t, w.ApprovalPolicy); err != nil {
		return err
	}
	if err := o.notifications(ctx, tx, t, w.Notifications); err != nil {
		return err
	}
	if err := o.roles(ctx, tx, t, "workspace_team_roles", w.Roles); err != nil {
		return err
	}
	if w.Variables != nil {
		o.p.Variables++
	}
	return nil
}

func durationText(d time.Duration) string {
	if d == 0 {
		return ""
	}
	return d.String()
}

// team returns the ID of a team the file names.
func (o *org) team(t target, what, name string) (string, error) {
	id, ok := o.teams[name]
	if !ok {
		return "", fmt.Errorf("%s %q: %s: no team %q in the organization (the file does not create teams)", t.kind, t.name, what, name)
	}
	return id, nil
}

// roles compares the teams' roles on t, as set-project-role,
// set-workspace-role and their remove commands change them
// (internal/teams).
func (o *org) roles(ctx context.Context, tx pgx.Tx, t target, table string, want map[string]string) error {
	type held struct{ teamID, role string }
	have := map[string]held{}
	rows, err := tx.Query(ctx, `SELECT tm.name, tm.id, r.role FROM `+table+` r JOIN teams tm ON tm.id = r.team_id WHERE r.`+t.column+` = $1`, t.id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var team string
		var h held
		if err := rows.Scan(&team, &h.teamID, &h.role); err != nil {
			return err
		}
		have[team] = h
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, team := range sortedKeys(want) {
		teamID, err := o.team(t, "roles", team)
		if err != nil {
			return err
		}
		// The owner teams are admin everywhere, and the file cannot
		// change them.
		if o.owners[team] {
			return fmt.Errorf("%s %q: roles: %q owns the organization; the file cannot give it roles", t.kind, t.name, team)
		}
		old, role := have[team].role, want[team]
		if old == role {
			continue
		}
		o.add(t, "role", team, old, role, func(ctx context.Context, tx pgx.Tx) error {
			details := map[string]any{"team_id": teamID, "to": role}
			var err error
			if old == "" {
				err = exec(ctx, tx, `INSERT INTO `+table+` (`+t.column+`, team_id, role) VALUES ($1, $2, $3)`, t.id, teamID, role)
			} else {
				details["from"] = old
				err = exec(ctx, tx, `UPDATE `+table+` SET role = $3 WHERE `+t.column+` = $1 AND team_id = $2`, t.id, teamID, role)
			}
			if err != nil {
				return err
			}
			return o.record(ctx, tx, t.kind+"_role.set", t.kind, t.id, details)
		})
	}
	if t.kind == "project" {
		// What the project's workspaces fall back to.
		final := map[string]string{}
		for team, h := range have {
			if !o.prune {
				final[team] = h.role
			}
		}
		for team, role := range want {
			final[team] = role
		}
		o.projectRoles[t.id] = final
	}
	if !o.prune {
		return nil
	}
	for _, team := range sortedKeys(have) {
		if _, ok := want[team]; ok {
			continue
		}
		// Like giving them, the file does not take the owner teams'
		// roles.
		if o.owners[team] {
			continue
		}
		h := have[team]
		c := o.add(t, "role", team, h.role, "", func(ctx context.Context, tx pgx.Tx) error {
			if err := exec(ctx, tx, `DELETE FROM `+table+` WHERE `+t.column+` = $1 AND team_id = $2`, t.id, h.teamID); err != nil {
				return err
			}
			return o.record(ctx, tx, t.kind+"_role.remove", t.kind, t.id, map[string]any{"team_id": h.teamID, "from": h.role})
		})
		// A workspace's role overrides the project's (auth: COALESCE):
		// without it, the team has its role on the project.
		if t.kind == "workspace" {
			if after := o.projectRoles[t.project][team]; roleRank(after) > roleRank(h.role) {
				c.Widens = fmt.Sprintf("the team gets its role on the project, %s", after)
			}
		}
	}
	return nil
}

// roleRank orders the roles, none (or no role) lowest.
func roleRank(role string) int {
	return max(slices.Index(teams.WorkspaceRoles, role), 0)
}

// policyValues is a policy as the audit log of set-approval-policy shows
// it.
type policyValues struct {
	team     string // ID
	required int
	self     bool
	auto     bool
}

func (v policyValues) audit() map[string]any {
	return map[string]any{"approver_team_id": v.team, "required_approvals": v.required,
		"allow_self_approval": v.self, "allow_auto_apply": v.auto}
}

// policyText shows a policy in one line.
func policyText(team string, required int, self, auto bool) string {
	return fmt.Sprintf("approver_team=%s required=%d allow_self_approval=%t allow_auto_apply=%t", team, required, self, auto)
}

// policy compares t's approval policy, as set-approval-policy and
// delete-approval-policy change it.
func (o *org) policy(ctx context.Context, tx pgx.Tx, t target, want *ApprovalPolicy) error {
	var policyID, teamName string
	var old policyValues
	err := tx.QueryRow(ctx, `SELECT p.id, tm.name, p.approver_team_id, p.required_approvals, p.allow_self_approval, p.allow_auto_apply
FROM approval_policies p JOIN teams tm ON tm.id = p.approver_team_id WHERE p.`+t.column+` = $1`, t.id).
		Scan(&policyID, &teamName, &old.team, &old.required, &old.self, &old.auto)
	var have string
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		have = policyText(teamName, old.required, old.self, old.auto)
	}
	if t.kind == "project" {
		o.projectPolicy[t.id] = want != nil || (have != "" && !o.prune)
	}
	if want == nil {
		if o.prune && have != "" {
			c := o.add(t, "approval_policy", "", have, "", func(ctx context.Context, tx pgx.Tx) error {
				if err := exec(ctx, tx, `DELETE FROM approval_policies WHERE id = $1`, policyID); err != nil {
					return err
				}
				return o.record(ctx, tx, "approval_policy.delete", "approval_policy", policyID,
					map[string]any{"target_type": t.kind, "target_id": t.id, "from": old.audit()})
			})
			switch {
			case t.kind == "project":
				c.Widens = "the project's workspaces without their own policy need no approval"
			case o.projectPolicy[t.project]:
				c.Widens = "the project's approval policy applies instead"
			default:
				c.Widens = "the workspace's runs need no approval"
			}
		}
		return nil
	}
	teamID, err := o.team(t, "approval_policy.approver_team", want.ApproverTeam)
	if err != nil {
		return err
	}
	to := policyText(want.ApproverTeam, *want.Required, want.AllowSelfApproval, want.AllowAutoApply)
	if to == have {
		return nil
	}
	v := policyValues{team: teamID, required: *want.Required, self: want.AllowSelfApproval, auto: want.AllowAutoApply}
	o.add(t, "approval_policy", "", have, to, func(ctx context.Context, tx pgx.Tx) error {
		details := map[string]any{"target_type": t.kind, "target_id": t.id, "to": v.audit()}
		rowID := policyID
		var err error
		if have == "" {
			rowID = id.New("ap")
			err = exec(ctx, tx, `INSERT INTO approval_policies (id, organization_id, `+t.column+`, approver_team_id, required_approvals, allow_self_approval, allow_auto_apply)
VALUES ($1, $2, $3, $4, $5, $6, $7)`, rowID, o.id, t.id, v.team, v.required, v.self, v.auto)
		} else {
			details["from"] = old.audit()
			err = exec(ctx, tx, `UPDATE approval_policies SET approver_team_id = $2, required_approvals = $3, allow_self_approval = $4,
  allow_auto_apply = $5, updated_at = now() WHERE id = $1`, rowID, v.team, v.required, v.self, v.auto)
		}
		if err != nil {
			return err
		}
		return o.record(ctx, tx, "approval_policy.set", "approval_policy", rowID, details)
	})
	// As set-approval-policy warns.
	var tokens int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM api_tokens WHERE owner_kind = 'team' AND owner_id = $1 AND revoked_at IS NULL AND expires_at > now()`,
		teamID).Scan(&tokens); err != nil {
		return err
	}
	if tokens > 0 {
		o.p.Warnings = append(o.p.Warnings, fmt.Sprintf("%s %s: approver team %s has %d active tokens; if they create runs (CI), choose another approver team (docs/operations/config-as-code.md §1.1)",
			t.kind, t.name, want.ApproverTeam, tokens))
	}
	return nil
}

// notifications compares t's subscriptions, as set-notification and
// remove-notification change them.
func (o *org) notifications(ctx context.Context, tx pgx.Tx, t target, want map[string][]string) error {
	type sub struct {
		id     string
		events []string
	}
	have := map[string]sub{}
	rows, err := tx.Query(ctx, `SELECT id, destination, events FROM notification_subscriptions WHERE `+t.column+` = $1`, t.id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var dest string
		var s sub
		if err := rows.Scan(&s.id, &dest, &s.events); err != nil {
			return err
		}
		have[dest] = s
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, dest := range sortedKeys(want) {
		old, ok := have[dest]
		events := want[dest]
		if ok && slices.Equal(old.events, events) {
			continue
		}
		if !ok && !slices.Contains(o.p.Destinations, dest) {
			o.p.Destinations = append(o.p.Destinations, dest)
		}
		o.add(t, "notification", dest, strings.Join(old.events, ","), strings.Join(events, ","), func(ctx context.Context, tx pgx.Tx) error {
			details := map[string]any{"target_type": t.kind, "target_id": t.id, "destination": dest, "events": events}
			subID := old.id
			var err error
			if !ok {
				subID = id.New("nsub")
				err = exec(ctx, tx, `INSERT INTO notification_subscriptions (id, organization_id, `+t.column+`, destination, events, created_by)
VALUES ($1, $2, $3, $4, $5, $6)`, subID, o.id, t.id, dest, events, audit.System)
			} else {
				details["from"] = old.events
				err = exec(ctx, tx, `UPDATE notification_subscriptions SET events = $2 WHERE id = $1`, subID, events)
			}
			if err != nil {
				return err
			}
			return o.record(ctx, tx, "notification.subscription_set", "notification_subscription", subID, details)
		})
	}
	if !o.prune {
		return nil
	}
	for _, dest := range sortedKeys(have) {
		if _, ok := want[dest]; ok {
			continue
		}
		s := have[dest]
		o.add(t, "notification", dest, strings.Join(s.events, ","), "", func(ctx context.Context, tx pgx.Tx) error {
			if err := exec(ctx, tx, `DELETE FROM notification_subscriptions WHERE id = $1`, s.id); err != nil {
				return err
			}
			return o.record(ctx, tx, "notification.subscription_removed", "notification_subscription", s.id,
				map[string]any{"target_type": t.kind, "target_id": t.id, "destination": dest, "from": s.events})
		})
	}
	return nil
}
