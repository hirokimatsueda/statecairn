package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/hirokimatsueda/statecairn/internal/approval"
	"github.com/hirokimatsueda/statecairn/internal/audit"
	"github.com/hirokimatsueda/statecairn/internal/auth"
	"github.com/hirokimatsueda/statecairn/internal/id"
	"github.com/hirokimatsueda/statecairn/internal/jsonapi"
	"github.com/hirokimatsueda/statecairn/internal/queue"
	"github.com/hirokimatsueda/statecairn/internal/runs"
	"github.com/hirokimatsueda/statecairn/internal/runvars"
	"github.com/jackc/pgx/v5"
)

// Runs: compat R-4 to R-8

const (
	// maxRunRequest leaves room for the run variables (runvars: 100
	// values of up to 64 KiB, JSON-escaped).
	maxRunRequest = 8 << 20
	maxRunMessage = 1024
	maxAddrs      = 1000
	maxAddrLen    = 1024
)

var errNoExecutor = &jsonapi.Error{Status: http.StatusServiceUnavailable, Title: "service unavailable", Detail: "run execution is not configured"}

// errNoSecrets answers a run with variables when the secrets key is not
// configured.
var errNoSecrets = &jsonapi.Error{Status: http.StatusServiceUnavailable, Title: "service unavailable", Detail: "run variables need the secrets key, which is not configured"}

type runActions struct {
	IsCancelable      bool `json:"is-cancelable"`
	IsConfirmable     bool `json:"is-confirmable"`
	IsDiscardable     bool `json:"is-discardable"`
	IsForceCancelable bool `json:"is-force-cancelable"`
}

type runPermissions struct {
	CanApply        bool `json:"can-apply"`
	CanCancel       bool `json:"can-cancel"`
	CanDiscard      bool `json:"can-discard"`
	CanForceCancel  bool `json:"can-force-cancel"`
	CanForceExecute bool `json:"can-force-execute"`
}

type runAttrs struct {
	Status           string          `json:"status"`
	HasChanges       bool            `json:"has-changes"`
	PlanOnly         bool            `json:"plan-only"`
	SavePlan         bool            `json:"save-plan"`
	IsDestroy        bool            `json:"is-destroy"`
	Refresh          bool            `json:"refresh"`
	RefreshOnly      bool            `json:"refresh-only"`
	AutoApply        bool            `json:"auto-apply"`
	Message          string          `json:"message"`
	Source           string          `json:"source"`
	TargetAddrs      []string        `json:"target-addrs"`
	ReplaceAddrs     []string        `json:"replace-addrs"`
	TerraformVersion string          `json:"terraform-version"`
	CreatedAt        string          `json:"created-at"`
	StatusTimestamps json.RawMessage `json:"status-timestamps"`
	Actions          runActions      `json:"actions"`
	Permissions      runPermissions  `json:"permissions"`
}

type runRow struct {
	id, workspaceID, orgID, cvID, planID, applyID string
	status, message, tfVersion                    string
	planOnly, savePlan, isDestroy                 bool
	refresh, refreshOnly, autoApply               bool
	hasChanges                                    *bool
	targetAddrs, replaceAddrs                     []string
	createdAt                                     time.Time
	// approvalsRequired is nil for a run that needs no approval. For one
	// that does, withApprovals sets approved (enough approvals) and
	// callerCompletes (the caller's own approval would make them enough).
	approvalsRequired         *int
	approved, callerCompletes bool
}

const runColumns = `r.id, r.workspace_id, w.organization_id, r.configuration_version_id, p.id, a.id,
  r.status, r.message, r.terraform_version, r.plan_only, r.save_plan, r.is_destroy,
  r.refresh, r.refresh_only, r.auto_apply_effective, r.has_changes, r.target_addrs, r.replace_addrs, r.created_at,
  r.approvals_required`

const runFrom = ` FROM runs r JOIN workspaces w ON w.id = r.workspace_id
JOIN plans p ON p.run_id = r.id JOIN applies a ON a.run_id = r.id`

func scanRun(row pgx.Row) (runRow, error) {
	var v runRow
	err := row.Scan(&v.id, &v.workspaceID, &v.orgID, &v.cvID, &v.planID, &v.applyID,
		&v.status, &v.message, &v.tfVersion, &v.planOnly, &v.savePlan, &v.isDestroy,
		&v.refresh, &v.refreshOnly, &v.autoApply, &v.hasChanges, &v.targetAddrs, &v.replaceAddrs, &v.createdAt,
		&v.approvalsRequired)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, jsonapi.ErrNotFound
	}
	return v, err
}

