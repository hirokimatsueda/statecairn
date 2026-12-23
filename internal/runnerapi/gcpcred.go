package runnerapi

import (
	"errors"
	"net/http"
	"time"

	"github.com/hirokimatsueda/statecairn/internal/gcpcred"
	"github.com/hirokimatsueda/statecairn/internal/idtoken"
	"github.com/hirokimatsueda/statecairn/internal/runner"
	"github.com/jackc/pgx/v5"
)

// gcpCredentials serves GET /gcp-credentials:
// for a workspace with Google Cloud settings (its own, else its
// project's), a token signed for the run's phase and the service account
// that phase impersonates. The phase comes from the runner's credentials,
// never from the request. Without settings it answers 204 and records
// nothing. Every token handed out is audited, without its value.
func (h *handler) gcpCredentials(w http.ResponseWriter, r *http.Request, c *call) {
	ctx := r.Context()
	var cfg gcpcred.Config
	var audience *string
	var orgName, projectID, projectName, wsName string
	err := h.db.QueryRow(ctx, `SELECT o.name, p.id, p.name, w.name, g.provider_name, g.audience, g.plan_service_account, g.apply_service_account
FROM workspaces w JOIN organizations o ON o.id = w.organization_id JOIN projects p ON p.id = w.project_id
JOIN gcp_credentials g ON g.workspace_id = w.id OR g.project_id = w.project_id
WHERE w.id = $1 ORDER BY g.workspace_id IS NULL LIMIT 1`, c.ws).
		Scan(&orgName, &projectID, &projectName, &wsName, &cfg.ProviderName, &audience, &cfg.PlanServiceAccount, &cfg.ApplyServiceAccount)
	if errors.Is(err, pgx.ErrNoRows) {
		w.WriteHeader(http.StatusNoContent)
		return
	} else if err != nil {
		h.internal(w, r, err)
		return
	}
	if audience != nil {
		cfg.Audience = *audience
	}
	if h.o.Tokens == nil {
		h.o.Logger.WarnContext(ctx, "the workspace has Google Cloud settings but no token signing key is configured; its runs fail",
			"workspace_id", c.ws)
		errorStatus(w, http.StatusConflict, "Google Cloud credentials are not available: the token signing key is not configured")
		return
	}
	if err := cfg.Check(); err != nil {
		h.internal(w, r, err)
		return
	}
	sa, err := cfg.ServiceAccount(string(c.Phase))
	if err != nil {
		h.internal(w, r, err)
		return
	}
	// The token lasts as long as the phase's job may,
	// including the time it may take to stop.
	lifetime := time.Duration(c.Phase.DeadlineSeconds()+c.Phase.GraceSeconds()) * time.Second
	tok, err := h.o.Tokens.Issue(ctx, idtoken.Claims{
		Audience:       cfg.TokenAudience(),
		OrganizationID: c.org, OrganizationName: orgName,
		ProjectID: projectID, ProjectName: projectName,
		WorkspaceID: c.ws, WorkspaceName: wsName,
		RunID: c.RunID, Phase: string(c.Phase), Lifetime: lifetime,
	})
	if err != nil {
		h.o.Logger.ErrorContext(ctx, "signing a Google Cloud token failed", "workspace_id", c.ws, "err", err)
		errorStatus(w, http.StatusBadGateway, "the token could not be signed")
		return
	}
	if err := h.audit(ctx, c, "gcp.token", "run", c.RunID, map[string]any{"jti": tok.ID, "subject": tok.Subject,
		"audience": cfg.TokenAudience(), "service_account": sa, "expires_at": tok.ExpiresAt.UTC().Format(time.RFC3339)}); err != nil {
		h.internal(w, r, err)
		return
	}
	writeJSON(w, runner.GCPCredential{Token: tok.JWT, ProviderAudience: cfg.DefaultAudience(), ServiceAccount: sa, ExpiresAt: tok.ExpiresAt})
}