// withApprovals fills in, for a run waiting for its confirmation that
// needs approvals, whether it has them and whether the caller's approval
// would complete them (is-confirmable is computed per caller).
func (s *server) withApprovals(ctx context.Context, v *runRow, p *auth.Principal) error {
	status := runs.Status(v.status)
	if v.approvalsRequired == nil || (status != runs.Planned && status != runs.PlannedAndSaved) {
		return nil
	}
	req, err := approval.ForRun(ctx, s.db, v.id)
	if err != nil || req == nil {
		return err
	}
	n, err := approval.Approvals(ctx, s.db, v.id)
	if err != nil {
		return err
	}
	v.approved = n >= req.Required
	if !v.approved {
		v.callerCompletes, err = approval.Completes(ctx, s.db, v.id, *req, p.ID)
	}
	return err
}

// runResource renders v for a caller with role, with the actions that
// caller may take now. The relationships the CLI
// would follow to cost estimates, policy checks, task stages and run
// events are empty (docs/reference/compat-matrix.md §4).
func runResource(v runRow, role auth.Role) jsonapi.Resource {
	a := runAttrs{
		Status:           v.status,
		HasChanges:       v.hasChanges != nil && *v.hasChanges,
		PlanOnly:         v.planOnly,
		SavePlan:         v.savePlan,
		IsDestroy:        v.isDestroy,
		Refresh:          v.refresh,
		RefreshOnly:      v.refreshOnly,
		AutoApply:        v.autoApply,
		Message:          v.message,
		Source:           "terraform+cloud", // observed for CLI runs
		TargetAddrs:      v.targetAddrs,
		ReplaceAddrs:     v.replaceAddrs,
		TerraformVersion: v.tfVersion,
		CreatedAt:        v.createdAt.UTC().Format(time.RFC3339),
		StatusTimestamps: json.RawMessage(`{}`),
	}
	a.Actions, a.Permissions = runActionsFor(v, role)
	return jsonapi.Resource{
		Type:       "runs",
		ID:         v.id,
		Attributes: a,
		Relationships: map[string]jsonapi.Relationship{
			"workspace":             jsonapi.ToOne("workspaces", v.workspaceID),
			"configuration-version": jsonapi.ToOne("configuration-versions", v.cvID),
			"plan":                  jsonapi.ToOne("plans", v.planID),
			"apply":                 jsonapi.ToOne("applies", v.applyID),
			"created-by":            jsonapi.ToOne("users", ""),
			"cost-estimate":         jsonapi.ToOne("cost-estimates", ""),
			"policy-checks":         jsonapi.ToMany(nil),
			"task-stages":           jsonapi.ToMany(nil),
			"run-events":            jsonapi.ToMany(nil),
		},
	}
}

// runInput is the part of R-4 statecairn reads. Attributes for features
// it does not support are read only to refuse them.
type runInput struct {
	AutoApply             *bool           `json:"auto-apply"`
	IsDestroy             *bool           `json:"is-destroy"`
	Refresh               *bool           `json:"refresh"`
	RefreshOnly           *bool           `json:"refresh-only"`
	PlanOnly              *bool           `json:"plan-only"`
	SavePlan              *bool           `json:"save-plan"`
	Message               *string         `json:"message"`
	TargetAddrs           []string        `json:"target-addrs"`
	ReplaceAddrs          []string        `json:"replace-addrs"`
	Variables             json.RawMessage `json:"variables"`
	AllowEmptyApply       *bool           `json:"allow-empty-apply"`
	AllowConfigGeneration *bool           `json:"allow-config-generation"`
	DebuggingMode         *bool           `json:"debugging-mode"`
	MinimalRefresh        *bool           `json:"minimal-refresh"`
	InvokeActionAddrs     []string        `json:"invoke-action-addrs"`
	PolicyPaths           []string        `json:"policy-paths"`
	TerraformVersion      *string         `json:"terraform-version"`
}

func isTrue(b *bool) bool { return b != nil && *b }

func invalidRun(detail string) error {
	return &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "invalid run", Detail: detail}
}

// check refuses what statecairn does not run.
func (in runInput) check() error {
	switch {
	case isTrue(in.IsDestroy) && isTrue(in.RefreshOnly):
		return invalidRun("is-destroy and refresh-only cannot both be set")
	case isTrue(in.AllowEmptyApply), isTrue(in.AllowConfigGeneration), isTrue(in.DebuggingMode), isTrue(in.MinimalRefresh):
		return invalidRun("allow-empty-apply, allow-config-generation, debugging-mode and minimal-refresh are not supported")
	case len(in.InvokeActionAddrs) > 0, len(in.PolicyPaths) > 0:
		return invalidRun("invoke-action-addrs and policy-paths are not supported")
	case in.TerraformVersion != nil:
		return invalidRun("terraform-version is not supported; the workspace's version is used")
	case in.Message != nil && len(*in.Message) > maxRunMessage:
		return invalidRun("message is too long")
	}
	for _, addrs := range [][]string{in.TargetAddrs, in.ReplaceAddrs} {
		if len(addrs) > maxAddrs {
			return invalidRun("too many target or replace addresses")
		}
		for _, a := range addrs {
			if a == "" || len(a) > maxAddrLen {
				return invalidRun("a target or replace address is empty or too long")
			}
			// Addresses are echoed in responses and passed to the runner;
			// control characters have no place in them.
			if strings.ContainsFunc(a, unicode.IsControl) {
				return invalidRun("a target or replace address contains a control character")
			}
		}
	}
	return nil
}

// createRun serves R-4. A speculative configuration version makes a
// plan-only run (observed), which needs the plan role; any other
// run can lead to an apply and needs write. A run that needs its
// workspace takes it at once when it is free and nobody waits before it;
// otherwise it waits as pending.
func (s *server) createRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := principal(r)
	var in runInput
	rr, err := jsonapi.DecodeResource(w, r, "runs", maxRunRequest, &in)
	if err != nil {
		fail(w, r, err)
		return
	}
	wsID, ok, err := rr.ToOneID("workspace", "workspaces")
	if err == nil && !ok {
		err = invalidRun("the workspace relationship is required")
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	if _, err := auth.AuthorizeRole(ctx, s.db, p, auth.ReadWorkspace, wsID); err != nil {
		fail(w, r, err)
		return
	}
	cvID, ok, err := rr.ToOneID("configuration-version", "configuration-versions")
	if err == nil && !ok {
		err = invalidRun("the configuration-version relationship is required")
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	var speculative, provisional bool
	var cvStatus string
	err = s.db.QueryRow(ctx, `SELECT speculative, provisional, status FROM configuration_versions WHERE id = $1 AND workspace_id = $2`, cvID, wsID).
		Scan(&speculative, &provisional, &cvStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, invalidRun("the configuration version is not one of this workspace"))
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	perm := auth.QueueApply
	if speculative {
		perm = auth.QueuePlan
	}
	role, err := s.authorizeWorkspace(ctx, p, perm, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	switch {
	case cvStatus != "uploaded":
		err = invalidRun("the configuration version is not uploaded")
	case in.PlanOnly != nil && *in.PlanOnly != speculative:
		err = invalidRun("plan-only must match the configuration version's speculative")
	case isTrue(in.SavePlan) && !provisional:
		err = invalidRun("save-plan needs a provisional configuration version")
	case isTrue(in.SavePlan) && speculative:
		err = invalidRun("a speculative configuration version cannot make a saved plan")
	default:
		err = in.check()
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	vars, err := runvars.Parse(in.Variables)
	if err != nil {
		fail(w, r, invalidRun(err.Error()))
		return
	}
	if s.queue == nil {
		fail(w, r, errNoExecutor)
		return
	}

	kind := runs.Kind{PlanOnly: speculative, SavePlan: isTrue(in.SavePlan)}
	runID := id.New("run")
	// The variables are sealed before the transaction, so that no row lock
	// is held while KMS answers.
	var sealedVars []byte
	if len(vars) > 0 {
		if s.secrets == nil {
			fail(w, r, errNoSecrets)
			return
		}
		if s.refuseRate(w, r, peekRate(ctx, s.db, p, rateRuns, s.createLimits.Runs), "run.create", wsID) {
			return
		}
		var orgID string
		if err := s.db.QueryRow(ctx, `SELECT organization_id FROM workspaces WHERE id = $1`, wsID).Scan(&orgID); err != nil {
			fail(w, r, err)
			return
		}
		if sealedVars, err = runvars.Seal(ctx, s.secrets, orgID, wsID, runID, vars); err != nil {
			fail(w, r, err)
			return
		}
	}
	var v runRow
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		// Before the workspace's row lock, so that the locks are always
		// taken in one order.
		if err := checkRate(ctx, tx, p, rateRuns, s.createLimits.Runs); err != nil {
			return err
		}
		ws, err := queue.LockWorkspace(ctx, tx, wsID)
		if err != nil {
			return err
		}
		if ws.ExecutionMode != "remote" {
			return &jsonapi.Error{Status: http.StatusConflict, Title: "conflict", Detail: "the workspace uses local execution"}
		}
		// Only plan-only runs come from the API in a workspace linked to
		// GitHub.
		if ws.Linked && !kind.PlanOnly {
			return errLinked
		}
		// Read again under a share lock: the reconciler may have archived
		// the version since it was read above.
		if err := tx.QueryRow(ctx, `SELECT status FROM configuration_versions WHERE id = $1 FOR SHARE`, cvID).Scan(&cvStatus); err != nil {
			return err
		}
		if cvStatus != "uploaded" {
			return invalidRun("the configuration version is not uploaded")
		}
		// The workspace's Auto Apply setting is the documented default;
		// the request is honored only for callers who may apply.
		requested := ws.AutoApply
		if in.AutoApply != nil {
			requested = *in.AutoApply
		}
		message := ""
		if in.Message != nil {
			message = *in.Message
		}
		created, err := queue.CreateRun(ctx, tx, ws, queue.NewRun{
			ID: runID, ConfigVersionID: cvID, Source: "cli", Message: message, Kind: kind,
			AutoApplyRequested: requested,
			// Under a policy that does not allow it, -auto-approve is
			// refused, so that the CLI shows why; the workspace's Auto
			// Apply setting, which nobody asked for in this request, is
			// just not honored.
			AutoApply: func(policy *approval.Policy) (bool, error) {
				auto := requested && kind.HoldsWhilePlanning() && auth.Allows(role, auth.QueueApply)
				if auto && policy != nil && !policy.AllowAutoApply {
					if in.AutoApply != nil {
						return false, &autoApplyRefused{orgID: ws.OrganizationID, required: policy.Required}
					}
					auto = false
				}
				return auto, nil
			},
			IsDestroy: isTrue(in.IsDestroy), RefreshOnly: isTrue(in.RefreshOnly), SkipRefresh: in.Refresh != nil && !*in.Refresh,
			TargetAddrs: in.TargetAddrs, ReplaceAddrs: in.ReplaceAddrs, VariablesCiphertext: sealedVars, CreatedBy: p.ID,
		})
		if err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, audit.Entry{
			OrganizationID: ws.OrganizationID, PrincipalID: p.ID, Action: "run.create", TargetType: "run", TargetID: runID,
			Outcome: audit.Success, Details: map[string]any{"workspace_id": wsID, "configuration_version_id": cvID, "plan_only": kind.PlanOnly,
				"save_plan": kind.SavePlan, "is_destroy": isTrue(in.IsDestroy), "refresh_only": isTrue(in.RefreshOnly),
				"auto_apply_requested": requested, "auto_apply": created.Kind.AutoApply, "status": string(created.Status), "token_id": p.TokenID,
				"variables": len(vars)},
		}); err != nil {
			return err
		}
		v, err = scanRun(tx.QueryRow(ctx, `SELECT `+runColumns+runFrom+` WHERE r.id = $1`, runID))
		return err
	})
	if s.refuseRate(w, r, err, "run.create", wsID) {
		return
	}
	var refused *autoApplyRefused
	if errors.As(err, &refused) {
		// Audited outside the creating transaction, which rolled back.
		if err := audit.Record(ctx, s.db, audit.Entry{OrganizationID: refused.orgID, PrincipalID: p.ID, Action: "run.create", TargetType: "workspace",
			TargetID: wsID, Outcome: audit.Denied, Details: map[string]any{"reason": "auto_apply_needs_approval", "token_id": p.TokenID}}); err != nil {
			fail(w, r, err)
			return
		}
		fail(w, r, refused.apiError())
		return
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	s.queue.Kick()
	jsonapi.WriteResource(w, http.StatusCreated, runResource(v, role), nil)
}

// errLinked refuses configurations and runs that could be applied, in a
// workspace linked to GitHub, where only merged code is applied.
var errLinked = &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "workspace linked to GitHub",
	Detail: "this workspace applies what is merged into its GitHub branch; only speculative plans can be run from the CLI"}

// autoApplyRefused is a run asked to apply by itself in a workspace whose
// approval policy does not allow it.
type autoApplyRefused struct {
	orgID    string
	required int
}

func (e *autoApplyRefused) Error() string { return e.apiError().Error() }

func (e *autoApplyRefused) apiError() *jsonapi.Error {
	return &jsonapi.Error{Status: http.StatusUnprocessableEntity, Title: "approval required",
		Detail: fmt.Sprintf("applying in this workspace needs %d approval(s) by its approvers, so -auto-approve cannot be used; run terraform apply without it and have the run approved", e.required)}
}

// getRun serves R-5. include may name task_stages (always empty),
// workspace and plan; anything else is refused with
// the phrase the CLI recognizes.
func (s *server) getRun(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	include, err := jsonapi.ParseInclude(r, "task_stages", "workspace", "plan")
	if err != nil {
		fail(w, r, err)
		return
	}
	v, err := scanRun(s.db.QueryRow(ctx, `SELECT `+runColumns+runFrom+` WHERE r.id = $1`, r.PathValue("id")))
	if err != nil {
		fail(w, r, err)
		return
	}
	role, err := auth.AuthorizeRole(ctx, s.db, principal(r), auth.ReadWorkspace, v.workspaceID)
	if err != nil {
		fail(w, r, err)
		return
	}
	if err := s.withApprovals(ctx, &v, principal(r)); err != nil {
		fail(w, r, err)
		return
	}
	var included []jsonapi.Resource
	for _, name := range include {
		switch name {
		case "workspace":
			var orgName string
			ws, err := scanWorkspace(s.db.QueryRow(ctx, `SELECT `+workspaceColumns+`, o.name
FROM workspaces w JOIN organizations o ON o.id = w.organization_id WHERE w.id = $1`, v.workspaceID), &orgName)
			if err != nil {
				fail(w, r, err)
				return
			}
			included = append(included, workspaceResource(orgName, ws, role))
		case "plan":
			res, err := s.planResource(r, v.planID)
			if err != nil {
				fail(w, r, err)
				return
			}
			included = append(included, res)
		}
	}
	jsonapi.WriteResource(w, http.StatusOK, runResource(v, role), included)
}

// listRunEvents serves R-6: no run raises warnings, so the list is empty.
// An error here is fatal to the CLI (compat R-6).
func (s *server) listRunEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var wsID string
	err := s.db.QueryRow(ctx, `SELECT workspace_id FROM runs WHERE id = $1`, r.PathValue("id")).Scan(&wsID)
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, jsonapi.ErrNotFound)
		return
	} else if err != nil {
		fail(w, r, err)
		return
	}
	if _, err := auth.AuthorizeRole(ctx, s.db, principal(r), auth.ReadWorkspace, wsID); err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteCollection(w, http.StatusOK, nil, jsonapi.Page{Number: 1, Size: jsonapi.DefaultPageSize}, 0, nil)
}

// listWorkspaceRuns serves R-7: the workspace's runs without plan-only
// ones (observed; Runs API), newest first, which the CLI's count of
// runs ahead of its own relies on.
func (s *server) listWorkspaceRuns(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID := r.PathValue("id")
	role, err := auth.AuthorizeRole(ctx, s.db, principal(r), auth.ReadWorkspace, wsID)
	if err != nil {
		fail(w, r, err)
		return
	}
	page, err := jsonapi.ParsePage(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	for k := range r.URL.Query() {
		if k != "page[number]" && k != "page[size]" {
			fail(w, r, &jsonapi.Error{Status: http.StatusBadRequest, Title: "unsupported parameter", Detail: k + " is not supported"})
			return
		}
	}
	var total int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM runs WHERE workspace_id = $1 AND NOT plan_only`, wsID).Scan(&total); err != nil {
		fail(w, r, err)
		return
	}
	rows, err := s.db.Query(ctx, `SELECT `+runColumns+runFrom+` WHERE r.workspace_id = $1 AND NOT r.plan_only
ORDER BY r.created_at DESC, r.id DESC LIMIT $2 OFFSET $3`, wsID, page.Size, page.Offset())
	if err != nil {
		fail(w, r, err)
		return
	}
	defer rows.Close()
	var items []jsonapi.Resource
	for rows.Next() {
		v, err := scanRun(rows)
		if err != nil {
			fail(w, r, err)
			return
		}
		items = append(items, runResource(v, role))
	}
	if err := rows.Err(); err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteCollection(w, http.StatusOK, items, page, total, nil)
}

// runQueue serves R-8, which the CLI calls while its run is pending and
// treats any error as fatal. Its meaning is not documented, so the queue
// is always empty: the CLI then says it is waiting for the plan to start
// and does not ask for capacity (R-9).
func (s *server) runQueue(w http.ResponseWriter, r *http.Request) {
	if _, err := s.readableOrganization(r.Context(), r); err != nil {
		fail(w, r, err)
		return
	}
	page, err := jsonapi.ParsePage(r)
	if err != nil {
		fail(w, r, err)
		return
	}
	jsonapi.WriteCollection(w, http.StatusOK, nil, page, 0, nil)
}
